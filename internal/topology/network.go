package topology

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// LLDPNeighbor describes a physical switch or peer discovered via LLDP on a local NIC.
type LLDPNeighbor struct {
	LocalIface string `json:"local_iface"`
	ChassisID  string `json:"chassis_id,omitempty"`
	SysName    string `json:"sys_name,omitempty"`
	PortID     string `json:"port_id,omitempty"`
	PortDesc   string `json:"port_desc,omitempty"`
	MgmtIP     string `json:"mgmt_ip,omitempty"`
}

// IBPort describes an InfiniBand or RoCE HCA port from /sys/class/infiniband.
type IBPort struct {
	HCA       string `json:"hca"`
	Port      int    `json:"port"`
	State     string `json:"state"`
	PhysState string `json:"phys_state,omitempty"`
	Rate      string `json:"rate,omitempty"`
	LinkLayer string `json:"link_layer,omitempty"`
	LID       string `json:"lid,omitempty"`
	SMLID     string `json:"sm_lid,omitempty"`
	NodeGUID  string `json:"node_guid,omitempty"`
}

// ARPNeighbor describes an active Layer-2/Layer-3 neighbor observed in /proc/net/arp.
type ARPNeighbor struct {
	IP            string `json:"ip"`
	MAC           string `json:"mac"`
	Iface         string `json:"iface"`
	Role          string `json:"role,omitempty"`          // ROUTER, SWITCH, BMC, PVE_HOST, LINUX_HOST, WINDOWS_HOST, VM_GUEST, APPLIANCE
	Manageability string `json:"manageability,omitempty"` // appliance, agent_eligible, guest, unknown
	Vendor        string `json:"vendor,omitempty"`
	OpenPorts     []int  `json:"open_ports,omitempty"`
	IsGateway     bool   `json:"is_gateway,omitempty"`
}

// CollectLLDPNeighbors runs `lldpctl -f json` when available and parses switch neighbors.
func CollectLLDPNeighbors() []LLDPNeighbor {
	out, err := runCmdWithTimeout(5*time.Second, "lldpctl", "-f", "json")
	if err != nil {
		return nil
	}
	return ParseLLDPJSON(out)
}

// ParseLLDPJSON parses `lldpctl -f json` output into normalized LLDPNeighbor entries.
func ParseLLDPJSON(raw []byte) []LLDPNeighbor {
	var doc struct {
		LLDP struct {
			Interface json.RawMessage `json:"interface"`
		} `json:"lldp"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.LLDP.Interface) == 0 {
		return nil
	}

	var out []LLDPNeighbor
	// lldpctl json formats interface either as an array of { "eth0": { ... } } or a map { "eth0": { ... } }
	var asList []map[string]json.RawMessage
	if err := json.Unmarshal(doc.LLDP.Interface, &asList); err == nil {
		for _, item := range asList {
			for ifName, body := range item {
				if n, ok := parseLLDPIfaceBody(ifName, body); ok {
					out = append(out, n)
				}
			}
		}
	} else {
		var asMap map[string]json.RawMessage
		if err := json.Unmarshal(doc.LLDP.Interface, &asMap); err == nil {
			for ifName, body := range asMap {
				if n, ok := parseLLDPIfaceBody(ifName, body); ok {
					out = append(out, n)
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LocalIface < out[j].LocalIface })
	return out
}

func parseLLDPIfaceBody(ifName string, body []byte) (LLDPNeighbor, bool) {
	var parsed struct {
		Chassis map[string]struct {
			ID struct {
				Value string `json:"value"`
			} `json:"id"`
			MgmtIP json.RawMessage `json:"mgmt-ip"`
		} `json:"chassis"`
		Port struct {
			ID struct {
				Value string `json:"value"`
			} `json:"id"`
			Descr string `json:"descr"`
		} `json:"port"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return LLDPNeighbor{}, false
	}
	n := LLDPNeighbor{
		LocalIface: ifName,
		PortID:     strings.TrimSpace(parsed.Port.ID.Value),
		PortDesc:   strings.TrimSpace(parsed.Port.Descr),
	}
	for sysName, ch := range parsed.Chassis {
		n.SysName = strings.TrimSpace(sysName)
		n.ChassisID = strings.TrimSpace(ch.ID.Value)
		if len(ch.MgmtIP) > 0 {
			var single string
			if err := json.Unmarshal(ch.MgmtIP, &single); err == nil {
				n.MgmtIP = strings.TrimSpace(single)
			} else {
				var list []string
				if err := json.Unmarshal(ch.MgmtIP, &list); err == nil && len(list) > 0 {
					n.MgmtIP = strings.TrimSpace(list[0])
				}
			}
		}
		break
	}
	if n.SysName == "" && n.ChassisID == "" {
		return LLDPNeighbor{}, false
	}
	return n, true
}

