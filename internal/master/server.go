package master

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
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
	AgentBinDir       string
	HeartbeatInterval time.Duration
	HeartbeatTimeout  time.Duration
	InitialToken      string
	ReusableToken     bool
	WebFS             fs.FS
	SettingsStore     *SettingsStore
	ActiveDBDriver    string
	RestartFn         func()
	StartTimeUnix     int64
	AlertStore        *AlertStore
	AuditStore        *AuditStore
	WebServicesStore  *webservicesTargetStore
}

// CommandExecutor 抽象 Master 通过在线节点 Agent 下发指令的能力，便于批量探测注入假实现做单测。
type CommandExecutor interface {
	ExecuteCommand(ctx context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error)
	HasSession(nodeID string) bool
	ActiveCount() int
}

// Server exposes Master's control plane REST API, UI WebSocket events, and agent tunnel endpoint.
type Server struct {
	cfg            Config
	store          Store
	hub            *Hub
	executor       CommandExecutor
	events         *EventBroadcaster
	aiMonitor      *AIMonitor
	logger         *log.Logger
	upgrader       websocket.Upgrader
	mux            *http.ServeMux
	applianceMu    sync.RWMutex
	applianceCache map[string]map[string]any
	bmcAuth        bmcPersistedState
	// wsTargets 持久化各节点 Web 服务目标配置（含只写凭据，凭据永不回显）。
	wsTargets *webservicesTargetStore
	// webOverview 全集群 Web 服务总览的聚合状态（短 TTL 缓存 + 单飞）。
	// 正常路径由 NewServer 初始化；webOverview() 对 nil 做兜底，
	// 保证零值构造 *Server 的单测也能工作（状态内聚于 Server 实例）。
	webOverview *webOverviewState
	// auditStore 为 nil 表示初始化降级（GET /api/v1/audit 一律 503，写路径埋点静默跳过）；
	// 由 alertCloseMu/alertClosed 守卫与告警子系统同一路径内对称关闭（只关一次）。
	auditStore *AuditStore
	// 告警中心三件套：alertStore 为 nil 表示初始化降级（相关告警 handler 一律 500）；
	// webhookDisp/alertEval 仅在 alertStore 非 nil 时创建，节点删除级联清理依赖二者非 nil。
	alertStore   *AlertStore
	webhookDisp  *WebhookDispatcher
	alertEval    *AlertEvaluator
	alertCloseMu sync.Mutex
	alertClosed  bool
	// perfMu 保护 perfCache 与 perfFlight；perfFlight 按节点防重入进行中的诊断采集。
	perfMu     sync.Mutex
	perfCache  map[string]*protocol.PerfAnalysisReport
	perfFlight map[string]*perfAnalysisTask
	// perfCacheTTL 诊断缓存最短有效时长（默认 perfAnalysisRefreshTTL，便于单测注入）。
	// 由 perfMu 保护读写。
	perfCacheTTL time.Duration

	settingsMu    sync.RWMutex
	settingsStore *SettingsStore
}

// BmcCredential stores Redfish/BMC access credentials on Master.
type BmcCredential struct {
	Username string `json:"username"`
	Password string `json:"password,omitempty"`
}

type bmcPersistedState struct {
	DefaultAuth  BmcCredential            `json:"default_auth,omitempty"`
	PerHostAuth  map[string]BmcCredential `json:"per_host_auth,omitempty"`
	LastError    map[string]string        `json:"last_error,omitempty"`
	LastProbedAt map[string]int64         `json:"last_probed_at,omitempty"`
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
	if cfg.StartTimeUnix <= 0 {
		cfg.StartTimeUnix = time.Now().Unix()
	}
	settingsStore := cfg.SettingsStore
	if settingsStore == nil {
		settingsStore, _ = LoadOrInitSettings(cfg.DataDir, cfg.HeartbeatInterval, cfg.HeartbeatTimeout)
	}
	s := &Server{
		cfg:      cfg,
		store:    store,
		hub:      hub,
		executor: hub,
		events:   eb,
		logger:   logger,
		upgrader: websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool { return true },
		},
		mux:            http.NewServeMux(),
		applianceCache: make(map[string]map[string]any),
		bmcAuth: bmcPersistedState{
			PerHostAuth:  make(map[string]BmcCredential),
			LastError:    make(map[string]string),
			LastProbedAt: make(map[string]int64),
		},
		perfCache:     make(map[string]*protocol.PerfAnalysisReport),
		perfFlight:    make(map[string]*perfAnalysisTask),
		perfCacheTTL:  perfAnalysisRefreshTTL,
		settingsStore: settingsStore,
	}
	if cfg.WebServicesStore != nil {
		s.wsTargets = cfg.WebServicesStore
	} else {
		s.wsTargets = newWebservicesTargetStore(cfg.DataDir)
	}
	s.webOverview = &webOverviewState{ttl: webOverviewCacheTTL}
	if s.executor == nil {
		s.executor = s.hub
	}
	s.aiMonitor = NewAIMonitor(store, s.executor, logger)
	s.initAlertSubsystem(logger)
	s.initAuditStore(logger)
	s.loadBMCState()
	if s.settingsStore != nil {
		s.applySettingsToRuntime(s.settingsStore.Get())
	}
	if s.hub != nil && s.settingsStore != nil {
		s.hub.SetOnConnected(func(nodeID string) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			_ = s.pushIntervalsToNode(ctx, nodeID, s.currentAgentIntervals())
		})
	}
	s.registerRoutes()
	return s
}

// initAlertSubsystem 初始化告警中心（AlertStore → WebhookDispatcher → AlertEvaluator）。
// AlertStore 初始化失败不阻断 Master 启动：alertStore 保持 nil，相关 handler 降级 500。
func (s *Server) initAlertSubsystem(logger *log.Logger) {
	alerts := s.cfg.AlertStore
	if alerts == nil {
		var err error
		alerts, err = newAlertStore(s.cfg.DataDir)
		if err != nil {
			logger.Printf("warning: alert store 初始化失败，告警中心 API 将不可用: %v", err)
			return
		}
	}
	s.alertStore = alerts
	s.webhookDisp = newWebhookDispatcher(alerts)
	s.alertEval = newAlertEvaluator(s.store, alerts, s.webhookDisp, s.events)
}

// initAuditStore 初始化审计存储。初始化失败不阻断 Master 启动：auditStore 保持 nil，
// GET /api/v1/audit 降级 503，写路径埋点静默跳过（审计是附加观测数据，丢盘不丢业务）。
func (s *Server) initAuditStore(logger *log.Logger) {
	st := s.cfg.AuditStore
	if st == nil {
		var err error
		st, err = newAuditStore(s.cfg.DataDir)
		if err != nil {
			logger.Printf("warning: 审计存储初始化失败，审计查询接口将不可用（不影响业务）: %v", err)
			return
		}
	}
	st.SetLogger(logger)
	s.auditStore = st
}

// NewServerWithExecutor 与 NewServer 一致，但允许注入自定义指令执行器（如批量探测单测中的假 Hub 实现）。
func NewServerWithExecutor(cfg Config, store Store, hub *Hub, executor CommandExecutor, logger *log.Logger, events ...*EventBroadcaster) *Server {
	s := NewServer(cfg, store, hub, logger, events...)
	if executor != nil {
		s.executor = executor
		s.aiMonitor.SetExecutor(executor)
	}
	return s
}

// AIMonitor returns the server's AI service monitor & 30-minute trend collector.
func (s *Server) AIMonitor() *AIMonitor {
	return s.aiMonitor
}

