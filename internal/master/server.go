package master

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// Config defines runtime settings for the Master HTTP/WebSocket server.
type Config struct {
	ListenAddr        string
	DataDir           string
	HeartbeatInterval time.Duration
	HeartbeatTimeout  time.Duration
	InitialToken      string
	ReusableToken     bool
	WebFS             fs.FS
}

// Server exposes Master's control plane REST API, UI WebSocket events, and agent tunnel endpoint.
type Server struct {
	cfg      Config
	store    Store
	hub      *Hub
	events   *EventBroadcaster
	logger   *log.Logger
	upgrader websocket.Upgrader
	mux      *http.ServeMux
}

// NewServer constructs a configured Master HTTP handler.
func NewServer(cfg Config, store Store, hub *Hub, logger *log.Logger, events ...*EventBroadcaster) *Server {
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 5 * time.Second
	}
	if logger == nil {
		logger = log.Default()
	}
	eb := NewEventBroadcaster()
	if len(events) > 0 && events[0] != nil {
		eb = events[0]
	}
	s := &Server{
		cfg:    cfg,
		store:  store,
		hub:    hub,
		events: eb,
		logger: logger,
		upgrader: websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool { return true },
		},
		mux: http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

// Handler returns the root http.Handler.
func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	s.mux.HandleFunc("POST /api/v1/enroll", s.handleEnroll)
	s.mux.HandleFunc("GET /api/v1/agent/connect", s.handleAgentConnect)
	s.mux.HandleFunc("GET /api/v1/ws/events", s.handleWSEvents)
	s.mux.HandleFunc("GET /api/v1/nodes", s.handleListNodes)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}", s.handleGetNode)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}/topology", s.handleGetNodeTopology)
	s.mux.HandleFunc("PUT /api/v1/nodes/{id}/topology/layout", s.handleSaveNodeLayout)
	s.mux.HandleFunc("GET /api/v1/topology", s.handleTopology)
	s.mux.HandleFunc("POST /api/v1/tokens", s.handleCreateToken)

	if s.cfg.WebFS != nil {
		s.mux.Handle("/", s.handleSPA(s.cfg.WebFS))
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":          "ok",
		"active_sessions": s.hub.ActiveCount(),
		"total_nodes":     len(s.store.ListNodes()),
	})
}

func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	var req protocol.EnrollRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid enroll request body")
		return
	}
	if req.Token == "" {
		writeJSONError(w, http.StatusBadRequest, "token is required")
		return
	}

	ok, err := s.store.ValidateAndConsumeToken(req.Token)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "token validation failed")
		return
	}
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "invalid or expired enrollment token")
		return
	}

	idHex, err := randomHex(6)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to allocate node id")
		return
	}
	secretHex, err := randomHex(24)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to allocate node secret")
		return
	}

	now := time.Now().UTC()
	rec := &NodeRecord{
		ID:           "node-" + idHex,
		Secret:       secretHex,
		Status:       graph.StatusOffline,
		AgentVersion: req.AgentVersion,
		Host:         req.Host,
		LastSeen:     now,
		CreatedAt:    now,
	}
	if err := s.store.SaveNode(rec); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save node")
		return
	}

	s.logger.Printf("enrolled new node: id=%s hostname=%s os=%s", rec.ID, rec.Host.Hostname, rec.Host.OSPretty)
	writeJSON(w, http.StatusCreated, protocol.EnrollResponse{
		NodeID:               rec.ID,
		NodeSecret:           rec.Secret,
		HeartbeatIntervalSec: int(s.cfg.HeartbeatInterval.Seconds()),
	})
}

func (s *Server) handleAgentConnect(w http.ResponseWriter, r *http.Request) {
	nodeID := r.Header.Get(protocol.HeaderNodeID)
	nodeSecret := r.Header.Get(protocol.HeaderNodeSecret)
	if !s.store.VerifyNodeSecret(nodeID, nodeSecret) {
		writeJSONError(w, http.StatusUnauthorized, "invalid node credentials")
		return
	}

	ws, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.logger.Printf("websocket upgrade failed (node_id=%s): %v", nodeID, err)
		return
	}

	session, err := yamux.Server(protocol.NewWSNetConn(ws), protocol.DefaultYamuxConfig())
	if err != nil {
		_ = ws.Close()
		s.logger.Printf("yamux server init failed (node_id=%s): %v", nodeID, err)
		return
	}

	go s.hub.ServeSession(nodeID, session)
}

func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) {
	nodes := s.store.ListNodes()
	writeJSON(w, http.StatusOK, map[string]any{
		"nodes": nodes,
		"count": len(nodes),
	})
}

func (s *Server) handleGetNode(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rec, ok := s.store.GetNode(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "node not found")
		return
	}
	writeJSON(w, http.StatusOK, rec.PublicView())
}

