package master

import (
	"context"
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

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
	AlertSMTP         AlertSMTPConfig
	ConsoleAuth       *ConsoleAuth
	MetricsToken      string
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
	// bmcVerifier 负责 BMC 电源操作的 operation tracking 与新鲜电源状态验证循环。
	bmcVerifier *bmcVerificationManager
	// bmcLoadFailed 为 true 表示 bmc_credentials.json 曾读取/解析失败（文件不存在除外），
	// 此时所有 saveBMCStateLocked 一律失败，直到管理员显式保存凭据成功后清除。
	bmcLoadFailed bool
	// wsTargets 持久化各节点 Web 服务目标配置（含只写凭据，凭据永不回显）。
	wsTargets *webservicesTargetStore
	// webOverview 全集群 Web 服务总览的聚合状态（短 TTL 缓存 + 单飞）。
	// 正常路径由 NewServer 初始化；webOverview() 对 nil 做兜底，
	// 保证零值构造 *Server 的单测也能工作（状态内聚于 Server 实例）。
	webOverview *webOverviewState
	// 告警/审计子系统指针统一用 atomic.Pointer 承载（P1-04/R5-C）：初始化时 Store，
	// Close 在 alertCloseMu 内 Load+Swap(nil)（发布屏障），全部读点（requireAlertStore /
	// readAuditStore / 级联清理 / applySettingsToRuntime 等）经 Load 读——指针读写
	// 全程无 data race，Close 与并发 handler 竞态下 go test -race 干净。
	// 语义不变：指针为 nil 表示初始化降级（告警 handler 500 / 审计查询 503 / 埋点跳过）
	// 或已 Close。Close 时锁内摘指针、锁外落盘，摘除后并发 handler 走降级路径而非
	// 触碰已关闭 store。
	// auditStore 为 nil 表示初始化降级（GET /api/v1/audit 一律 503，写路径埋点静默跳过）；
	// 与告警子系统同一路径内对称关闭（只关一次）。
	auditStore atomic.Pointer[AuditStore]
	// 告警中心三件套：alertStore 为 nil 表示初始化降级（相关告警 handler 一律 500）；
	// webhookDisp/alertEval 仅在 alertStore 非 nil 时创建，节点删除级联清理依赖二者非 nil。
	// webhookQ 为本 Server 独占的 webhook 投递队列（与 webhookDisp.queue 同一对象），
	// Close 时先停 alertEval（生产者）再关闭 webhookQ，杜绝关闭后新入队。
	alertStore atomic.Pointer[AlertStore]
	// alertSilences 为维护窗口（维护静默）存储：nil 表示初始化降级（维护窗口 handler 一律 500），
	// 同时注入 alertEval 供通知静默判定；Close 时与告警中心对称置 nil。
	alertSilences atomic.Pointer[AlertSilenceStore]
	webhookDisp   *WebhookDispatcher
	webhookQ      atomic.Pointer[alertWebhookQueue]
	alertEval     atomic.Pointer[AlertEvaluator]
	alertCloseMu  sync.Mutex
	alertClosed   bool
	// perfMu 保护 perfCache 与 perfFlight；perfFlight 按节点防重入进行中的诊断采集。
	perfMu     sync.Mutex
	perfCache  map[string]*protocol.PerfAnalysisReport
	perfFlight map[string]*perfAnalysisTask
	// perfCacheTTL 诊断缓存最短有效时长（默认 perfAnalysisRefreshTTL，便于单测注入）。
	// 由 perfMu 保护读写。
	perfCacheTTL time.Duration
	// aiIPStats 记录 AI 反向代理观察到的 per-IP 请求量（内存 + DataDir JSON 持久化）。
	aiIPStats *aiIPStatsStore
	// aiProxyEnabled 镜像 settings.AI.ProxyEnabled，供代理热路径无锁读取（applySettingsToRuntime 更新）。
	aiProxyEnabled atomic.Bool

	// jobManager 为 S3 任务中心调度器（持久化任务存储 + 有界 worker 池）；
	// jobsIdempotency 绑定 Idempotency-Key 到发起主体与规范化请求体。
	jobManager      *JobManager
	jobsIdemMu      sync.Mutex
	jobsIdempotency map[string]jobsIdempotencyEntry
	// jobsIdemLoadFailed 标记 Idempotency 映射启动加载失败（瞬时 I/O 或解码失败，
	// jobsIdemMu 保护）：降级期间幂等键准入 fail-closed（503），持久化拒绝覆盖
	// 磁盘映射文件；键入请求可惰性重载恢复（R13-P1-02）。
	jobsIdemLoadFailed bool

	// migrationMu 保护 closing/migrationGen/migrationCancels 的读写；migrationWG
	// 跟踪在途存储迁移（MigrateToSQLDatabase / MigrateActiveStoresToLocal，
	// R6-C P1-03）：Close 先置 closing 拒绝新迁移，再取消全部在途迁移 ctx 并
	// migrationWG.Wait() join，之后才摘除 alertStore/auditStore 指针——迁移全程
	// 持有启动时快照的子系统引用，且各导出阶段检查 ctx.Err()，被取消/失败时
	// 整体报错，杜绝 Close 超时路径（main.go httpShutdownSec 后强制 srv.Close）
	// 把指针中途置 nil 导致迁移静默跳过告警/审计导出并「成功」落盘新 DB 配置。
	migrationMu      sync.Mutex
	migrationWG      sync.WaitGroup
	migrationCancels map[uint64]context.CancelFunc
	migrationGen     uint64
	closing          bool

	settingsMu        sync.RWMutex
	settingsStore     *SettingsStore
	blueprintOnce     sync.Once
	blueprintMgr      *blueprintManager
	versionBaselineMu sync.Mutex
}

