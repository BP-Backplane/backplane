package master

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	s.mux.HandleFunc("POST /api/v1/system/db/migrate", s.handleMigrateDB)

	if s.cfg.WebFS != nil {
		s.mux.Handle("/", s.handleSPA(s.cfg.WebFS))
	}
}

// ErrServerClosing 表示 Server.Close 已开始关闭：此后新迁移一律拒绝（503），
// 在途迁移被 cancelMigrationContexts 取消并整体失败。
var ErrServerClosing = errors.New("server 正在关闭")

// migrationRefs 是一次存储迁移启动时快照持有的全部必需子系统引用（R6-C P1-03）。
// 迁移全程使用这份快照而非中途 Load：Close 摘除指针后迁移仍持有有效引用，
// 且每个导出阶段检查 ctx.Err()，取消/失败时整体报错——绝不静默跳过告警/审计导出。
type migrationRefs struct {
	alertStore *AlertStore
	auditStore *AuditStore
	wsTargets  *webservicesTargetStore
}

// beginMigration 注册一次存储迁移：Server 已 closing 时拒绝（ErrServerClosing），
// 否则派生可取消 ctx 并登记 migrationWG 与取消函数。返回的 cancel 由调用方在
// 迁移结束时 defer 调用；mctx 会被 Server.Close 的 cancelMigrationContexts 取消。
//
// R7-C（P1-03）gen 在准入时（migrationMu 内）递增分配：并发迁移 A、B 各自拿到
// 严格唯一的 key——旧实现 gen 在 endMigration 递增，A/B 并发时共享同一 key，
// 先结束者 delete 掉的取消函数属于后结束者，Close 取消会丢失（B 取消后 A 的
// ctx 仍存活，migrationWG.Wait 直至迁移自然结束才返回）。
func (s *Server) beginMigration(ctx context.Context) (context.Context, context.CancelFunc, migrationRefs, uint64, error) {
	s.migrationMu.Lock()
	if s.closing {
		s.migrationMu.Unlock()
		return nil, nil, migrationRefs{}, 0, ErrServerClosing
	}
	gen := s.migrationGen
	s.migrationGen++
	s.migrationWG.Add(1)
	mctx, cancel := context.WithCancel(ctx)
	s.migrationCancels[gen] = cancel
	refs := migrationRefs{
		alertStore: s.alertStore.Load(),
		auditStore: s.auditStore.Load(),
		wsTargets:  s.wsTargets,
	}
	s.migrationMu.Unlock()
	return mctx, cancel, refs, gen, nil
}

// endMigration 注销一次迁移（与 beginMigration 的 Add(1) 配对）：仅删除自己的
// gen 条目，gen 分配在 beginMigration 准入时已完成（R7-C）。
func (s *Server) endMigration(gen uint64) {
	s.migrationMu.Lock()
	delete(s.migrationCancels, gen)
	s.migrationMu.Unlock()
	s.migrationWG.Done()
}

// cancelMigrationContexts 取消全部在途迁移的 ctx（Server.Close 在置 closing 后、
// migrationWG.Wait 前调用）：迁移内部各导出阶段检查 ctx.Err()，被取消的迁移在
// 下一阶段整体失败返回错误，绝不静默跳过告警/审计导出。
func (s *Server) cancelMigrationContexts() {
	s.migrationMu.Lock()
	defer s.migrationMu.Unlock()
	for _, cancel := range s.migrationCancels {
		cancel()
	}
}

// requireMigrationStores 校验迁移必需的告警/审计子系统引用齐备（初始化降级时
// alertStore/auditStore 为 nil）：缺失即整体失败，绝不静默跳过对应导出。
func requireMigrationStores(refs migrationRefs) error {
	if refs.alertStore == nil {
		return errors.New("告警存储未初始化，无法迁移告警数据")
	}
	if refs.auditStore == nil {
		return errors.New("审计存储未初始化，无法迁移审计数据")
	}
	return nil
}