// Handler returns the root http.Handler.
func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/v1/cluster/summary", s.handleClusterSummary)
	s.mux.HandleFunc("POST /api/v1/enroll", s.handleEnroll)
	s.mux.HandleFunc("GET /api/v1/agent/connect", s.handleAgentConnect)
	s.mux.HandleFunc("GET /api/v1/ws/events", s.handleWSEvents)
	s.mux.HandleFunc("GET /api/v1/nodes", s.handleListNodes)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}", s.handleGetNode)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}/topology", s.handleGetNodeTopology)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}/metrics/history", s.handleGetNodeMetricsHistory)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}/kernel-logs", s.handleGetNodeKernelLogs)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}/ai", s.handleNodeAI)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}/terminal", s.handleNodeTerminalWS)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}/files/download", s.handleNodeFileDownload)
	s.mux.HandleFunc("POST /api/v1/nodes/{id}/files/upload", s.handleNodeFileUpload)
	s.mux.HandleFunc("PUT /api/v1/nodes/{id}/topology/layout", s.handleSaveNodeLayout)
	s.mux.HandleFunc("POST /api/v1/nodes/{id}/command", s.handleNodeCommand)
	s.mux.HandleFunc("GET /api/v1/ai/overview", s.handleAIOverview)
	s.mux.HandleFunc("GET /api/v1/ai/endpoints", s.handleListManualAIEndpoints)
	// 写路径改指审计包装 handler（复刻校验+store+PollNode 逻辑并在成功后记审计）；
	// ai_monitor.go 为禁改文件，原 handler 保留未动。
	s.mux.HandleFunc("POST /api/v1/ai/endpoints", s.handleUpsertManualAIEndpointAudit)
	s.mux.HandleFunc("DELETE /api/v1/ai/endpoints/{id}", s.handleDeleteManualAIEndpointAudit)
	s.mux.HandleFunc("GET /api/v1/audit", s.handleListAuditEvents)
	s.mux.HandleFunc("POST /api/v1/appliances/probe", s.handleProbeAppliance)
	s.mux.HandleFunc("POST /api/v1/bmc/probe-batch", s.handleBatchProbeBMC)
	s.mux.HandleFunc("POST /api/v1/bmc/power", s.handleBMCPowerPower)
	s.mux.HandleFunc("GET /api/v1/bmc", s.handleListBMCs)
	s.mux.HandleFunc("PUT /api/v1/bmc/credentials", s.handleUpdateBMCCredentials)
	s.mux.HandleFunc("GET /api/v1/topology", s.handleTopology)
	s.mux.HandleFunc("POST /api/v1/tokens", s.handleCreateToken)
	s.registerWebservicesRoutes(s.mux)
	s.RegisterWebOverviewRoutes(s.mux)
	s.mux.HandleFunc("GET /install-agent.sh", s.handleInstallAgentScript)
	s.mux.HandleFunc("GET /install-agent.ps1", s.handleInstallAgentPS1)
	s.mux.HandleFunc("GET /downloads/{filename}", s.handleDownloadAgentBinary)

	s.registerAlertsRoutes(s.mux)

	s.mux.HandleFunc("GET /api/v1/system/info", s.handleGetSystemInfo)
	s.mux.HandleFunc("GET /api/v1/system/settings", s.handleGetSettings)
	s.mux.HandleFunc("PUT /api/v1/system/settings", s.handlePutSettings)
	s.mux.HandleFunc("POST /api/v1/system/intervals/broadcast", s.handleBroadcastIntervals)
	s.mux.HandleFunc("POST /api/v1/system/restart", s.handleRestartMaster)
	s.mux.HandleFunc("GET /api/v1/system/update/check", s.handleCheckUpdates)
	s.mux.HandleFunc("POST /api/v1/system/update/master", s.handleUpdateMaster)
	s.mux.HandleFunc("POST /api/v1/system/update/agents", s.handleBatchUpdateAgents)
	s.mux.HandleFunc("POST /api/v1/system/db/test", s.handleTestDBConnection)
	s.mux.HandleFunc("POST /api/v1/system/db/migrate", s.handleMigrateDB)

	if s.cfg.WebFS != nil {
		s.mux.Handle("/", s.handleSPA(s.cfg.WebFS))
	}
}

// StartAlertEvaluator 启动告警评估后台循环（interval<=0 时用默认间隔）。
// 幂等（内部 startOnce），未初始化 alertStore 时静默跳过。
func (s *Server) StartAlertEvaluator(interval time.Duration) {
	if s.alertEval == nil {
		return
	}
	s.alertEval.Start(interval)
}

// AlertEvaluator 返回评估器实例（可能为 nil，表示 alertStore 初始化降级）。
func (s *Server) AlertEvaluator() *AlertEvaluator {
	return s.alertEval
}

// Close 优雅关闭告警与审计子系统：先停评估循环（内部含 AlertStore 落盘 Close），
// 再把 alertStore 置 nil 使并发中的告警 handler 走 500 降级路径而非触碰已关闭的 store；
// 同一路径内对称关闭 auditStore（置 nil 与 handleListAuditEvents 的加锁读对称，
// 落盘 Close 在锁外执行，只关一次）。幂等安全：重复调用直接返回。
func (s *Server) Close() error {
	s.alertCloseMu.Lock()
	if s.alertClosed {
		s.alertCloseMu.Unlock()
		return nil
	}
	s.alertClosed = true
	ev := s.alertEval
	s.alertEval = nil
	// alertStore/auditStore 置 nil 与 requireAlertStore/handleListAuditEvents 的加锁读对称（必须在锁内）；
	// 各自的落盘 Close() 仍在锁外执行，保持 store 生命周期晚于业务停止的语义。
	s.alertStore = nil
	auditStore := s.auditStore
	s.auditStore = nil
	s.alertCloseMu.Unlock()
	var firstErr error
	if ev != nil {
		// ev.Close 内部会执行 alerts.Close()（Stop 之后）。
		if err := ev.Close(); err != nil {
			firstErr = err
		}
	}
	if auditStore != nil {
		// 审计落盘失败仅记日志，绝不覆盖/中断告警侧的关闭结果（best-effort）。
		if err := auditStore.Close(); err != nil && firstErr == nil {
			s.logger.Printf("warning: 审计存储关闭落盘失败: %v", err)
		}
	}
	return firstErr
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	totalNodes, onlineNodes := s.store.NodeCounts()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":          "ok",
		"active_sessions": s.executor.ActiveCount(),
		"online_nodes":    onlineNodes,
		"total_nodes":     totalNodes,
	})
}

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
	nodes := s.store.ListNodes()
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
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	writeJSON(w, http.StatusOK, rec.PublicView())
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
	writeJSON(w, http.StatusOK, struct {
		*protocol.NodeTopologyReport
		Layout        map[string]NodeLayoutOverride `json:"layout,omitempty"`
		SensorHistory []SensorSnapshot              `json:"sensor_history,omitempty"`
	}{
		NodeTopologyReport: rep,
		Layout:             s.store.GetNodeLayout(id),
		SensorHistory:      sensorHist,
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

func (s *Server) handleSaveNodeLayout(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.store.GetNode(id); !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	var layout map[string]NodeLayoutOverride
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&layout); err != nil {
		writeJSONError(w, http.StatusBadRequest, "拓扑布局请求格式无效")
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
			writeJSONError(w, http.StatusNotFound, "未找到目标接口")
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

func (s *Server) handleNodeCommand(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("id")
	if _, ok := s.store.GetNode(nodeID); !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	var req protocol.CommandRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256*1024)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "远程指令请求格式无效")
		return
	}
	if req.Action == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少指令动作参数 (action)")
		return
	}
	var dmesgSinceIdx int
	if req.Action == "dmesg_logs" {
		if req.Params != nil {
			if v, ok := req.Params["since_idx"].(float64); ok && v > 0 {
				dmesgSinceIdx = int(v)
			}
		}
		// Attach last persisted log anchor so Agent can return only newly appended delta lines over Yamux.
		if existing := s.store.GetNodeKernelLogs(nodeID); len(existing) > 0 {
			last := existing[len(existing)-1]
			if req.Params == nil {
				req.Params = make(map[string]any)
			}
			req.Params["tail_anchor"] = map[string]any{
				"level":   last.Level,
				"time":    last.Time,
				"message": last.Message,
			}
		}
	}
	if req.Action == "ai_service_benchmark" && req.Params != nil {
		manualID, _ := req.Params["manual_id"].(string)
		existingKey, _ := req.Params["api_key"].(string)
		if manualID != "" && existingKey == "" {
			if ep, ok := s.store.GetManualAIEndpoint(manualID); ok && ep.APIKey != "" {
				req.Params["api_key"] = ep.APIKey
			}
		}
	}
	cmdCtx := r.Context()
	switch req.Action {
	case "apt_update", "apt_mirror_apply", "apt_sources_save",
		"pkg_update", "pkg_mirror_apply", "pkg_sources_save",
		"ai_ollama_action", "fs_set_perms":
		var cancel context.CancelFunc
		cmdCtx, cancel = context.WithTimeout(r.Context(), 125*time.Second)
		defer cancel()
	case "ai_service_benchmark":
		var cancel context.CancelFunc
		cmdCtx, cancel = context.WithTimeout(r.Context(), 50*time.Second)
		defer cancel()
	case protocol.ActionNetProbe, protocol.ActionNetFirewallStatus:
		// 网络诊断类指令收敛为 20s（原先落默认 130s 等待过长）。
		var cancel context.CancelFunc
		cmdCtx, cancel = context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
	case "ai_service_control":
		var cancel context.CancelFunc
		cmdCtx, cancel = context.WithTimeout(r.Context(), 40*time.Second)
		defer cancel()
	case protocol.ActionRuntimeList, protocol.ActionRuntimeLogs:
		// 运行时只读枚举/日志拉取收敛为 20s（与 net_probe 同款短超时，防挂死占用会话）。
		var cancel context.CancelFunc
		cmdCtx, cancel = context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
	case "fs_delete", protocol.ActionRuntimeControl:
		// 运行时控制与递归删除略大于 Agent 侧 60s 执行上限，取 65s。
		var cancel context.CancelFunc
		cmdCtx, cancel = context.WithTimeout(r.Context(), 65*time.Second)
		defer cancel()
	}
	resp, err := s.executor.ExecuteCommand(cmdCtx, nodeID, req)
	if err != nil {
		// 传输层失败（超时/断流/无会话）：在 502 提前 return 前补记 failed 审计，
		// 否则其后的 recordAuditForNodeCommand 永不可达，exec_error 分支死代码。
		// 同一分派逻辑、同一白名单挑字段（绝不记原始错误文案与 params 敏感值）。
		s.recordAuditForNodeCommand(r, nodeID, &req, nil, err)
		writeJSON(w, http.StatusBadGateway, protocol.CommandResponse{OK: false, Error: err.Error()})
		return
	}
	if resp != nil && resp.OK && (req.Action == "ai_service_control" || req.Action == "ai_ollama_action") {
		go func(id string) {
			bgCtx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			s.aiMonitor.PollNode(bgCtx, id)
		}(nodeID)
	}
	if req.Action == "dmesg_logs" && resp != nil && resp.OK && resp.Data != nil {
		if rawBytes, mErr := json.Marshal(resp.Data); mErr == nil {
			var payload struct {
				Entries     []protocol.DmesgEntry `json:"entries"`
				Incremental bool                  `json:"incremental"`
			}
			if json.Unmarshal(rawBytes, &payload) == nil {
				if merged, storeErr := s.store.MergeNodeKernelLogs(nodeID, payload.Entries); storeErr == nil {
					respEntries := merged
					respIncremental := false
					if dmesgSinceIdx > 0 && dmesgSinceIdx <= len(merged) {
						respEntries = merged[dmesgSinceIdx:]
						respIncremental = true
					}
					resp.Output = fmt.Sprintf("已加载并保存 %d 条完整内核日志", len(merged))
					resp.Data = map[string]any{
						"entries":     respEntries,
						"total":       len(merged),
						"incremental": respIncremental,
					}
				}
			}
		}
	}
	// 写操作审计埋点（best-effort，绝不失败/阻塞业务响应）；net_firewall_status 只读不记。
	s.recordAuditForNodeCommand(r, nodeID, &req, resp, err)
	writeJSON(w, http.StatusOK, resp)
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

