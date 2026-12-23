// server_topology.go — 全网拓扑图聚合与 CIDR/前缀匹配工具（自 server.go 纯结构拆分）。

package master

import (
	"fmt"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
	"net/http"
	"net/netip"
	"strings"
)

func (s *Server) handleTopology(w http.ResponseWriter, r *http.Request) {
	includeChildren := r.URL.Query().Get("include") == "children"
	nodes := requestPATScope(r).filterNodes(s.store.ListNodes())
	topo := graph.TopologyGraph{
		Nodes: make([]graph.Node, 0, len(nodes)),
		Edges: []graph.Edge{},
	}
	seenNodeIDs := make(map[string]struct{}, len(nodes))
	seenEdgeIDs := make(map[string]struct{})
	addNode := func(gn graph.Node) {
		if _, dup := seenNodeIDs[gn.ID]; dup {
			return
		}
		seenNodeIDs[gn.ID] = struct{}{}
		topo.Nodes = append(topo.Nodes, gn)
	}
	addEdge := func(ge graph.Edge) {
		if _, dup := seenEdgeIDs[ge.ID]; dup {
			return
		}
		seenEdgeIDs[ge.ID] = struct{}{}
		topo.Edges = append(topo.Edges, ge)
	}

	if includeChildren {
		for _, n := range nodes {
			if rep, ok := s.store.GetTopologyReport(n.ID); ok {
				for _, subNode := range rep.Graph.Nodes {
					if subNode.ID == n.ID {
						subNode.Status = n.Status
					}
					addNode(subNode)
				}
				for _, e := range rep.Graph.Edges {
					addEdge(e)
				}
			}
		}
		writeJSON(w, http.StatusOK, topo)
		return
	}

	managedIPs := make(map[string]string)
	for _, n := range nodes {
		for _, ip := range n.Host.PrimaryIPs {
			managedIPs[ip] = n.ID
		}
		for _, pfx := range parseHostCIDRs(n.Host) {
			managedIPs[pfx.Addr().String()] = n.ID
		}
	}

	subnetHosts := make(map[string][]string)
	subnetPrefixes := make(map[string]netip.Prefix)
	type discoveredEntry struct {
		ip            string
		mac           string
		role          string
		manageability string
		vendor        string
		openPorts     []any
		isGateway     bool
		seenBy        map[string]struct{}
	}
	discovered := make(map[string]*discoveredEntry)
	guestIdxByMAC := make(map[string]int)

	for _, n := range nodes {
		kind := graph.KindHost
		if n.Host.Virtualization.Platform == "pve" || n.Host.Virtualization.Platform == "libvirt" {
			kind = graph.KindHypervisor
		}
		addNode(graph.Node{
			ID:     n.ID,
			Kind:   kind,
			Name:   n.Host.Hostname,
			Status: n.Status,
			Metadata: map[string]any{
				"os":        n.Host.OSPretty,
				"arch":      n.Host.Arch,
				"cpu_cores": n.Host.CPUCores,
				"dmi":       n.Host.DMI,
				"ips":       n.Host.PrimaryIPs,
				"cidrs":     n.Host.PrimaryCIDRs,
			},
		})

		seenNodeSubnets := make(map[string]struct{})
		for _, pfx := range parseHostCIDRs(n.Host) {
			netPfx := pfx.Masked()
			cidrStr := netPfx.String()
			if _, dup := seenNodeSubnets[cidrStr]; dup {
				continue
			}
			seenNodeSubnets[cidrStr] = struct{}{}
			subnetHosts[cidrStr] = append(subnetHosts[cidrStr], n.ID)
			subnetPrefixes[cidrStr] = netPfx
		}

		if rep, ok := s.store.GetTopologyReport(n.ID); ok {
			// Lift SWITCH nodes and host->switch links from each node's report.
			swByID := make(map[string]graph.Node)
			for _, subNode := range rep.Graph.Nodes {
				if subNode.Kind == graph.KindSwitch {
					swByID[subNode.ID] = subNode
					addNode(subNode)
				}
				if subNode.Kind == graph.KindVM || subNode.Kind == graph.KindLXC {
					if _, dup := seenNodeIDs[subNode.ID]; !dup {
						idx := len(topo.Nodes)
						cloned := cloneGraphNode(subNode)
						addNode(cloned)
						if cloned.Metadata != nil {
							switch macList := cloned.Metadata["macs"].(type) {
							case []string:
								for _, mc := range macList {
									guestIdxByMAC[strings.ToLower(mc)] = idx
								}
							case []any:
								for _, rawMC := range macList {
									if mc, ok := rawMC.(string); ok {
										guestIdxByMAC[strings.ToLower(mc)] = idx
									}
								}
							}
						}
					}
					addEdge(graph.Edge{
						ID:       fmt.Sprintf("e:guest:%s->%s", n.ID, subNode.ID),
						From:     n.ID,
						To:       subNode.ID,
						Relation: graph.RelContains,
					})
				}
				if subNode.ID == n.ID && subNode.Metadata != nil {
					if rawARPs, ok := subNode.Metadata["arp_neighbors"].([]any); ok {
						for _, item := range rawARPs {
							m, ok := item.(map[string]any)
							if !ok {
								continue
							}
							ip := fmt.Sprint(m["ip"])
							mac := fmt.Sprint(m["mac"])
							if ip == "" || managedIPs[ip] != "" || ipv4Slash24(ip) == "" {
								continue
							}
							ent, exists := discovered[ip]
							role, _ := m["role"].(string)
							mgmt, _ := m["manageability"].(string)
							vendor, _ := m["vendor"].(string)
							ports, _ := m["open_ports"].([]any)
							isGW, _ := m["is_gateway"].(bool)
							if role == "" && len(mac) >= 8 {
								oui := strings.ToLower(mac[:8])
								if oui == "bc:24:11" || oui == "52:54:00" {
									role = "VM_GUEST"
									mgmt = "guest"
									vendor = "Proxmox VE / KVM VM"
								}
							}
							if !exists {
								ent = &discoveredEntry{
									ip:            ip,
									mac:           mac,
									role:          role,
									manageability: mgmt,
									vendor:        vendor,
									openPorts:     ports,
									isGateway:     isGW,
									seenBy:        make(map[string]struct{}),
								}
								discovered[ip] = ent
							} else if role != "" && (ent.role == "" || ent.role == "UNKNOWN" || isGW) {
								ent.role = role
								ent.manageability = mgmt
								if vendor != "" {
									ent.vendor = vendor
								}
								if len(ports) > 0 {
									ent.openPorts = ports
								}
								ent.isGateway = ent.isGateway || isGW
							}
							ent.seenBy[n.Host.Hostname] = struct{}{}
						}
					}
				}
			}
			for _, e := range rep.Graph.Edges {
				if e.Relation == graph.RelConnectsTo {
					if _, isSw := swByID[e.To]; isSw {
						addEdge(graph.Edge{
							ID:       fmt.Sprintf("e:cluster:%s->%s", n.ID, e.To),
							From:     n.ID,
							To:       e.To,
							Relation: graph.RelConnectsTo,
							Metadata: e.Metadata,
						})
					}
				}
			}
		}
	}

	// Emit shared L2/L3 subnet hubs using real CIDR prefixes when >=2 hosts share a subnet.
	for cidrStr, hostIDs := range subnetHosts {
		if len(hostIDs) < 2 {
			continue
		}
		hubID := "subnet:" + cidrStr
		addNode(graph.Node{
			ID:     hubID,
			Kind:   graph.KindVirtualHub,
			Name:   cidrStr,
			Status: graph.StatusOnline,
			Metadata: map[string]any{
				"cidr":       cidrStr,
				"host_count": len(hostIDs),
			},
		})
		for _, hid := range hostIDs {
			addEdge(graph.Edge{
				ID:       fmt.Sprintf("e:subnet:%s->%s", hid, hubID),
				From:     hid,
				To:       hubID,
				Relation: graph.RelConnectsTo,
				Metadata: map[string]any{"cidr": cidrStr},
			})
		}
	}

	// Emit up to 24 discovered devices from ARP/route neighbors,
	// first matching any known VM/LXC guest MAC directly to its parent Hypervisor!
	discCount := 0
	for ip, ent := range discovered {
		if idx, isKnownGuest := guestIdxByMAC[strings.ToLower(ent.mac)]; isKnownGuest {
			gNode := &topo.Nodes[idx]
			if gNode.Metadata == nil {
				gNode.Metadata = make(map[string]any)
			}
			var ips []string
			switch existing := gNode.Metadata["ips"].(type) {
			case []string:
				ips = append(ips, existing...)
			case []any:
				for _, item := range existing {
					if s, ok := item.(string); ok {
						ips = append(ips, s)
					}
				}
			}
			dupIP := false
			for _, cur := range ips {
				if cur == ip {
					dupIP = true
					break
				}
			}
			if !dupIP {
				ips = append(ips, ip)
			}
			gNode.Metadata["ips"] = ips
			gNode.Metadata["ip"] = ips[0]
			continue
		}
		if discCount >= 24 {
			break
		}
		// Match discovered IP against known host CIDRs (longest prefix first) before falling back to /24.
		cidrStr := longestPrefixMatchCIDR(ip, subnetPrefixes)
		if cidrStr == "" {
			if p := ipv4Slash24(ip); p != "" {
				cidrStr = p + ".0/24"
			}
		}
		hubID := "subnet:" + cidrStr
		if _, hasHub := seenNodeIDs[hubID]; !hasHub {
			addNode(graph.Node{
				ID:     hubID,
				Kind:   graph.KindVirtualHub,
				Name:   cidrStr,
				Status: graph.StatusOnline,
				Metadata: map[string]any{
					"cidr":       cidrStr,
					"discovered": true,
				},
			})
			for hostName := range ent.seenBy {
				for _, n := range nodes {
					if n.Host.Hostname == hostName {
						addEdge(graph.Edge{
							ID:       fmt.Sprintf("e:subnet:%s->%s", n.ID, hubID),
							From:     n.ID,
							To:       hubID,
							Relation: graph.RelConnectsTo,
							Metadata: map[string]any{"cidr": cidrStr},
						})
					}
				}
			}
		}
		discCount++
		seenList := make([]string, 0, len(ent.seenBy))
		for h := range ent.seenBy {
			seenList = append(seenList, h)
		}

		nodeKind := graph.KindHost
		nodeID := "unmanaged:" + ip
		nodeStatus := graph.StatusUnknown
		s.applianceMu.RLock()
		cached, hasTelemetry := s.applianceCache[ip]
		s.applianceMu.RUnlock()
		switch ent.role {
		case "ROUTER":
			nodeKind = graph.KindRouter
			nodeID = "router:" + ip
			if ent.isGateway || hasTelemetry {
				nodeStatus = graph.StatusOnline
			}
		case "SWITCH":
			nodeKind = graph.KindSwitch
			nodeID = "switch:arp:" + ip
			if hasTelemetry {
				nodeStatus = graph.StatusOnline
			}
		}

		meta := map[string]any{
			"discovered_via": "arp",
			"unmanaged":      true,
			"role":           ent.role,
			"manageability":  ent.manageability,
			"vendor":         ent.vendor,
			"open_ports":     ent.openPorts,
			"is_gateway":     ent.isGateway,
			"ip":             ip,
			"mac":            ent.mac,
			"seen_by":        seenList,
		}
		if hasTelemetry {
			meta["appliance_telemetry"] = cached
		}

		addNode(graph.Node{
			ID:       nodeID,
			Kind:     nodeKind,
			Name:     ip,
			Status:   nodeStatus,
			Metadata: meta,
		})
		addEdge(graph.Edge{
			ID:       fmt.Sprintf("e:disc:%s->%s", nodeID, hubID),
			From:     nodeID,
			To:       hubID,
			Relation: graph.RelConnectsTo,
			Metadata: map[string]any{"discovered_via": "arp", "role": ent.role},
		})
	}

	writeJSON(w, http.StatusOK, topo)
}