// checkMigrationCtx 在迁移各导出阶段之间检查 ctx：被取消（含 Server.Close 取消）
// 或调用方超时即中断迁移，返回 ctx.Err() 供上层包装为失败。
func checkMigrationCtx(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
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

func (s *Server) handleNodeCommand(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("id")
	if _, ok := s.store.GetNode(nodeID); !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	var req protocol.CommandRequest
	// P0-01 严格解析：单个 JSON 对象 + EOF（尾部数据/畸形 JSON 一律 400），
	// 与 withConsoleAuth 的严格解析语义一致——handler 解码的就是中间件校验过的
	// 那一个对象，杜绝尾随数据让两级解析看到不同命令。EOF 判定用第二次
	// Decode 必须返回 io.EOF（Decoder.More() 对尾部 } / ] 返回 false，会漏放）。
	cmdDec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256*1024))
	var extra json.RawMessage
	if err := cmdDec.Decode(&req); err != nil || cmdDec.Decode(&extra) != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "远程指令请求格式无效")
		return
	}
	if req.Action == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少指令动作参数 (action)")
		return
	}
	if s.cfg.ConsoleAuth != nil && !roleAllows(requestConsoleUser(r).Role, consoleCommandRole(req)) {
		writeJSONError(w, http.StatusForbidden, "当前角色无权执行此指令")
		return
	}
	// P0-01 双重收敛：受限令牌 bmc_power 已在 withConsoleAuth 403；此处针对
	// 精确解码后的命令再判定一次（防御纵深，杜绝任何中间件旁路）。
	if cred, ok := r.Context().Value(patCredentialKey{}).(*apiToken); ok && cred != nil {
		if denied, reason := patCommandDenial(cred, req); denied {
			writeJSONError(w, http.StatusForbidden, reason)
			return
		}
	}
	// bmc_power 旁路收敛：通用指令通道直达专用已验证端点（confirm 门禁/凭据解析/
	// bmcVerifier 跟踪/审计与 POST /api/v1/bmc/power 完全一致）。
	if req.Action == "bmc_power" {
		s.dispatchGenericBMCPower(w, r, req)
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
		// P0-03 存储凭据绑定：manual_id 解析出的端点必须属于目标节点（节点绑定时），
		// 目标地址必须与存储端点一致（为空时以存储 URL 绑定覆写），受限令牌还须命中
		// 端点归属节点作用域——杜绝调用方携任意 endpoint 把存储 API Key 引流到外部地址。
		manualID := strings.TrimSpace(paramStr(req.Params, "manual_id"))
		if manualID != "" {
			ep, ok := s.store.GetManualAIEndpoint(manualID)
			if !ok {
				writeJSONError(w, http.StatusNotFound, "未找到指定的 AI 服务端点")
				return
			}
			epURL := strings.TrimRight(strings.TrimSpace(ep.URL), "/")
			if ep.NodeID != "" && ep.NodeID != nodeID {
				writeJSONError(w, http.StatusForbidden, "AI 服务端点不属于该节点")
				return
			}
			if denied, reason := patAIBenchmarkEndpointDenied(s, ep.NodeID, requestPATScope(r)); denied {
				writeJSONError(w, http.StatusForbidden, reason)
				return
			}
			dest := strings.TrimRight(strings.TrimSpace(paramStr(req.Params, "endpoint")), "/")
			if epURL != "" {
				if dest == "" {
					req.Params["endpoint"] = epURL
				} else if dest != epURL {
					writeJSONError(w, http.StatusBadRequest, "AI 测速目标地址与存储端点不一致")
					return
				}
			}
			if paramStr(req.Params, "api_key") == "" && ep.APIKey != "" {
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
	case protocol.ActionPkgCheckUpdates:
		// 只读升级检查（apt list --upgradable 等）收敛为 60s。
		var cancel context.CancelFunc
		cmdCtx, cancel = context.WithTimeout(r.Context(), 60*time.Second)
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