// BmcCredential stores Redfish/BMC access credentials on Master.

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

		migrationCancels: make(map[uint64]context.CancelFunc),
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
	s.aiMonitor.SetHistoryStore(newAIHistoryStore(cfg.DataDir))
	s.aiIPStats = newAIIPStatsStore(cfg.DataDir)
	s.aiMonitor.SetIPStatsStore(s.aiIPStats)
	s.bmcVerifier = newBMCPowerVerificationManager(s)
	// S3 任务中心：持久化存储 + 调度器。存储初始化失败不阻断启动（任务 API 降级）。
	if jobStore, err := newJobStore(cfg.DataDir, logger); err != nil {
		logger.Printf("warning: 任务中心存储初始化失败，任务 API 将不可用: %v", err)
	} else {
		s.jobManager = newJobManager(s, jobStore)
	}
	s.jobsIdempotency = make(map[string]jobsIdempotencyEntry)
	s.jobsIdemLoad()
	s.aiProxyEnabled.Store(true) // 无 settingsStore 时（单测）保持代理可用；有则由 applySettingsToRuntime 覆盖
	s.initAlertSubsystem(logger)
	s.initAuditStore(logger)
	// P1-13：审计存储就绪后对账终态审计（持久化幂等：恢复的 interrupted
	// 任务与崩溃前审计失败的任务补记一次）。
	if s.jobManager != nil {
		s.jobManager.reconcileFinalAudits()
	}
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
	s.alertStore.Store(alerts)
	// 维护窗口（静默）存储：初始化失败不阻断启动，相关 handler 降级 500；
	// 成功时同时注入评估器供通知静默判定。
	silences, err := newAlertSilenceStore(s.cfg.DataDir)
	if err != nil {
		logger.Printf("warning: 静默存储初始化失败，维护窗口 API 将不可用: %v", err)
	}
	s.alertSilences.Store(silences)
	s.webhookDisp = newWebhookDispatcher(alerts)
	s.webhookDisp.smtp = s.cfg.AlertSMTP
	s.webhookQ.Store(s.webhookDisp.queue)
	s.alertEval.Store(newAlertEvaluator(s.store, alerts, s.webhookDisp, s.events))
	s.alertEval.Load().hardwareExecutor = func() CommandExecutor { return s.executor }
	// S1 AI 告警观测源：在 monitor 与 history store 初始化之后注入（NewServer
	// 中 aiMonitor 先于 initAlertSubsystem 构造）。aiKeyResolver 同源注入：
	// R3-P1-01 遗留显示名身份迁移。
	aiProv := newAIAlertEvaluator(s.aiMonitor, alerts)
	s.alertEval.Load().aiProvider = aiProv
	s.alertEval.Load().aiKeyResolver = aiProv
	if silences != nil {
		s.alertEval.Load().silences = silences
	}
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
	s.auditStore.Store(st)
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
	if s.cfg.ConsoleAuth != nil {
		return http.HandlerFunc(s.withConsoleAuth)
	}
	return s.mux
}