func (s *Server) handleProbeAppliance(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ViaNodeID string `json:"via_node_id"`
		TargetIP  string `json:"target_ip"`
		Protocol  string `json:"protocol"` // "redfish" or "snmp"
		Username  string `json:"username"`
		Password  string `json:"password"`
		Community string `json:"community"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "探测请求格式无效")
		return
	}
	targetIP := strings.TrimSpace(body.TargetIP)
	if targetIP == "" {
		writeJSONError(w, http.StatusBadRequest, "请提供目标 IP 地址")
		return
	}

	viaID := strings.TrimSpace(body.ViaNodeID)
	if viaID == "" {
		viaID = s.selectProxyForTarget(targetIP)
	}
	if viaID == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "当前没有在线节点可用于代理探测")
		return
	}

	username := strings.TrimSpace(body.Username)
	password := body.Password

	protocolName := "redfish"
	community := ""
	if strings.EqualFold(body.Protocol, "snmp") {
		protocolName = "snmp"
		community = body.Community
	}
	outcome := s.probeBMCTarget(r.Context(), viaID, targetIP, protocolName, username, password, community)

	// 单目标探测保持旧接口语义：无代理节点回 503（noProxy 标志），探测失败回 502，成功回 200，避免影响现有前端调用方。
	if !outcome.resp.OK {
		status := http.StatusBadGateway
		if outcome.noProxy {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, outcome.resp)
		return
	}
	writeJSON(w, http.StatusOK, outcome.resp)
}

// MaxBatchProbeIPs 限制单次批量 BMC 探测的 IP 数量上限，防止放大代理探测负载。
const MaxBatchProbeIPs = 64

// maxBatchProbeConcurrency 限制批量探测同时下发到 Agent 的并发指令数。
const maxBatchProbeConcurrency = 8

// handleBatchProbeBMC 接受 IP 列表并做有界并发 Redfish 探测，复用单目标探测的核心链路
// （凭据解析 resolveBMCCredentialLocked、selectProxyForTarget 选代理、ExecuteCommand 分发 probe_redfish、
// applianceCache 缓存更新与 saveBMCStateLocked 持久化）。
func (s *Server) handleBatchProbeBMC(w http.ResponseWriter, r *http.Request) {
	var req protocol.BmcBatchProbeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "批量探测请求格式无效")
		return
	}
	ips := make([]string, 0, len(req.IPs))
	seen := make(map[string]struct{}, len(req.IPs))
	for _, raw := range req.IPs {
		ip := strings.TrimSpace(raw)
		if ip == "" {
			continue
		}
		if _, dup := seen[ip]; dup {
			continue
		}
		seen[ip] = struct{}{}
		ips = append(ips, ip)
	}
	if len(ips) == 0 {
		writeJSONError(w, http.StatusBadRequest, "请至少提供一个目标 IP 地址")
		return
	}
	if len(ips) > MaxBatchProbeIPs {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("单次批量探测最多 %d 个 IP（当前 %d）", MaxBatchProbeIPs, len(ips)))
		return
	}

	results := make([]protocol.BmcBatchProbeItem, len(ips))
	sem := make(chan struct{}, maxBatchProbeConcurrency)
	var wg sync.WaitGroup
	for i, ip := range ips {
		wg.Add(1)
		go func(idx int, targetIP string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-r.Context().Done():
				results[idx] = protocol.BmcBatchProbeItem{IP: targetIP, Error: "请求已取消", ErrorKind: protocol.BmcErrorOther}
				return
			}
			start := time.Now()
			outcome := s.probeBMCTarget(r.Context(), "", targetIP, "redfish", "", "", "")
			item := protocol.BmcBatchProbeItem{
				IP:        targetIP,
				OK:        outcome.resp.OK,
				ElapsedMs: time.Since(start).Milliseconds(),
			}
			if !item.OK {
				item.Error = strings.TrimSpace(outcome.resp.Error)
				if item.Error == "" {
					item.Error = "probe failed without telemetry"
				}
				item.ErrorKind = ClassifyBMCProbeError(item.Error)
			}
			results[idx] = item
		}(i, ip)
	}
	wg.Wait()

	// 批量探测的内存态（LastError/LastProbedAt/applianceCache）已在各 goroutine 内按锁语义更新，
	// 这里统一落盘一次，避免最多 64 次重复写盘。saveBMCStateLocked 以原子 tmp+rename 写文件，
	// 与并发中的 probe_redfish 单目标落盘互不冲突。
	s.applianceMu.RLock()
	_ = s.saveBMCStateLocked()
	s.applianceMu.RUnlock()

	writeJSON(w, http.StatusOK, protocol.BmcBatchProbeResponse{Results: results})
}

// probeOutcome 携带探测结果与「无可用代理」标志，调用方据此区分 503（无代理）与 502（代理执行失败），
// 不再依赖错误消息文本匹配。
type probeOutcome struct {
	resp    *protocol.CommandResponse
	noProxy bool
}

// probeBMCTarget 复用单目标探测核心逻辑：选代理节点、解析缓存凭据、经 Agent 执行 probe_redfish，
// 并在 applianceMu 锁语义下更新缓存与持久化错误状态。viaID 为空时自动选择代理。
func (s *Server) probeBMCTarget(ctx context.Context, viaID, targetIP, protocolName, username, password, community string) probeOutcome {
	viaID = strings.TrimSpace(viaID)
	if viaID == "" {
		viaID = s.selectProxyForTarget(targetIP)
	}
	if viaID == "" {
		return probeOutcome{resp: &protocol.CommandResponse{OK: false, Error: "当前没有在线节点可用于代理探测"}, noProxy: true}
	}

	if !strings.EqualFold(protocolName, "snmp") {
		s.applianceMu.RLock()
		savedUser, savedPass, _ := s.resolveBMCCredentialLocked(targetIP)
		s.applianceMu.RUnlock()
		if username == "" && password == "" {
			username = savedUser
			password = savedPass
		} else if username != "" && password == "" && username == savedUser {
			password = savedPass
		}
	}

	action := "probe_redfish"
	params := map[string]any{
		"target_ip": targetIP,
		"username":  username,
		"password":  password,
	}
	if strings.EqualFold(protocolName, "snmp") {
		action = "probe_snmp"
		params = map[string]any{
			"target_ip": targetIP,
			"community": community,
		}
	}

	cmdCtx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	resp, err := s.executor.ExecuteCommand(cmdCtx, viaID, protocol.CommandRequest{
		Action: action,
		Params: params,
	})
	nowUnix := time.Now().Unix()
	if err != nil {
		s.applianceMu.Lock()
		s.bmcAuth.LastError[targetIP] = err.Error()
		s.bmcAuth.LastProbedAt[targetIP] = nowUnix
		_ = s.saveBMCStateLocked()
		s.applianceMu.Unlock()
		return probeOutcome{resp: &protocol.CommandResponse{OK: false, Error: err.Error()}}
	}

	s.applianceMu.Lock()
	s.bmcAuth.LastProbedAt[targetIP] = nowUnix
	if resp.OK && resp.Data != nil {
		s.bmcAuth.LastError[targetIP] = ""
		s.applianceCache[targetIP] = resp.Data
	} else {
		errMsg := strings.TrimSpace(resp.Error)
		if errMsg == "" {
			errMsg = "probe failed without telemetry"
		}
		s.bmcAuth.LastError[targetIP] = errMsg
	}
	_ = s.saveBMCStateLocked()
	s.applianceMu.Unlock()

	if resp.OK && resp.Data != nil {
		s.events.Publish("appliance_updated", viaID, map[string]any{
			"target_ip": targetIP,
			"data":      resp.Data,
		})
	}
	return probeOutcome{resp: resp}
}

// ClassifyBMCProbeError 将探测失败信息归一化为 timeout/auth/unreachable/tls/other 五类，便于前端按类提示与重试。
// 匹配顺序刻意安排：网络连接不可达（含 dial ...: i/o timeout）先归 unreachable，
// 其后才是通用 timeout/deadline；TLS 证书问题先于认证失败（避免证书报错被 401/403 语义吞掉）。
func ClassifyBMCProbeError(errMsg string) protocol.BmcErrorKind {
	lower := strings.ToLower(errMsg)
	switch {
	// 1. 网络连接不可达：优先于通用超时，确保 "dial tcp ...: i/o timeout"、connection refused、no route 等归 unreachable。
	case strings.Contains(lower, "i/o timeout") || strings.Contains(lower, "no route") || strings.Contains(lower, "unreachable") ||
		strings.Contains(lower, "connection refused") || strings.Contains(lower, "no such host"):
		return protocol.BmcErrorUnreachable
	// 2. TLS/证书问题：先于认证失败匹配。
	case strings.Contains(lower, "x509") || strings.Contains(lower, "tls") || strings.Contains(lower, "certificate"):
		return protocol.BmcErrorTLS
	// 3. 认证/授权失败。
	case strings.Contains(lower, "401") || strings.Contains(lower, "403") || strings.Contains(lower, "unauthorized") ||
		strings.Contains(lower, "forbidden") || strings.Contains(lower, "authentication"):
		return protocol.BmcErrorAuth
	// 4. 通用超时（此时已排除 dial 层 i/o timeout）。
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline") || strings.Contains(lower, "超时"):
		return protocol.BmcErrorTimeout
	default:
		return protocol.BmcErrorOther
	}
}

func (s *Server) selectProxyForTarget(targetIP string) string {
	nodes := s.store.ListNodes()
	liveOnline := make([]NodeRecord, 0, len(nodes))
	for _, n := range nodes {
		if n.Status == graph.StatusOnline && s.executor.HasSession(n.ID) {
			liveOnline = append(liveOnline, n)
		}
	}
	if len(liveOnline) == 0 {
		// Fall back to StatusOnline if Hub has no live sessions tracked (e.g. unit tests with mocked Hub).
		for _, n := range nodes {
			if n.Status == graph.StatusOnline {
				liveOnline = append(liveOnline, n)
			}
		}
	}
	if len(liveOnline) == 0 {
		return ""
	}
	sort.Slice(liveOnline, func(i, j int) bool { return liveOnline[i].ID < liveOnline[j].ID })

	// 1. Prefer an active node that observed targetIP in its ARP table.
	for _, n := range liveOnline {
		if rep, ok := s.store.GetTopologyReport(n.ID); ok {
			for _, subNode := range rep.Graph.Nodes {
				if subNode.ID != n.ID || subNode.Metadata == nil {
					continue
				}
				if rawARPs, ok := subNode.Metadata["arp_neighbors"].([]any); ok {
					for _, item := range rawARPs {
						if m, ok := item.(map[string]any); ok && fmt.Sprint(m["ip"]) == targetIP {
							return n.ID
						}
					}
				}
			}
		}
	}

	// 2. Next, prefer an active node on a matching CIDR subnet (longest prefix first).
	if targetAddr, err := netip.ParseAddr(strings.TrimSpace(targetIP)); err == nil {
		bestID := ""
		bestBits := -1
		for _, n := range liveOnline {
			for _, pfx := range parseHostCIDRs(n.Host) {
				if pfx.Contains(targetAddr) && pfx.Bits() > bestBits {
					bestBits = pfx.Bits()
					bestID = n.ID
				}
			}
		}
		if bestID != "" {
			return bestID
		}
	}

	// 3. Deterministic fallback to first active node.
	return liveOnline[0].ID
}

// BmcDeviceRecord combines auto-discovered BMC ARP/port metadata with cached Redfish telemetry, credential status, and owning host mapping.
type BmcDeviceRecord struct {
	IP              string         `json:"ip"`
	MAC             string         `json:"mac,omitempty"`
	Vendor          string         `json:"vendor,omitempty"`
	ManagedNodeID   string         `json:"managed_node_id,omitempty"`
	ManagedHostname string         `json:"managed_hostname,omitempty"`
	ManagedHostIP   string         `json:"managed_host_ip,omitempty"`
	OpenPorts       []any          `json:"open_ports,omitempty"`
	SeenBy          []string       `json:"seen_by,omitempty"`
	Redfish         map[string]any `json:"redfish,omitempty"`
	AuthSource      string         `json:"auth_source"`
	AuthUsername    string         `json:"auth_username,omitempty"`
	HasPassword     bool           `json:"has_password"`
	LastError       string         `json:"last_error,omitempty"`
	LastProbedAt    int64          `json:"last_probed_at,omitempty"`
}

func (s *Server) bmcStatePath() string {
	if strings.TrimSpace(s.cfg.DataDir) == "" {
		return ""
	}
	return filepath.Join(s.cfg.DataDir, "bmc_credentials.json")
}

func (s *Server) loadBMCState() {
	p := s.bmcStatePath()
	if p == "" {
		return
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var loaded bmcPersistedState
	if err := json.Unmarshal(raw, &loaded); err != nil {
		s.logger.Printf("warning: failed to parse %s: %v", p, err)
		return
	}
	s.applianceMu.Lock()
	defer s.applianceMu.Unlock()
	if loaded.PerHostAuth == nil {
		loaded.PerHostAuth = make(map[string]BmcCredential)
	}
	if loaded.LastError == nil {
		loaded.LastError = make(map[string]string)
	}
	if loaded.LastProbedAt == nil {
		loaded.LastProbedAt = make(map[string]int64)
	}
	s.bmcAuth = loaded
}

func (s *Server) saveBMCStateLocked() error {
	p := s.bmcStatePath()
	if p == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0750); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s.bmcAuth, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// ApplianceCacheSnapshot 返回 applianceCache 的只读快照副本，供测试与只读消费方使用。
func (s *Server) ApplianceCacheSnapshot(ip string) map[string]any {
	s.applianceMu.RLock()
	defer s.applianceMu.RUnlock()
	cached, ok := s.applianceCache[ip]
	if !ok {
		return nil
	}
	cp := make(map[string]any, len(cached))
	for k, v := range cached {
		cp[k] = v
	}
	return cp
}

func (s *Server) resolveBMCCredentialLocked(ip string) (username, password, source string) {
	if c, ok := s.bmcAuth.PerHostAuth[ip]; ok && strings.TrimSpace(c.Username) != "" {
		return strings.TrimSpace(c.Username), c.Password, "custom"
	}
	if strings.TrimSpace(s.bmcAuth.DefaultAuth.Username) != "" {
		return strings.TrimSpace(s.bmcAuth.DefaultAuth.Username), s.bmcAuth.DefaultAuth.Password, "default"
	}
	return "", "", "none"
}

func (s *Server) handleUpdateBMCCredentials(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scope    string `json:"scope"`
		TargetIP string `json:"target_ip"`
		Username string `json:"username"`
		Password string `json:"password"`
		Clear    bool   `json:"clear"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "凭证请求格式无效")
		return
	}
	scope := strings.TrimSpace(strings.ToLower(body.Scope))
	if scope == "" {
		scope = "default"
	}
	if scope != "default" && scope != "host" {
		writeJSONError(w, http.StatusBadRequest, "作用域必须为 default 或 host")
		return
	}
	targetIP := strings.TrimSpace(body.TargetIP)
	if scope == "host" && targetIP == "" {
		writeJSONError(w, http.StatusBadRequest, "独立凭证必须指定目标 IP 地址")
		return
	}

	s.applianceMu.Lock()
	defer s.applianceMu.Unlock()

	if body.Clear {
		if scope == "default" {
			s.bmcAuth.DefaultAuth = BmcCredential{}
		} else {
			delete(s.bmcAuth.PerHostAuth, targetIP)
		}
	} else {
		username := strings.TrimSpace(body.Username)
		if username == "" {
			writeJSONError(w, http.StatusBadRequest, "请输入用户名")
			return
		}
		password := body.Password
		if password == "" {
			if scope == "default" {
				password = s.bmcAuth.DefaultAuth.Password
			} else if existing, ok := s.bmcAuth.PerHostAuth[targetIP]; ok {
				password = existing.Password
			}
		}
		if password == "" {
			writeJSONError(w, http.StatusBadRequest, "请输入密码")
			return
		}
		cred := BmcCredential{Username: username, Password: password}
		if scope == "default" {
			s.bmcAuth.DefaultAuth = cred
		} else {
			s.bmcAuth.PerHostAuth[targetIP] = cred
		}
	}

	if err := s.saveBMCStateLocked(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("保存凭证失败: %v", err))
		return
	}

	// 审计埋点（bmc_power 分类）：红线——绝不记录明文密码，仅记录是否携带/清除密码。
	auditTarget := targetIP
	if scope == "default" {
		auditTarget = "default"
	}
	clearFlag := "false"
	if body.Clear {
		clearFlag = "true"
	}
	hasPassword := "false"
	if !body.Clear && body.Password != "" {
		hasPassword = "true"
	}
	s.auditRecord(r, AuditCategoryBMCPower, "bmc_credentials_update", "", auditTarget,
		AuditStatusSuccess, fmt.Sprintf("更新 BMC 凭证（scope=%s）", scope),
		map[string]string{
			"scope":        scope,
			"target_ip":    auditTarget,
			"username":     strings.TrimSpace(body.Username),
			"has_password": hasPassword,
			"clear":        clearFlag,
		})

	resp := map[string]any{
		"ok": true,
		"default_auth": map[string]any{
			"configured":   strings.TrimSpace(s.bmcAuth.DefaultAuth.Username) != "" && s.bmcAuth.DefaultAuth.Password != "",
			"username":     strings.TrimSpace(s.bmcAuth.DefaultAuth.Username),
			"has_password": s.bmcAuth.DefaultAuth.Password != "",
		},
	}
	if scope == "host" {
		u, p, src := s.resolveBMCCredentialLocked(targetIP)
		resp["target_ip"] = targetIP
		resp["auth_source"] = src
		resp["auth_username"] = u
		resp["has_password"] = p != ""
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleListBMCs(w http.ResponseWriter, r *http.Request) {
	byIP := make(map[string]*BmcDeviceRecord)
	seenMap := make(map[string]map[string]struct{})

	for _, n := range s.store.ListNodes() {
		rep, ok := s.store.GetTopologyReport(n.ID)
		if !ok {
			continue
		}
		for _, subNode := range rep.Graph.Nodes {
			if subNode.ID != n.ID || subNode.Metadata == nil {
				continue
			}
			rawARPs, ok := subNode.Metadata["arp_neighbors"].([]any)
			if !ok {
				continue
			}
			for _, item := range rawARPs {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				role, _ := m["role"].(string)
				if role != "BMC" {
					continue
				}
				ip := fmt.Sprint(m["ip"])
				if ip == "" {
					continue
				}
				rec, exists := byIP[ip]
				if !exists {
					mac := fmt.Sprint(m["mac"])
					vendor, _ := m["vendor"].(string)
					ports, _ := m["open_ports"].([]any)
					rec = &BmcDeviceRecord{
						IP:        ip,
						MAC:       mac,
						Vendor:    vendor,
						OpenPorts: ports,
					}
					byIP[ip] = rec
					seenMap[ip] = make(map[string]struct{})
				}
				seenMap[ip][n.Host.Hostname] = struct{}{}
			}
		}
	}

	// Bind each host's locally-discovered IPMI BMC IP/MAC directly to its owning managed node.
	for _, n := range s.store.ListNodes() {
		bmcIP := strings.TrimSpace(n.Host.BMC.IP)
		bmcMAC := strings.ToLower(strings.TrimSpace(n.Host.BMC.MAC))
		if bmcIP == "" && bmcMAC == "" {
			continue
		}
		var targetRec *BmcDeviceRecord
		if bmcIP != "" {
			targetRec = byIP[bmcIP]
		}
		if targetRec == nil && bmcMAC != "" {
			for _, candidate := range byIP {
				if strings.EqualFold(candidate.MAC, bmcMAC) {
					targetRec = candidate
					break
				}
			}
		}
		if targetRec == nil && bmcIP != "" {
			targetRec = &BmcDeviceRecord{
				IP:     bmcIP,
				MAC:    bmcMAC,
				Vendor: strings.TrimSpace(n.Host.DMI.SysVendor),
			}
			byIP[bmcIP] = targetRec
			seenMap[bmcIP] = make(map[string]struct{})
		}
		if targetRec != nil {
			if targetRec.MAC == "" && bmcMAC != "" {
				targetRec.MAC = bmcMAC
			}
			targetRec.ManagedNodeID = n.ID
			targetRec.ManagedHostname = n.Host.Hostname
			if len(n.Host.PrimaryIPs) > 0 {
				targetRec.ManagedHostIP = n.Host.PrimaryIPs[0]
			}
		}
	}

	// Merge cached Redfish results (including any manually probed BMC IPs not in ARP)
	s.applianceMu.RLock()
	for ip, cached := range s.applianceCache {
		rf, hasRF := cached["redfish"].(map[string]any)
		if !hasRF {
			// Also handle typed *topology.RedfishTelemetry marshaled via JSON or direct map
			if _, ok := cached["redfish"]; !ok {
				continue
			}
		}
		rec, exists := byIP[ip]
		if !exists {
			rec = &BmcDeviceRecord{IP: ip, Vendor: "Manual Redfish"}
			byIP[ip] = rec
			seenMap[ip] = make(map[string]struct{})
		}
		if hasRF {
			rec.Redfish = rf
		} else {
			// Marshal/unmarshal generic struct from cached["redfish"] so JSON shape is uniform
			if b, err := json.Marshal(cached["redfish"]); err == nil {
				var m map[string]any
				if json.Unmarshal(b, &m) == nil {
					rec.Redfish = m
				}
			}
		}
	}
	for ip, rec := range byIP {
		u, p, src := s.resolveBMCCredentialLocked(ip)
		rec.AuthSource = src
		rec.AuthUsername = u
		rec.HasPassword = p != ""
		rec.LastError = s.bmcAuth.LastError[ip]
		rec.LastProbedAt = s.bmcAuth.LastProbedAt[ip]
	}
	defaultAuthUser := strings.TrimSpace(s.bmcAuth.DefaultAuth.Username)
	defaultAuthPass := s.bmcAuth.DefaultAuth.Password != ""
	s.applianceMu.RUnlock()

	list := make([]BmcDeviceRecord, 0, len(byIP))
	for ip, rec := range byIP {
		for host := range seenMap[ip] {
			rec.SeenBy = append(rec.SeenBy, host)
		}
		sort.Strings(rec.SeenBy)
		list = append(list, *rec)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].IP < list[j].IP
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"bmcs": list,
		"default_auth": map[string]any{
			"configured":   defaultAuthUser != "" && defaultAuthPass,
			"username":     defaultAuthUser,
			"has_password": defaultAuthPass,
		},
	})
}