// CollectIBDevices inspects /sys/class/infiniband for InfiniBand / RoCE HCA ports.
func CollectIBDevices() []IBPort {
	hcas, err := os.ReadDir("/sys/class/infiniband")
	if err != nil {
		return nil
	}
	var ports []IBPort
	for _, hca := range hcas {
		hcaDir := filepath.Join("/sys/class/infiniband", hca.Name())
		guid := readTrimmed(filepath.Join(hcaDir, "node_guid"))
		portDirs, err := os.ReadDir(filepath.Join(hcaDir, "ports"))
		if err != nil {
			continue
		}
		for _, pd := range portDirs {
			portNum, err := strconv.Atoi(pd.Name())
			if err != nil {
				continue
			}
			pDir := filepath.Join(hcaDir, "ports", pd.Name())
			stateRaw := readTrimmed(filepath.Join(pDir, "state"))
			// e.g. "4: ACTIVE" -> "ACTIVE"
			if _, after, ok := strings.Cut(stateRaw, ":"); ok {
				stateRaw = strings.TrimSpace(after)
			}
			physRaw := readTrimmed(filepath.Join(pDir, "phys_state"))
			if _, after, ok := strings.Cut(physRaw, ":"); ok {
				physRaw = strings.TrimSpace(after)
			}
			ports = append(ports, IBPort{
				HCA:       hca.Name(),
				Port:      portNum,
				State:     stateRaw,
				PhysState: physRaw,
				Rate:      readTrimmed(filepath.Join(pDir, "rate")),
				LinkLayer: readTrimmed(filepath.Join(pDir, "link_layer")),
				LID:       readTrimmed(filepath.Join(pDir, "lid")),
				SMLID:     readTrimmed(filepath.Join(pDir, "sm_lid")),
				NodeGUID:  guid,
			})
		}
	}
	sort.Slice(ports, func(i, j int) bool {
		if ports[i].HCA != ports[j].HCA {
			return ports[i].HCA < ports[j].HCA
		}
		return ports[i].Port < ports[j].Port
	})
	return ports
}

// CollectARPNeighbors reads /proc/net/arp, detects default gateways, and classifies neighbors.
// Active TCP/HTTP port probing is opt-in via BACKPLANE_ACTIVE_ARP_PROBE=1 to avoid unsolicited LAN scans.
func CollectARPNeighbors() []ARPNeighbor {
	raw, err := os.ReadFile("/proc/net/arp")
	if err != nil {
		return nil
	}
	neighbors := ParseProcNetARP(string(raw))
	gateways := CollectDefaultGateways()
	activeProbe := strings.TrimSpace(os.Getenv("BACKPLANE_ACTIVE_ARP_PROBE")) == "1"
	return EnrichARPNeighbors(neighbors, gateways, activeProbe)
}

// CollectDefaultGateways parses /proc/net/route for IPv4 default gateway addresses.
func CollectDefaultGateways() map[string]bool {
	raw, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return nil
	}
	return ParseProcNetRouteGateways(string(raw))
}