func (s *Server) registerRoutes() {
	if s.cfg.ConsoleAuth != nil {
		s.registerConsoleAuthRoutes()
	}
	s.mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /metrics", s.handlePrometheusMetrics)
	s.mux.HandleFunc("GET /api/v1/cluster/summary", s.handleClusterSummary)
	s.mux.HandleFunc("POST /api/v1/enroll", s.handleEnroll)
	s.mux.HandleFunc("GET /api/v1/agent/connect", s.handleAgentConnect)
	s.mux.HandleFunc("POST /api/v1/agent/deregister", s.handleAgentDeregister)
	s.mux.HandleFunc("GET /api/v1/ws/events", s.handleWSEvents)
	s.mux.HandleFunc("GET /api/v1/nodes", s.handleListNodes)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}", s.handleGetNode)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}/topology", s.handleGetNodeTopology)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}/blueprint", s.handleGetNodeBlueprint)
	s.mux.HandleFunc("GET /api/v1/blueprints/catalog", s.handleGetBlueprintCatalog)
	s.mux.HandleFunc("GET /api/v1/blueprints/item/{path...}", s.handleGetBlueprintItem)
	s.mux.HandleFunc("POST /api/v1/blueprints/sync", s.handleSyncBlueprints)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}/metrics/history", s.handleGetNodeMetricsHistory)
	s.mux.HandleFunc("GET /api/v1/versions/inventory", s.handleVersionInventory)
	s.mux.HandleFunc("PUT /api/v1/versions/baseline", s.handleSetVersionBaseline)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}/kernel-logs", s.handleGetNodeKernelLogs)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}/ai", s.handleNodeAI)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}/terminal", s.handleNodeTerminalWS)
	s.mux.HandleFunc("GET /api/v1/nodes/{id}/files/download", s.handleNodeFileDownload)
	s.mux.HandleFunc("POST /api/v1/nodes/{id}/files/upload", s.handleNodeFileUpload)
	s.mux.HandleFunc("PUT /api/v1/nodes/{id}/topology/layout", s.handleSaveNodeLayout)
	s.mux.HandleFunc("POST /api/v1/nodes/{id}/command", s.handleNodeCommand)
	s.mux.HandleFunc("POST /api/v1/inspections", s.handleGroupInspection)
	s.registerJobRoutes()
	s.mux.HandleFunc("GET /api/v1/ai/overview", s.handleAIOverviewAttributed)
	s.mux.HandleFunc("GET /api/v1/ai/endpoints", s.handleListManualAIEndpointsScoped)
	s.mux.HandleFunc("GET /api/v1/ai/ip-stats", s.handleAIIPStats)
	s.mux.HandleFunc("GET /api/v1/ai/history", s.handleAIHistoryScoped)
	s.mux.HandleFunc("GET /api/v1/ai/regressions", s.handleAIRegressionsScoped)
	s.mux.HandleFunc("/api/v1/ai/proxy/{service_id}/{path...}", s.handleAIProxy)
	// 写路径走审计包装 handler（复刻校验+store+PollNode 逻辑并在成功后记审计）。
	s.mux.HandleFunc("POST /api/v1/ai/endpoints", s.handleUpsertManualAIEndpointAudit)
	s.mux.HandleFunc("DELETE /api/v1/ai/endpoints/{id}", s.handleDeleteManualAIEndpointAudit)
	s.mux.HandleFunc("GET /api/v1/audit", s.handleListAuditEvents)
	s.mux.HandleFunc("POST /api/v1/appliances/probe", s.handleProbeAppliance)
	s.mux.HandleFunc("POST /api/v1/bmc/probe-batch", s.handleBatchProbeBMC)
	s.mux.HandleFunc("POST /api/v1/bmc/power", s.handleBMCPowerPower)
	s.mux.HandleFunc("GET /api/v1/bmc/operations/{id}", s.handleGetBmcOperation)
	s.mux.HandleFunc("GET /api/v1/bmc", s.handleListBMCsScoped)
	s.mux.HandleFunc("PUT /api/v1/bmc/credentials", s.handleUpdateBMCCredentials)
	s.mux.HandleFunc("GET /api/v1/topology", s.handleTopology)
	s.mux.HandleFunc("POST /api/v1/tokens", s.handleCreateToken)
	// AI 友好文档目录（/api/v1/openapi.json、/api/v1/commands/schema 需会话；
	// /llms.txt、/docs、/docs 为根级路由，withConsoleAuth 对非 /api/ 路径直接放行，免认证）。
	s.mux.HandleFunc("GET /api/v1/openapi.json", s.handlerOpenAPI)
	s.mux.HandleFunc("GET /api/v1/commands/schema", s.handlerCommandsSchema)
	s.mux.HandleFunc("GET /llms.txt", s.handlerLlmsTXT)
	s.mux.HandleFunc("GET /docs", s.handlerDocsHTML)
	s.mux.HandleFunc("GET /api/docs", s.handlerDocsHTML)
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

	if s.cfg.WebFS != nil {
		s.mux.Handle("/", s.handleSPA(s.cfg.WebFS))
	}
}