func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reusable   bool `json:"reusable"`
		TTLSeconds int  `json:"ttl_seconds"`
	}
	if r.ContentLength > 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "请求体格式无效")
			return
		}
	}
	var ttl time.Duration
	if body.TTLSeconds > 0 {
		ttl = time.Duration(body.TTLSeconds) * time.Second
	}
	tok, err := s.store.CreateToken(body.Reusable, ttl)
	if err != nil {
		// 审计：生成失败也记一条（不含任何口令信息）。
		s.auditRecord(r, AuditCategoryTokens, "token_create", "", "", AuditStatusFailed,
			"生成注册口令失败", map[string]string{"error_kind": "create_failed"})
		writeJSONError(w, http.StatusInternalServerError, "生成注册口令失败")
		return
	}
	// 审计埋点（tokens 分类）：红线——绝不记录 token 明文；记生效 TTL 秒数
	// （ttl<=0 为永不过期，记 -1 与生效语义一致，而非请求原值 0）。
	effectiveTTL := -1
	if ttl > 0 {
		effectiveTTL = int(ttl.Seconds())
	}
	s.auditRecord(r, AuditCategoryTokens, "token_create", "", "", AuditStatusSuccess,
		"创建注册口令", map[string]string{
			"reusable":    strconv.FormatBool(body.Reusable),
			"ttl_seconds": strconv.Itoa(effectiveTTL),
		})
	writeJSON(w, http.StatusCreated, map[string]any{
		"token":    tok,
		"reusable": body.Reusable,
	})
}