// ParseProcNetRouteGateways parses Linux /proc/net/route text into a set of default gateway IPs.
func ParseProcNetRouteGateways(content string) map[string]bool {
	gws := make(map[string]bool)
	for i, line := range strings.Split(content, "\n") {
		if i == 0 {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[1] != "00000000" {
			continue
		}
		flagsVal, err := strconv.ParseUint(fields[3], 16, 32)
		if err != nil || (flagsVal&0x2) == 0 {
			continue
		}
		gwVal, err := strconv.ParseUint(fields[2], 16, 32)
		if err != nil || gwVal == 0 {
			continue
		}
		// /proc/net/route stores IPv4 in host byte order (little-endian on x86/arm64)
		ip := fmt.Sprintf("%d.%d.%d.%d", gwVal&0xff, (gwVal>>8)&0xff, (gwVal>>16)&0xff, (gwVal>>24)&0xff)
		gws[ip] = true
	}
	return gws
}

type ouiInfo struct {
	vendor string
	role   string
	mgmt   string
}

var knownOUIs = map[string]ouiInfo{
	"bc:24:11": {vendor: "Proxmox VE (QEMU VM)", role: "VM_GUEST", mgmt: "guest"},
	"52:54:00": {vendor: "QEMU / KVM VM", role: "VM_GUEST", mgmt: "guest"},
	"00:16:3e": {vendor: "Xen / Cloud VM", role: "VM_GUEST", mgmt: "guest"},
	"00:50:56": {vendor: "VMware VM", role: "VM_GUEST", mgmt: "guest"},
	"00:0c:29": {vendor: "VMware VM", role: "VM_GUEST", mgmt: "guest"},
	"00:02:c9": {vendor: "Mellanox / NVIDIA"},
	"98:03:9b": {vendor: "Mellanox / NVIDIA"},
	"b8:ce:f6": {vendor: "Mellanox / NVIDIA"},
	"b0:4f:a6": {vendor: "Huawei / HuaKun"},
	"00:18:82": {vendor: "Huawei"},
	"7c:83:34": {vendor: "Huawei"},
	"6c:92:bf": {vendor: "Inspur"},
	"9c:c2:c4": {vendor: "Inspur"},
	"90:e2:ba": {vendor: "Intel"},
	"a4:bf:01": {vendor: "Intel"},
	"00:17:b6": {vendor: "ASPEED / BMC"},
	"00:25:90": {vendor: "Supermicro"},
	"ac:1f:6b": {vendor: "Supermicro"},
	"18:66:da": {vendor: "Dell / iDRAC"},
	"d0:94:66": {vendor: "Dell"},
	"94:57:a5": {vendor: "HPE"},
	"00:0f:e2": {vendor: "H3C Network", role: "SWITCH", mgmt: "appliance"},
	"38:97:d6": {vendor: "H3C Network", role: "SWITCH", mgmt: "appliance"},
	"54:c6:ff": {vendor: "H3C / Comware", role: "SWITCH", mgmt: "appliance"},
	"70:ba:ef": {vendor: "H3C Network", role: "SWITCH", mgmt: "appliance"},
	"10:d2:60": {vendor: "Centec Networks", role: "SWITCH", mgmt: "appliance"},
	"00:1b:d5": {vendor: "Cisco Network", role: "SWITCH", mgmt: "appliance"},
	"00:d0:f8": {vendor: "Ruijie Network", role: "SWITCH", mgmt: "appliance"},
}

type cachedFingerprint struct {
	expiresAt time.Time
	openPorts []int
	isRedfish bool
	sshBanner string
	httpSrv   string
}

var (
	fpCacheMu     sync.Mutex
	fpCache       = make(map[string]cachedFingerprint)
	arpHTTPClient = &http.Client{
		Timeout: 500 * time.Millisecond,
		Transport: &http.Transport{
			TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
			MaxIdleConns:        16,
			MaxIdleConnsPerHost: 2,
			IdleConnTimeout:     30 * time.Second,
		},
	}
)

// EnrichARPNeighbors classifies discovered ARP entries using gateway flags, OUI vendor prefixes,
// and optional lightweight concurrent port/Redfish probing.
func EnrichARPNeighbors(neighbors []ARPNeighbor, gateways map[string]bool, probePorts bool) []ARPNeighbor {
	if len(neighbors) == 0 {
		return nil
	}
	out := make([]ARPNeighbor, len(neighbors))
	copy(out, neighbors)

	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	limit := len(out)
	if limit > 32 {
		limit = 32
	}

	if probePorts {
		for i := 0; i < limit; i++ {
			ip := out[i].IP
			wg.Add(1)
			go func(idx int, targetIP string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				ports, redfish, sshBanner, httpSrv := probeHostFingerprint(targetIP)
				out[idx].OpenPorts = ports
				classifyARP(&out[idx], gateways[targetIP], redfish, sshBanner, httpSrv)
			}(i, ip)
		}
		wg.Wait()
	}

	for i := range out {
		if out[i].Role == "" {
			classifyARP(&out[i], gateways[out[i].IP], false, "", "")
		}
	}
	return out
}

func probeHostFingerprint(ip string) ([]int, bool, string, string) {
	now := time.Now()
	fpCacheMu.Lock()
	if ent, ok := fpCache[ip]; ok && now.Before(ent.expiresAt) {
		fpCacheMu.Unlock()
		return ent.openPorts, ent.isRedfish, ent.sshBanner, ent.httpSrv
	}
	fpCacheMu.Unlock()

	candidatePorts := []int{22, 80, 443, 623, 8006, 3389, 179}
	var open []int
	var sshBanner string
	var mu sync.Mutex
	var pwg sync.WaitGroup
	for _, p := range candidatePorts {
		pwg.Add(1)
		go func(port int) {
			defer pwg.Done()
			conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", ip, port), 200*time.Millisecond)
			if err == nil {
				banner := ""
				if port == 22 {
					_ = conn.SetReadDeadline(time.Now().Add(220 * time.Millisecond))
					buf := make([]byte, 128)
					if n, _ := conn.Read(buf); n > 0 {
						banner = strings.TrimSpace(string(buf[:n]))
					}
				}
				_ = conn.Close()
				mu.Lock()
				open = append(open, port)
				if banner != "" {
					sshBanner = banner
				}
				mu.Unlock()
			}
		}(p)
	}
	pwg.Wait()
	sort.Ints(open)

	isRedfish := false
	httpSrv := ""
	has443 := containsInt(open, 443)
	has80 := containsInt(open, 80)
	if (has443 || has80) && !containsInt(open, 8006) {
		scheme := "https"
		if !has443 {
			scheme = "http"
		}
		if resp, err := arpHTTPClient.Get(fmt.Sprintf("%s://%s/redfish/v1", scheme, ip)); err == nil {
			httpSrv = strings.TrimSpace(resp.Header.Get("Server"))
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
			_ = resp.Body.Close()
			lower := strings.ToLower(string(body))
			if resp.StatusCode == http.StatusOK && (strings.Contains(lower, "redfish") || strings.Contains(lower, "@odata")) {
				isRedfish = true
			}
		}
	}

	fpCacheMu.Lock()
	if len(fpCache) > 256 {
		for k, v := range fpCache {
			if now.After(v.expiresAt) {
				delete(fpCache, k)
			}
		}
	}
	fpCache[ip] = cachedFingerprint{
		expiresAt: now.Add(10 * time.Minute),
		openPorts: open,
		isRedfish: isRedfish,
		sshBanner: sshBanner,
		httpSrv:   httpSrv,
	}
	fpCacheMu.Unlock()
	return open, isRedfish, sshBanner, httpSrv
}

func classifyARP(n *ARPNeighbor, isGateway bool, isRedfish bool, sshBanner string, httpSrv string) {
	n.IsGateway = isGateway
	if len(n.MAC) >= 8 {
		if info, ok := knownOUIs[strings.ToLower(n.MAC[:8])]; ok {
			n.Vendor = info.vendor
			if info.role != "" {
				n.Role = info.role
			}
			if info.mgmt != "" {
				n.Manageability = info.mgmt
			}
		}
	}

	if isGateway {
		n.Role = "ROUTER"
		n.Manageability = "appliance"
		return
	}
	if isRedfish || containsInt(n.OpenPorts, 623) {
		n.Role = "BMC"
		n.Manageability = "appliance"
		return
	}
	if n.Role == "VM_GUEST" && !containsInt(n.OpenPorts, 8006) {
		return
	}
	if containsInt(n.OpenPorts, 8006) {
		n.Role = "PVE_HOST"
		n.Manageability = "agent_eligible"
		return
	}

	// Identify network OS / switch HTTP & SSH banners before falling back to generic Linux host
	bannerLower := strings.ToLower(sshBanner + " " + httpSrv)
	switch {
	case strings.Contains(bannerLower, "ctchttpd") || strings.Contains(bannerLower, "centec") || strings.Contains(bannerLower, "cnos"):
		if n.Vendor == "" {
			n.Vendor = "Centec Networks"
		}
		n.Role = "SWITCH"
		n.Manageability = "appliance"
		return
	case strings.Contains(bannerLower, "comware") || strings.Contains(bannerLower, "h3c"):
		if n.Vendor == "" {
			n.Vendor = "H3C / Comware"
		}
		n.Role = "SWITCH"
		n.Manageability = "appliance"
		return
	case strings.Contains(bannerLower, "cisco") || strings.Contains(bannerLower, "nx-os") || strings.Contains(bannerLower, "ruijie") || strings.Contains(bannerLower, "arista") || strings.Contains(bannerLower, "vrp") || strings.Contains(bannerLower, "junos"):
		n.Role = "SWITCH"
		n.Manageability = "appliance"
		return
	case strings.Contains(bannerLower, "mikrotik") || strings.Contains(bannerLower, "rosssh"):
		n.Role = "ROUTER"
		n.Manageability = "appliance"
		return
	}

	if containsInt(n.OpenPorts, 22) {
		if n.Role == "SWITCH" {
			return
		}
		n.Role = "LINUX_HOST"
		n.Manageability = "agent_eligible"
		return
	}
	if containsInt(n.OpenPorts, 179) {
		n.Role = "ROUTER"
		n.Manageability = "appliance"
		return
	}
	if containsInt(n.OpenPorts, 3389) {
		n.Role = "WINDOWS_HOST"
		n.Manageability = "unknown"
		return
	}
	if containsInt(n.OpenPorts, 80) || containsInt(n.OpenPorts, 443) {
		if n.Vendor == "ASPEED / BMC" || n.Vendor == "Dell / iDRAC" || n.Vendor == "HPE / iLO" {
			n.Role = "BMC"
		} else {
			n.Role = "APPLIANCE"
		}
		n.Manageability = "appliance"
		return
	}
	if n.Role == "" {
		n.Role = "UNKNOWN"
		n.Manageability = "unknown"
	}
}

func containsInt(list []int, target int) bool {
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}

// ParseProcNetARP parses Linux /proc/net/arp content into active ARPNeighbor entries.
func ParseProcNetARP(content string) []ARPNeighbor {
	var out []ARPNeighbor
	seen := make(map[string]struct{})
	for i, rawLine := range strings.Split(content, "\n") {
		if i == 0 {
			continue // skip header
		}
		fields := strings.Fields(rawLine)
		if len(fields) < 6 {
			continue
		}
		ip, flags, mac, iface := fields[0], fields[2], strings.ToLower(fields[3]), fields[5]
		if flags == "0x0" || mac == "00:00:00:00:00:00" || mac == "" {
			continue
		}
		key := ip + "|" + mac
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, ARPNeighbor{
			IP:    ip,
			MAC:   mac,
			Iface: iface,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].IP < out[j].IP })
	return out
}