// StartAlertEvaluator 启动告警评估后台循环（interval<=0 时用默认间隔）。
// 幂等（内部 startOnce），未初始化 alertStore 时静默跳过。
func (s *Server) StartAlertEvaluator(interval time.Duration) {
	ev := s.alertEval.Load()
	if ev == nil {
		return
	}
	ev.Start(interval)
}

// AlertEvaluator 返回评估器实例（可能为 nil，表示 alertStore 初始化降级）。
func (s *Server) AlertEvaluator() *AlertEvaluator {
	return s.alertEval.Load()
}

// Close 优雅关闭告警与审计子系统：先在 alertCloseMu 之外取消 BMC 电源操作验证循环并
// join 全部验证 goroutine（进行中的验证 goroutine 落终态审计时会经 readAuditStore
// 拿 alertCloseMu——锁内取消/join 会构成死锁），再停评估循环（生产者，内部含
// AlertStore 落盘 Close），然后关闭本 Server 独占的 webhook 投递队列（取消在途投递、
// 排空积压、退出 worker），最后把 alertStore 置 nil 使并发中的告警 handler 走 500
// 降级路径而非触碰已关闭的 store；同一路径内对称关闭 auditStore（置 nil 与
// handleListAuditEvents 的加锁读对称，落盘 Close 在锁外执行，只关一次）。
// 幂等安全：重复调用直接返回。
//
// R5-C（P1-04）指针同步：五个子系统指针（alertStore/alertSilences/webhookQ/
// alertEval/auditStore）均为 atomic.Pointer，Close 在 alertCloseMu 内 Load+Swap(nil)
// （含发布屏障），全部读点经 Load 读——指针读写无 data race，与并发 handler
// （requireAlertStore/readAuditStore/节点级联清理/applySettingsToRuntime）竞态下
// go test -race 干净。摘除后并发 handler 走降级路径（500/503/静默跳过），
// 不会触碰已关闭的 store；落盘 Close 仍在锁外，保持「业务停止先于落盘」的语义。
//
// R6-C（P1-03）迁移生命周期协调：Close 先置 closing=true（拒绝新迁移，handler
// 侧返回 503），再 migrationWG.Wait() join 全部在途存储迁移——之后才摘除
// alertStore/alertSilences/auditStore 指针。迁移内部对子系统的引用在启动时快照
// 持有，且每个导出阶段都检查 ctx.Err()，被取消/中途失败时整体报错（调用方
// handlePutSettings 因此不会落盘新 DB 配置），绝不静默跳过告警/审计导出。
func (s *Server) Close() error {
	// cancelAll 内部 wg.Wait() 等待的验证 goroutine 会调用 readAuditStore（拿
	// alertCloseMu），所以 cancelAll 必须在拿 alertCloseMu 之前完成，杜绝死锁。
	if s.bmcVerifier != nil {
		s.bmcVerifier.cancelAll()
	}
	// R6-C：先置 closing 拒绝新迁移（migrationMu 与迁移准入互斥），再 join 全部
	// 在途迁移。migrationWG 必须在 alertCloseMu 之外等待：迁移导出的告警/审计
	// 快照只拿 AlertStore/AuditStore 自身的锁，不拿 alertCloseMu，无死锁风险；
	// 且迁移完成前指针绝不摘除，迁移全程引用有效。
	s.migrationMu.Lock()
	s.closing = true
	s.migrationMu.Unlock()
	s.cancelMigrationContexts()
	s.migrationWG.Wait()
	// S3 任务中心关停序列（规格 3.7）：拒绝新任务 → 取消调度器与节点上下文 →
	// join worker → 落盘 interrupted 终态。必须先于审计指针摘除与 AI 监控关闭。
	if s.jobManager != nil {
		s.jobManager.Shutdown()
	}
	s.alertCloseMu.Lock()
	if s.alertClosed {
		s.alertCloseMu.Unlock()
		return nil
	}
	s.alertClosed = true
	ev := s.alertEval.Swap(nil)
	q := s.webhookQ.Swap(nil)
	// alertStore/auditStore 置 nil 与 requireAlertStore/readAuditStore 的 Load 读对称
	// （必须在锁内，避免与并发 handler 的指针读取竞态）；各自的落盘 Close() 仍在
	// 锁外执行，保持 store 生命周期晚于业务停止的语义。alertStore 本体由
	// ev.Close() 内部经 alerts.Close() 落盘（评估器持有同一 store 引用）。
	s.alertStore.Swap(nil)
	silences := s.alertSilences.Swap(nil)
	auditStore := s.auditStore.Swap(nil)
	s.alertCloseMu.Unlock()
	var firstErr error
	if ev != nil {
		// ev.Close 内部会执行 alerts.Close()（Stop 之后）。
		// 先停评估循环，确保其后不再有 DispatchAlert 入队。
		if err := ev.Close(); err != nil {
			firstErr = err
		}
	}
	if silences != nil {
		// 静默存储落盘失败仅记日志，绝不覆盖/中断告警侧的关闭结果（best-effort）。
		if err := silences.Close(); err != nil && firstErr == nil {
			s.logger.Printf("warning: 静默存储关闭落盘失败: %v", err)
		}
	}
	if q != nil {
		// 队列关闭：取消在途 HTTP 投递、丢弃剩余积压、等待全部 worker 退出，
		// 避免 Close 返回后仍有后台 goroutine 访问已置 nil 的 store。
		q.close()
	}
	if auditStore != nil {
		// 审计落盘失败仅记日志，绝不覆盖/中断告警侧的关闭结果（best-effort）。
		if err := auditStore.Close(); err != nil && firstErr == nil {
			s.logger.Printf("warning: 审计存储关闭落盘失败: %v", err)
		}
	}
	if s.aiMonitor != nil {
		// P1-09b：先停 AI 采集生产者并 join 全部在途 poller，再最终落盘历史
		// （Close 内部保证：closed 置位 → 取消 ctx → pollWG.Wait → history.Flush，
		// 最终 flush 之后绝无任何采样或异步写盘活动）。
		s.aiMonitor.Close()
	}
	if s.aiIPStats != nil {
		// S2 关停时序：aiMonitor.Close 已 join 全部网关摄取生产者（pollSingleNode），
		// 此处停 IP 统计 ticker、join 在途写盘并做最终同步落盘；失败仅记日志
		// （与其他 Master store 的关闭语义一致）。
		if err := s.aiIPStats.Close(); err != nil {
			s.logger.Printf("warning: AI IP 统计关闭落盘失败: %v", err)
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

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