func (s *Server) resolveAgentBinaryPath(fileName string, fallbackNames ...string) string {
	var dirs []string
	if strings.TrimSpace(s.cfg.AgentBinDir) != "" {
		dirs = append(dirs, strings.TrimSpace(s.cfg.AgentBinDir))
	}
	if strings.TrimSpace(s.cfg.DataDir) != "" {
		dirs = append(dirs, filepath.Join(strings.TrimSpace(s.cfg.DataDir), "agents"))
	}
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(exe))
	}
	dirs = append(dirs, "/var/lib/backplane/master/agents", "/usr/local/share/backplane/agents")

	seen := make(map[string]struct{}, len(dirs))
	for _, dir := range dirs {
		cleanDir := filepath.Clean(dir)
		if _, dup := seen[cleanDir]; dup {
			continue
		}
		seen[cleanDir] = struct{}{}
		for _, cand := range append([]string{fileName}, fallbackNames...) {
			p := filepath.Join(cleanDir, cand)
			if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
				return p
			}
		}
	}
	return ""
}

// parseAgentDownloadFilename 解析受托管的 Agent 二进制文件名。
// 支持 bp-agent-{linux,darwin,windows}-{amd64,arm64}[.exe][.sha256] 组合；
// 同时兼容旧命名 bp-agent-linux-{amd64,arm64}（等价于 linux 平台且无 .exe 后缀）。
func ParseAgentDownloadFilename(filename string) (osName, arch string, wantSHA bool, ok bool) {
	if strings.HasSuffix(filename, ".sha256") {
		wantSHA = true
		filename = strings.TrimSuffix(filename, ".sha256")
	}
	exe := false
	if strings.HasSuffix(filename, ".exe") {
		exe = true
		filename = strings.TrimSuffix(filename, ".exe")
	}

	const prefix = "bp-agent-"
	if !strings.HasPrefix(filename, prefix) {
		return "", "", false, false
	}
	rest := strings.TrimPrefix(filename, prefix)

	// 旧名兼容：bp-agent-linux-{amd64,arm64} 等价 linux 平台；旧 Linux 名不允许携带 .exe（Windows 目标必须走 bp-agent-windows-* 命名）。
	const legacyPrefix = "linux-"
	if strings.HasPrefix(rest, legacyPrefix) {
		switch arch := strings.TrimPrefix(rest, legacyPrefix); arch {
		case "amd64", "arm64":
			if exe {
				return "", "", false, false
			}
			return "linux", arch, wantSHA, true
		default:
			return "", "", false, false
		}
	}

	parts := strings.SplitN(rest, "-", 2)
	if len(parts) != 2 {
		return "", "", false, false
	}
	osName, arch = parts[0], parts[1]
	switch osName {
	case "linux", "darwin", "windows":
	default:
		return "", "", false, false
	}
	switch arch {
	case "amd64", "arm64":
	default:
		return "", "", false, false
	}
	if exe && osName != "windows" {
		return "", "", false, false
	}
	return osName, arch, wantSHA, true
}

