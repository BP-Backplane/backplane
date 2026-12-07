package master

import (
	"encoding/json"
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
	for _, n := range nodes {
		if includeChildren {
			if rep, ok := s.store.GetTopologyReport(n.ID); ok {
				for _, subNode := range rep.Graph.Nodes {
					if subNode.ID == n.ID {
						subNode.Status = n.Status
					}
					if _, dup := seenNodeIDs[subNode.ID]; !dup {
						seenNodeIDs[subNode.ID] = struct{}{}
						topo.Nodes = append(topo.Nodes, subNode)
					}
				}
				topo.Edges = append(topo.Edges, rep.Graph.Edges...)
				continue
			}
		}
		kind := graph.KindHost
		if n.Host.Virtualization.Platform == "pve" {
			kind = graph.KindHypervisor
		}
		seenNodeIDs[n.ID] = struct{}{}
		topo.Nodes = append(topo.Nodes, graph.Node{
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
	}
	writeJSON(w, http.StatusOK, topo)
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