func parseHostCIDRs(host protocol.HostSummary) []netip.Prefix {
	var out []netip.Prefix
	seen := make(map[netip.Prefix]bool)
	for _, raw := range host.PrimaryCIDRs {
		pfx, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil || pfx.Addr().IsLoopback() || pfx.Addr().IsLinkLocalUnicast() {
			continue
		}
		if !seen[pfx] {
			seen[pfx] = true
			out = append(out, pfx)
		}
	}
	if len(out) > 0 {
		return out
	}
	// Backwards-compatible fallback for older agents that only send primary_ips.
	for _, raw := range host.PrimaryIPs {
		addr, err := netip.ParseAddr(strings.TrimSpace(raw))
		if err != nil || !addr.Is4() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsMulticast() {
			continue
		}
		pfx := netip.PrefixFrom(addr, 24)
		if !seen[pfx] {
			seen[pfx] = true
			out = append(out, pfx)
		}
	}
	return out
}

func longestPrefixMatchCIDR(ipStr string, known map[string]netip.Prefix) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(ipStr))
	if err != nil {
		return ""
	}
	bestStr := ""
	bestBits := -1
	for cidrStr, pfx := range known {
		if pfx.Contains(addr) && pfx.Bits() > bestBits {
			bestBits = pfx.Bits()
			bestStr = cidrStr
		}
	}
	return bestStr
}

func ipv4Slash24(ip string) string {
	parts := strings.Split(strings.TrimSpace(ip), ".")
	if len(parts) != 4 {
		return ""
	}
	if parts[0] == "127" || parts[0] == "169" || parts[0] == "224" || parts[0] == "255" {
		return ""
	}
	return parts[0] + "." + parts[1] + "." + parts[2]
}

func cloneGraphNode(n graph.Node) graph.Node {
	if len(n.Metadata) == 0 {
		return n
	}
	cp := make(map[string]any, len(n.Metadata))
	for k, v := range n.Metadata {
		switch tv := v.(type) {
		case []string:
			cp[k] = append([]string(nil), tv...)
		case []any:
			cp[k] = append([]any(nil), tv...)
		default:
			cp[k] = v
		}
	}
	n.Metadata = cp
	return n
}