// agentBinaryCandidates 返回某平台/架构二进制的磁盘候选文件名：
// 首选新命名（如 bp-agent-darwin-arm64）；仅 linux 平台回退旧命名 bp-agent-linux-* 保证升级兼容，
// darwin/windows 严禁回退到 linux 旧名（跨平台二进制不可互用）。
func AgentBinaryCandidates(osName, arch string) []string {
	prefix := "bp-agent-"
	suffix := ""
	if osName == "windows" {
		suffix = ".exe"
	}
	primary := prefix + osName + "-" + arch + suffix
	if osName == "linux" {
		return []string{primary, "bp-agent-linux-" + arch}
	}
	return []string{primary}
}

func (s *Server) handleDownloadAgentBinary(w http.ResponseWriter, r *http.Request) {
	filename := r.PathValue("filename")
	osName, arch, wantSHA, ok := ParseAgentDownloadFilename(filename)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "不支持的 Agent 二进制文件名")
		return
	}
	candidates := AgentBinaryCandidates(osName, arch)
	binPath := s.resolveAgentBinaryPath(candidates[0], candidates[1:]...)
	if binPath == "" {
		hintDir := "/var/lib/backplane/master/agents"
		if strings.TrimSpace(s.cfg.AgentBinDir) != "" {
			hintDir = s.cfg.AgentBinDir
		} else if strings.TrimSpace(s.cfg.DataDir) != "" {
			hintDir = filepath.Join(s.cfg.DataDir, "agents")
		}
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("Master 尚未托管 bp-agent-%s-%s（请将对应架构二进制放置到 %s）", osName, arch, hintDir))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if wantSHA {
		f, err := os.Open(binPath)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "读取 Agent 二进制校验失败")
			return
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "计算 Agent SHA-256 失败")
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(h.Sum(nil)), candidates[0])
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", candidates[0]))
	http.ServeFile(w, r, binPath)
}