func (s *Server) handleGetNodeTopology(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.store.GetNode(id); !ok {
		writeJSONError(w, http.StatusNotFound, "node not found")
		return
	}
	rep, ok := s.store.GetTopologyReport(id)
	if !ok {
		rep = &protocol.NodeTopologyReport{
			NodeID: id,
			Graph:  graph.TopologyGraph{Nodes: []graph.Node{}, Edges: []graph.Edge{}},
		}
	}
	writeJSON(w, http.StatusOK, struct {
		*protocol.NodeTopologyReport
		Layout map[string]NodeLayoutOverride `json:"layout,omitempty"`
	}{
		NodeTopologyReport: rep,
		Layout:             s.store.GetNodeLayout(id),
	})
}

func (s *Server) handleSaveNodeLayout(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.store.GetNode(id); !ok {
		writeJSONError(w, http.StatusNotFound, "node not found")
		return
	}
	var layout map[string]NodeLayoutOverride
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&layout); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid layout body")
		return
	}
	if err := s.store.SaveNodeLayout(id, layout); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "saved", "count": len(layout)})
}

func (s *Server) handleSPA(webFS fs.FS) http.Handler {
	fileServer := http.FileServerFS(webFS)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
		cleanPath := strings.TrimPrefix(r.URL.Path, "/")
		if cleanPath == "" {
			cleanPath = "index.html"
		}
		if _, err := fs.Stat(webFS, cleanPath); err != nil {
			// SPA fallback to index.html for client-side routes.
			r2 := r.Clone(r.Context())
			r2.URL.Path = "/"
			fileServer.ServeHTTP(w, r2)
			return
		}
		fileServer.ServeHTTP(w, r)
	})
}

func (s *Server) handleTopology(w http.ResponseWriter, r *http.Request) {
	includeChildren := r.URL.Query().Get("include") == "children"
	nodes := s.store.ListNodes()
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
	}

	subnetHosts := make(map[string][]string)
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
		if n.Host.Virtualization.Platform == "pve" {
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
			},
		})

		for _, ip := range n.Host.PrimaryIPs {
			if prefix := ipv4Slash24(ip); prefix != "" {
				subnetHosts[prefix] = append(subnetHosts[prefix], n.ID)
			}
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
						addNode(subNode)
						if subNode.Metadata != nil {
							switch macList := subNode.Metadata["macs"].(type) {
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

	// Emit shared L2/L3 subnet hubs when >=2 hosts share a /24 or discovered neighbors exist.
	for prefix, hostIDs := range subnetHosts {
		if len(hostIDs) < 2 {
			continue
		}
		hubID := "subnet:" + prefix
		addNode(graph.Node{
			ID:     hubID,
			Kind:   graph.KindVirtualHub,
			Name:   prefix + ".0/24",
			Status: graph.StatusOnline,
			Metadata: map[string]any{
				"cidr":       prefix + ".0/24",
				"host_count": len(hostIDs),
			},
		})
		for _, hid := range hostIDs {
			addEdge(graph.Edge{
				ID:       fmt.Sprintf("e:subnet:%s->%s", hid, hubID),
				From:     hid,
				To:       hubID,
				Relation: graph.RelConnectsTo,
				Metadata: map[string]any{"cidr": prefix + ".0/24"},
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
			if existing, ok := gNode.Metadata["ips"].([]string); ok {
				ips = existing
			}
			ips = append(ips, ip)
			gNode.Metadata["ips"] = ips
			gNode.Metadata["ip"] = ips[0]
			continue
		}
		if discCount >= 24 {
			break
		}
		prefix := ipv4Slash24(ip)
		hubID := "subnet:" + prefix
		if _, hasHub := seenNodeIDs[hubID]; !hasHub {
			addNode(graph.Node{
				ID:     hubID,
				Kind:   graph.KindVirtualHub,
				Name:   prefix + ".0/24",
				Status: graph.StatusOnline,
				Metadata: map[string]any{
					"cidr":       prefix + ".0/24",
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
							Metadata: map[string]any{"cidr": prefix + ".0/24"},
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
		switch ent.role {
		case "ROUTER":
			nodeKind = graph.KindRouter
			nodeID = "router:" + ip
			nodeStatus = graph.StatusOnline
		case "SWITCH":
			nodeKind = graph.KindSwitch
			nodeID = "switch:arp:" + ip
			nodeStatus = graph.StatusOnline
		}

		addNode(graph.Node{
			ID:     nodeID,
			Kind:   nodeKind,
			Name:   ip,
			Status: nodeStatus,
			Metadata: map[string]any{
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
			},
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

func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reusable   bool `json:"reusable"`
		TTLSeconds int  `json:"ttl_seconds"`
	}
	if r.ContentLength > 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}
	var ttl time.Duration
	if body.TTLSeconds > 0 {
		ttl = time.Duration(body.TTLSeconds) * time.Second
	}
	tok, err := s.store.CreateToken(body.Reusable, ttl)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to create token")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"token":    tok,
		"reusable": body.Reusable,
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
