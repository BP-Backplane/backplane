// server_cluster.go — 集群总览、节点注册/查询/AI 总览与传感器合并 handler（自 server.go 纯结构拆分）。

package master

import (
	"encoding/json"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
	"github.com/hashicorp/yamux"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ModelInventoryItem summarizes hardware model counts across the cluster.
type ModelInventoryItem struct {
	Model  string `json:"model"`
	Vendor string `json:"vendor,omitempty"`
	Count  int    `json:"count"`
	Nodes  int    `json:"nodes"`
	Cores  int    `json:"cores,omitempty"`
}

// ClusterSummary aggregates cluster-wide CPU, memory, storage, network throughput, and CPU/GPU inventory.
type ClusterSummary struct {
	NodesTotal        int                  `json:"nodes_total"`
	NodesOnline       int                  `json:"nodes_online"`
	CPUCoresTotal     int                  `json:"cpu_cores_total"`
	CPUUsagePct       float64              `json:"cpu_usage_pct"`
	MemTotalBytes     uint64               `json:"mem_total_bytes"`
	MemUsedBytes      uint64               `json:"mem_used_bytes"`
	StorageTotalBytes uint64               `json:"storage_total_bytes"`
	StorageUsedBytes  uint64               `json:"storage_used_bytes"`
	NetRxBps          float64              `json:"net_rx_bps"`
	NetTxBps          float64              `json:"net_tx_bps"`
	CPUModels         []ModelInventoryItem `json:"cpu_models"`
	GPUModels         []ModelInventoryItem `json:"gpu_models"`
}

func (s *Server) handleClusterSummary(w http.ResponseWriter, r *http.Request) {
	nodes := requestPATScope(r).filterNodes(s.store.ListNodes())
	summary := ClusterSummary{
		NodesTotal: len(nodes),
		CPUModels:  []ModelInventoryItem{},
		GPUModels:  []ModelInventoryItem{},
	}

	var onlineCores int
	var weightedCPUSum float64

	type modelAgg struct {
		item  ModelInventoryItem
		nodes map[string]struct{}
	}
	cpuAgg := make(map[string]*modelAgg)
	gpuAgg := make(map[string]*modelAgg)

	for _, n := range nodes {
		summary.CPUCoresTotal += n.Host.CPUCores
		summary.MemTotalBytes += n.Host.MemTotalBytes

		stTotal := n.LastHeartbeat.StorageTotalBytes
		stUsed := n.LastHeartbeat.StorageUsedBytes
		if stTotal == 0 {
			stTotal = n.Host.StorageTotalBytes
			stUsed = n.Host.StorageUsedBytes
		}
		summary.StorageTotalBytes += stTotal
		summary.StorageUsedBytes += stUsed

		if n.Status == graph.StatusOnline {
			summary.NodesOnline++
			memUsed := n.LastHeartbeat.MemUsedBytes
			if memUsed == 0 {
				memUsed = n.Host.MemUsedBytes
			}
			summary.MemUsedBytes += memUsed
			summary.NetRxBps += n.LastHeartbeat.NetRxBps
			summary.NetTxBps += n.LastHeartbeat.NetTxBps

			if n.Host.CPUCores > 0 {
				onlineCores += n.Host.CPUCores
				weightedCPUSum += n.LastHeartbeat.CPUUsagePct * float64(n.Host.CPUCores)
			}
		}

		rep, hasRep := s.store.GetTopologyReport(n.ID)
		sockets := 0
		if hasRep {
			for _, gn := range rep.Graph.Nodes {
				switch gn.Kind {
				case graph.KindCPUSocket:
					sockets++
				case graph.KindGPU:
					model := strings.TrimSpace(gn.Name)
					if model == "" {
						model = "Unknown GPU"
					}
					vendor := ""
					if gn.Metadata != nil {
						vendor, _ = gn.Metadata["vendor"].(string)
					}
					agg, ok := gpuAgg[model]
					if !ok {
						agg = &modelAgg{
							item:  ModelInventoryItem{Model: model, Vendor: vendor},
							nodes: make(map[string]struct{}),
						}
						gpuAgg[model] = agg
					}
					if agg.item.Vendor == "" && vendor != "" {
						agg.item.Vendor = vendor
					}
					agg.item.Count++
					agg.nodes[n.ID] = struct{}{}
				}
			}
		}
		// Do not fabricate 1 socket when topology hasn't reported CPU sockets yet; Count=0 indicates unknown.
		cpuModel := strings.TrimSpace(n.Host.CPUModel)
		if cpuModel == "" {
			cpuModel = "Unknown CPU"
		}
		cAgg, ok := cpuAgg[cpuModel]
		if !ok {
			cAgg = &modelAgg{
				item:  ModelInventoryItem{Model: cpuModel},
				nodes: make(map[string]struct{}),
			}
			cpuAgg[cpuModel] = cAgg
		}
		cAgg.item.Count += sockets
		cAgg.item.Cores += n.Host.CPUCores
		cAgg.nodes[n.ID] = struct{}{}
	}

	if onlineCores > 0 {
		summary.CPUUsagePct = math.Round((weightedCPUSum/float64(onlineCores))*10) / 10
	}

	for _, agg := range cpuAgg {
		agg.item.Nodes = len(agg.nodes)
		summary.CPUModels = append(summary.CPUModels, agg.item)
	}
	sort.Slice(summary.CPUModels, func(i, j int) bool {
		if summary.CPUModels[i].Count != summary.CPUModels[j].Count {
			return summary.CPUModels[i].Count > summary.CPUModels[j].Count
		}
		if summary.CPUModels[i].Cores != summary.CPUModels[j].Cores {
			return summary.CPUModels[i].Cores > summary.CPUModels[j].Cores
		}
		return summary.CPUModels[i].Model < summary.CPUModels[j].Model
	})

	for _, agg := range gpuAgg {
		agg.item.Nodes = len(agg.nodes)
		summary.GPUModels = append(summary.GPUModels, agg.item)
	}
	sort.Slice(summary.GPUModels, func(i, j int) bool {
		if summary.GPUModels[i].Count != summary.GPUModels[j].Count {
			return summary.GPUModels[i].Count > summary.GPUModels[j].Count
		}
		if summary.GPUModels[i].Nodes != summary.GPUModels[j].Nodes {
			return summary.GPUModels[i].Nodes > summary.GPUModels[j].Nodes
		}
		return summary.GPUModels[i].Model < summary.GPUModels[j].Model
	})

	writeJSON(w, http.StatusOK, summary)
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

	s.settingsMu.RLock()
	hbSec := int(s.cfg.HeartbeatInterval.Seconds())
	s.settingsMu.RUnlock()
	if hbSec <= 0 {
		hbSec = 5
	}
	s.logger.Printf("enrolled new node: id=%s hostname=%s os=%s", rec.ID, rec.Host.Hostname, rec.Host.OSPretty)
	writeJSON(w, http.StatusCreated, protocol.EnrollResponse{
		NodeID:               rec.ID,
		NodeSecret:           rec.Secret,
		HeartbeatIntervalSec: hbSec,
	})
}

func (s *Server) handleAgentConnect(w http.ResponseWriter, r *http.Request) {
	nodeID := r.Header.Get(protocol.HeaderNodeID)
	nodeSecret := r.Header.Get(protocol.HeaderNodeSecret)
	if !s.store.VerifyNodeSecret(nodeID, nodeSecret) {
		s.logger.Printf("agent authentication failed: node_id=%s remote=%s", nodeID, r.RemoteAddr)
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
	nodes := requestPATScope(r).filterNodes(s.store.ListNodes())
	writeJSON(w, http.StatusOK, map[string]any{
		"nodes": nodes,
		"count": len(nodes),
	})
}

func (s *Server) handleGetNode(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rec, ok := s.store.GetNode(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	writeJSON(w, http.StatusOK, rec.PublicView())
}

// handleAIOverviewAttributed 是 GET /api/v1/ai/overview 的 PAT 作用域包装版：
// 复刻 handleAIOverview 的刷新逻辑，并在受限令牌下按 node_ids 过滤 Nodes/ManualEndpoints。
func (s *Server) handleAIOverviewAttributed(w http.ResponseWriter, r *http.Request) {
	refresh := r.URL.Query().Get("refresh")
	if refresh == "1" || strings.EqualFold(refresh, "true") {
		s.aiMonitor.RefreshAll(r.Context())
	} else {
		s.aiMonitor.mu.RLock()
		empty := len(s.aiMonitor.snapshots) == 0 && len(s.aiMonitor.clusterTrends) == 0
		s.aiMonitor.mu.RUnlock()
		if empty {
			s.aiMonitor.RefreshAll(r.Context())
		}
	}
	resp := s.aiMonitor.Overview()
	scopeAIOverviewResponse(s, &resp, requestPATScope(r))
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGetNodeTopology(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	nodeRec, ok := s.store.GetNode(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	rep, ok := s.store.GetTopologyReport(id)
	if !ok {
		rep = &protocol.NodeTopologyReport{
			NodeID: id,
			Graph:  graph.TopologyGraph{Nodes: []graph.Node{}, Edges: []graph.Edge{}},
		}
	} else {
		repCopy := *rep
		repCopy.Sensors = append([]protocol.SensorReading(nil), rep.Sensors...)
		rep = &repCopy
	}
	s.mergeBoundRedfishSensors(nodeRec, rep)
	sensorHist := s.store.GetSensorHistory(id)
	if r.URL.Query().Get("history") == "24h" {
		sensorHist = s.store.GetSensorHistory24h(id)
	}
	var hasAIServices bool
	var aiServiceCount int
	var aiSnapshotReady bool
	if s.aiMonitor != nil {
		hasAIServices, aiServiceCount, aiSnapshotReady = s.aiMonitor.NodeAIPresence(id)
	}
	writeJSON(w, http.StatusOK, struct {
		*protocol.NodeTopologyReport
		Layout          map[string]NodeLayoutOverride `json:"layout,omitempty"`
		SensorHistory   []SensorSnapshot              `json:"sensor_history,omitempty"`
		HasAIServices   bool                          `json:"has_ai_services"`
		AIServiceCount  int                           `json:"ai_service_count,omitempty"`
		AISnapshotReady bool                          `json:"ai_snapshot_ready,omitempty"`
	}{
		NodeTopologyReport: rep,
		Layout:             s.store.GetNodeLayout(id),
		SensorHistory:      sensorHist,
		HasAIServices:      hasAIServices,
		AIServiceCount:     aiServiceCount,
		AISnapshotReady:    aiSnapshotReady,
	})
}

func (s *Server) handleGetNodeMetricsHistory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.store.GetNode(id); !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	var sinceTS int64
	if raw := strings.TrimSpace(r.URL.Query().Get("since_ts")); raw != "" {
		sinceTS, _ = strconv.ParseInt(raw, 10, 64)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"node_id": id,
		"history": s.store.GetNodeMetricsHistory(id, sinceTS),
	})
}

func (s *Server) handleGetNodeKernelLogs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.store.GetNode(id); !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	entries := s.store.GetNodeKernelLogs(id)
	total := len(entries)
	incremental := false
	if raw := strings.TrimSpace(r.URL.Query().Get("since_idx")); raw != "" {
		if sinceIdx, err := strconv.Atoi(raw); err == nil && sinceIdx > 0 && sinceIdx <= total {
			entries = entries[sinceIdx:]
			incremental = true
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"node_id":     id,
		"entries":     entries,
		"total":       total,
		"incremental": incremental,
	})
}

func (s *Server) mergeBoundRedfishSensors(nodeRec *NodeRecord, rep *protocol.NodeTopologyReport) {
	if nodeRec == nil || rep == nil {
		return
	}
	bmcIP := strings.TrimSpace(nodeRec.Host.BMC.IP)
	if bmcIP == "" {
		return
	}
	s.applianceMu.RLock()
	cached := s.applianceCache[bmcIP]
	s.applianceMu.RUnlock()
	if cached == nil {
		return
	}
	rawRF, ok := cached["redfish"]
	if !ok || rawRF == nil {
		return
	}
	var rfMap map[string]any
	if m, ok := rawRF.(map[string]any); ok {
		rfMap = m
	} else if b, err := json.Marshal(rawRF); err == nil {
		_ = json.Unmarshal(b, &rfMap)
	}
	if rfMap == nil {
		return
	}

	hasFan := false
	for _, sr := range rep.Sensors {
		if sr.Kind == "fan" {
			hasFan = true
			break
		}
	}
	if !hasFan {
		if rawFans, ok := rfMap["fans"].([]any); ok {
			for _, item := range rawFans {
				fm, ok := item.(map[string]any)
				if !ok {
					continue
				}
				name, _ := fm["name"].(string)
				val, okVal := fm["value"].(float64)
				unit, _ := fm["unit"].(string)
				if name == "" || !okVal {
					continue
				}
				if unit == "" {
					unit = "RPM"
				}
				rep.Sensors = append(rep.Sensors, protocol.SensorReading{
					Name:   name,
					Kind:   "fan",
					Value:  val,
					Unit:   unit,
					Source: "redfish",
				})
			}
		}
	}

	if watts, ok := rfMap["power_watts"].(float64); ok && watts > 0 {
		rep.Sensors = append(rep.Sensors, protocol.SensorReading{
			Name:   "BMC 整机功耗",
			Kind:   "power",
			Value:  watts,
			Unit:   "W",
			Source: "redfish",
		})
	}
}