func inferRequestOrigin(r *http.Request) string {
	host := strings.TrimSpace(r.Host)
	if host == "" {
		return ""
	}
	for _, c := range host {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == ':' || c == '-' || c == '[' || c == ']') {
			return ""
		}
	}
	scheme := "http"
	if proto := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))); proto == "https" || proto == "http" {
		scheme = proto
	} else if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + host
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (s *Server) handleInstallAgentScript(w http.ResponseWriter, r *http.Request) {
	defaultMaster := inferRequestOrigin(r)
	script := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail

MASTER_URL=%s
TOKEN=""
STATE_DIR="/var/lib/backplane/agent"
BIN_PATH="/usr/local/bin/bp-agent"
SERVICE_NAME="bp-agent.service"

while [ $# -gt 0 ]; do
  case "$1" in
    --master|-master)
      MASTER_URL="${2:-}"; shift 2 ;;
    --master=*)
      MASTER_URL="${1#*=}"; shift ;;
    --token|-token)
      TOKEN="${2:-}"; shift 2 ;;
    --token=*)
      TOKEN="${1#*=}"; shift ;;
    --state-dir|-state-dir)
      STATE_DIR="${2:-}"; shift 2 ;;
    --state-dir=*)
      STATE_DIR="${1#*=}"; shift ;;
    -h|--help)
      echo "用法: install-agent.sh --master <URL> --token <ENROLL_TOKEN> [--state-dir /var/lib/backplane/agent]"
      exit 0 ;;
    *)
      echo "未知参数: $1" >&2
      exit 1 ;;
  esac
done

if [ "$(id -u)" -ne 0 ]; then
  echo "[bp-agent] 错误: 请使用 root 或 sudo 运行安装脚本" >&2
  exit 1
fi

MASTER_URL="${MASTER_URL%%/}"
if [ -z "$MASTER_URL" ]; then
  echo "[bp-agent] 错误: 请通过 --master 指定 Master 地址" >&2
  exit 1
fi
if [ -z "$TOKEN" ]; then
  echo "[bp-agent] 错误: 请通过 --token 指定注册口令" >&2
  exit 1
fi

UNAME_S="$(uname -s)"
UNAME_M="$(uname -m)"
case "$UNAME_M" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *)
    echo "[bp-agent] 错误: 暂不支持的 CPU 架构: $UNAME_M (仅支持 amd64/arm64)" >&2
    exit 1 ;;
esac
case "$UNAME_S" in
  Linux)  OS="linux" ;;
  Darwin) OS="darwin" ;;
  *)
    echo "[bp-agent] 错误: 暂不支持的操作系统: $UNAME_S (仅支持 Linux/macOS)" >&2
    exit 1 ;;
esac

fetch_file() {
  local url="$1" dest="$2"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$url" -o "$dest"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO "$dest" "$url"
  else
    echo "[bp-agent] 错误: 系统中既无 curl 也无 wget，无法下载二进制" >&2
    exit 1
  fi
}

BIN_URL="${MASTER_URL}/downloads/bp-agent-${OS}-${ARCH}"
SHA_URL="${BIN_URL}.sha256"

TMP_BIN="$(mktemp /usr/local/bin/.bp-agent.tmp.XXXXXX)"
TMP_SHA="$(mktemp /tmp/.bp-agent-sha.XXXXXX)"
cleanup() {
  rm -f "$TMP_BIN" "$TMP_SHA"
}
trap cleanup EXIT

echo "[bp-agent] 正在从 ${BIN_URL} 下载 (${ARCH})..."
fetch_file "$BIN_URL" "$TMP_BIN"

if command -v sha256sum >/dev/null 2>&1 || command -v shasum >/dev/null 2>&1; then
  if fetch_file "$SHA_URL" "$TMP_SHA" 2>/dev/null; then
    EXPECTED="$(awk 'NR==1 {print $1}' "$TMP_SHA")"
    # GNU coreutils 用 sha256sum；macOS 用 shasum -a 256
    if command -v sha256sum >/dev/null 2>&1; then
      ACTUAL="$(sha256sum "$TMP_BIN" | awk '{print $1}')"
    else
      ACTUAL="$(shasum -a 256 "$TMP_BIN" | awk '{print $1}')"
    fi
    if [ -n "$EXPECTED" ] && [ "$EXPECTED" != "$ACTUAL" ]; then
      echo "[bp-agent] 错误: SHA-256 校验失败 (期望 $EXPECTED, 实际 $ACTUAL)" >&2
      exit 1
    fi
    echo "[bp-agent] SHA-256 校验通过: ${ACTUAL:0:16}"
  fi
fi

chmod 0755 "$TMP_BIN"
mv -f "$TMP_BIN" "$BIN_PATH"
if command -v restorecon >/dev/null 2>&1; then
  restorecon "$BIN_PATH" >/dev/null 2>&1 || true
fi

mkdir -p "$STATE_DIR"

if [ "$OS" = "darwin" ]; then
  # ---- macOS：注册 launchd 系统级 LaunchDaemon（开机自启 + 崩溃自拉起） ----
  PLIST_LABEL="cn.itouc.backplane.bp-agent"
  PLIST_PATH="/Library/LaunchDaemons/${PLIST_LABEL}.plist"
  log_path="/var/log/bp-agent.log"
  xml_escape() { sed 's/&/\&amp;/g; s/</\&lt;/g; s/>/\&gt;/g'; }
  plist_master="$(printf %%s "$MASTER_URL" | xml_escape)"
  plist_token="$(printf %%s "$TOKEN" | xml_escape)"
  plist_state="$(printf %%s "$STATE_DIR" | xml_escape)"
  mkdir -p /Library/LaunchDaemons
  cat > "$PLIST_PATH" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>${PLIST_LABEL}</string>
  <key>ProgramArguments</key>
  <array>
    <string>${BIN_PATH}</string>
    <string>-master</string>
    <string>${plist_master}</string>
    <string>-token</string>
    <string>${plist_token}</string>
    <string>-state-dir</string>
    <string>${plist_state}</string>
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>${log_path}</string>
  <key>StandardErrorPath</key>
  <string>${log_path}</string>
</dict>
</plist>
EOF
  chmod 0644 "$PLIST_PATH"
  touch "$log_path" 2>/dev/null || true
  # 清理旧实例（首次安装无旧实例时 launchctl bootout 会报错，忽略即可）
  launchctl bootout system/"${PLIST_LABEL}" >/dev/null 2>&1 || true
  if launchctl bootstrap system "$PLIST_PATH" 2>/dev/null; then
    launchctl kickstart -k "system/${PLIST_LABEL}" >/dev/null 2>&1 || true
  else
    # 旧版 macOS 回退：launchctl load -w
    launchctl load -w "$PLIST_PATH"
  fi
  sleep 1
  if launchctl list | grep -q "${PLIST_LABEL}"; then
    echo "[bp-agent] 安装并启动成功 (launchd ${PLIST_LABEL} 已注册，日志 ${log_path})"
  else
    echo "[bp-agent] 警告: launchd 未加载 ${PLIST_LABEL}，请执行 log show --predicate 'process == \"bp-agent\"' --last 5m 排查" >&2
    exit 1
  fi
elif command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  cat > "/etc/systemd/system/${SERVICE_NAME}" <<EOF
[Unit]
Description=Backplane Node Probe Agent
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=${BIN_PATH} -master ${MASTER_URL} -token ${TOKEN} -state-dir ${STATE_DIR}
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
EOF
  chmod 0644 "/etc/systemd/system/${SERVICE_NAME}"
  systemctl daemon-reload
  systemctl enable --now "${SERVICE_NAME}"
  systemctl restart "${SERVICE_NAME}"
  sleep 1
  if systemctl is-active --quiet "${SERVICE_NAME}"; then
    echo "[bp-agent] 安装并启动成功 (${SERVICE_NAME} active)"
  else
    echo "[bp-agent] 警告: ${SERVICE_NAME} 未处于 active，请执行 journalctl -u ${SERVICE_NAME} -n 30 排查" >&2
    exit 1
  fi
elif command -v rc-service >/dev/null 2>&1; then
  # ---- Linux 无 systemd：OpenRC（rc-service / /etc/init.d） ----
  cat > /etc/init.d/bp-agent <<EOF
#!/sbin/openrc-run
# Backplane Node Probe Agent (OpenRC)
name="bp-agent"
description="Backplane Node Probe Agent"
command="${BIN_PATH}"
command_args="-master ${MASTER_URL} -token ${TOKEN} -state-dir ${STATE_DIR}"
command_background=true
pidfile="/run/bp-agent.pid"
supervisor="supervise-daemon"
respawn_delay=3
EOF
  chmod 0755 /etc/init.d/bp-agent
  rc-update add bp-agent default
  rc-service bp-agent start
  sleep 1
  if [ "$(rc-service bp-agent status 2>/dev/null || true)" = "running" ]; then
    echo "[bp-agent] 安装并启动成功 (OpenRC bp-agent running)"
  else
    echo "[bp-agent] 警告: OpenRC bp-agent 未处于 running，请执行 rc-service bp-agent status 排查" >&2
    exit 1
  fi
else
  # ---- Linux 无 systemd/OpenRC：SysVinit 通用封装 + 手动前台运行提示 ----
  cat > /etc/init.d/bp-agent <<EOF
#!/bin/sh
# chkconfig: 2345 90 10
# description: Backplane Node Probe Agent
BIN=${BIN_PATH}
ARGS="-master ${MASTER_URL} -token ${TOKEN} -state-dir ${STATE_DIR}"
PIDFILE=/var/run/bp-agent.pid
case "\$1" in
  start)
    echo "Starting bp-agent..."
    nohup "\$BIN" \$ARGS >>/var/log/bp-agent.log 2>&1 &
    echo \$! > "\$PIDFILE"
    ;;
  stop)
    if [ -f "\$PIDFILE" ]; then
      kill "\$(cat \"\$PIDFILE\")" 2>/dev/null || true
      rm -f "\$PIDFILE"
    fi
    ;;
  status)
    if [ -f "\$PIDFILE" ] && kill -0 "\$(cat \"\$PIDFILE\")" 2>/dev/null; then
      echo "bp-agent running (pid \$(cat \"\$PIDFILE\")"
    else
      echo "bp-agent stopped"
      exit 3
    fi
    ;;
  *)
    echo "用法: \$0 {start|stop|status}" >&2
    exit 1 ;;
esac
exit 0
EOF
  chmod 0755 /etc/init.d/bp-agent
  if command -v service >/dev/null 2>&1 && [ -d /etc/init.d ]; then
    service bp-agent start || true
  fi
  echo "[bp-agent] 二进制已安装至 ${BIN_PATH}，当前环境未运行 systemd/OpenRC；已提供 SysVinit 脚本 /etc/init.d/bp-agent"
  echo "  前台调试运行: ${BIN_PATH} -master '${MASTER_URL}' -token '${TOKEN}' -state-dir '${STATE_DIR}'"
fi
`, shellSingleQuote(defaultMaster))

	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(script))
}

// handleInstallAgentPS1 返回 Windows PowerShell 一键安装脚本（GET /install-agent.ps1）。
// 脚本负责：管理员权限检查 → 按 PROCESSOR_ARCHITECTURE 识别 AMD64/ARM64 →
// 下载 bp-agent-windows-{arch}.exe 与 .sha256 并 Get-FileHash SHA-256 校验 →
// bp-agent.exe -install-service 注册 SCM 服务并 Start-Service。
// Master 注入点统一经 PowerShell 单引号字面量转义（内部单引号双写）且参数按数组展开，防止命令注入。
func (s *Server) handleInstallAgentPS1(w http.ResponseWriter, r *http.Request) {
	defaultMaster := inferRequestOrigin(r)
	script := fmt.Sprintf(`# Backplane bp-agent Windows 一键安装脚本（需以管理员身份运行 PowerShell）
[CmdletBinding()]
param(
  [string]$Master = %s,
  [string]$Token = "",
  [string]$StateDir = "C:\ProgramData\Backplane\agent"
)

$ErrorActionPreference = "Stop"

# ---- 管理员权限检查 ----
$identity = [Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()
if (-not $identity.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
  Write-Error "[bp-agent] 需要管理员权限：请以管理员身份运行 PowerShell 后重试"
  exit 1
}

if ([string]::IsNullOrWhiteSpace($Master)) {
  Write-Error "[bp-agent] 请通过 -Master 指定 Master 地址"
  exit 1
}
if ([string]::IsNullOrWhiteSpace($Token)) {
  Write-Error "[bp-agent] 请通过 -Token 指定注册口令"
  exit 1
}

# ---- 平台架构识别（amd64/arm64 之外一律拒绝） ----
switch ($env:PROCESSOR_ARCHITECTURE) {
  "AMD64" { $arch = "amd64" }
  "ARM64" { $arch = "arm64" }
  default {
    Write-Error "[bp-agent] 暂不支持的 CPU 架构: $($env:PROCESSOR_ARCHITECTURE) (仅支持 AMD64/ARM64)"
    exit 1
  }
}

$Master = $Master.TrimEnd("/")
$binName = "bp-agent-windows-$arch.exe"
$binUrl = "$Master/downloads/$binName"
$shaUrl = "$Master/downloads/$binName.sha256"
$installDir = Join-Path $env:ProgramFiles "Backplane"
$binPath = Join-Path $installDir "bp-agent.exe"
$tmpSha = Join-Path $env:TEMP "$binName.sha256"

New-Item -ItemType Directory -Path $installDir -Force | Out-Null
New-Item -ItemType Directory -Path $StateDir -Force | Out-Null

# ---- 若已有旧服务正在运行，先停止并卸载以释放 bp-agent.exe 文件锁 ----
$existingSvc = Get-Service -Name bp-agent -ErrorAction SilentlyContinue
if ($existingSvc) {
  if ($existingSvc.Status -ne "Stopped") {
    Write-Host "[bp-agent] 正在停止已有服务以更新可执行文件..."
    Stop-Service -Name bp-agent -Force -ErrorAction SilentlyContinue
  }
  if (Test-Path $binPath) {
    & $binPath -uninstall-service 2>$null | Out-Null
  } else {
    & sc.exe delete bp-agent 2>$null | Out-Null
  }
}
$lingeringProcs = Get-Process -Name bp-agent -ErrorAction SilentlyContinue
if ($lingeringProcs) {
  Write-Host "[bp-agent] 等待旧进程退出以释放文件锁..."
  $lingeringProcs | Stop-Process -Force -ErrorAction SilentlyContinue
  Start-Sleep -Seconds 2
}

# ---- 下载二进制与 SHA-256 校验文件 ----
try {
  Write-Host "[bp-agent] 正在从 $binUrl 下载 ($arch)..."
  [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
  Invoke-WebRequest -Uri $binUrl -OutFile $binPath -UseBasicParsing
  Invoke-WebRequest -Uri $shaUrl -OutFile $tmpSha -UseBasicParsing
} catch {
  Write-Error "[bp-agent] 下载失败: $_"
  exit 1
}

# ---- Get-FileHash SHA-256 校验 ----
$shaLine = (Get-Content $tmpSha -TotalCount 1) -split '\s+' | Where-Object { $_ }
if (-not $shaLine -or $shaLine.Count -lt 1) {
  Write-Error "[bp-agent] 无法解析 SHA-256 校验文件"
  exit 1
}
$expected = $shaLine[0].ToLower()
$actual = (Get-FileHash -Path $binPath -Algorithm SHA256).Hash.ToLower()
if ($expected -ne $actual) {
  Write-Error "[bp-agent] SHA-256 校验失败 (期望 $expected, 实际 $actual)"
  Remove-Item -Force $binPath -ErrorAction SilentlyContinue
  exit 1
}
Write-Host "[bp-agent] SHA-256 校验通过: $($actual.Substring(0, 16))..."
Remove-Item -Force $tmpSha -ErrorAction SilentlyContinue

# ---- 注册并启动 Windows 服务 ----
$svc = Get-Service -Name bp-agent -ErrorAction SilentlyContinue
if ($svc) {
  & $binPath -uninstall-service | Out-Null
}
& $binPath -install-service -master $Master -token $Token -state-dir $StateDir
if ($LASTEXITCODE -ne 0) {
  Write-Error "[bp-agent] 服务安装失败 (exit $LASTEXITCODE)"
  exit 1
}
Start-Service -Name bp-agent
Write-Host "[bp-agent] 安装完成：服务 bp-agent 已安装并启动（数据目录 $StateDir）"
`, psSingleQuote(defaultMaster))

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("\xef\xbb\xbf" + script))
}

// psSingleQuote 将字符串包装为 PowerShell 单引号字面量：内部单引号按 PowerShell 规则
// 双写（单引号 → 两个单引号）转义，保证拼入命令的参数不可能逃逸出字面量（防注入）。
func psSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
