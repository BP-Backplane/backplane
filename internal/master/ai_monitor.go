package master

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const (
	defaultAIPollInterval    = 15 * time.Second
	maxAITrendPoints         = 120 // 30 minutes @ 15s
	maxAIPollConcurrency     = 8
	perNodeAIPollTimeout     = 10 * time.Second
	manualRefreshMinInterval = 2 * time.Second
)

// AIOverviewSummary summarizes cluster-wide (or node-scoped) AI services, GPU utilization, and throughput KPIs.
type AIOverviewSummary struct {
	TotalServices     int     `json:"total_services"`
	InferenceServices int     `json:"inference_services"`
	TrainingJobs      int     `json:"training_jobs"`
	HealthyServices   int     `json:"healthy_services"`
	DegradedServices  int     `json:"degraded_services"`
	LoadedModels      int     `json:"loaded_models"`
	TotalGPUs         int     `json:"total_gpus"`
	GPUUtilAvgPct     float64 `json:"gpu_util_avg_pct"`
	VRAMUsedMB        uint64  `json:"vram_used_mb"`
	VRAMTotalMB       uint64  `json:"vram_total_mb"`
	VRAMUtilPct       float64 `json:"vram_util_pct"`
	GenToksPerSec     float64 `json:"gen_toks_per_sec"`
	PromptToksPerSec  float64 `json:"prompt_toks_per_sec"`
	RequestsRunning   int     `json:"requests_running"`
	RequestsWaiting   int     `json:"requests_waiting"`
	KVCacheAvgPct     float64 `json:"kv_cache_avg_pct"`
	NodesWithAI       int     `json:"nodes_with_ai"`
	OnlineNodes       int     `json:"online_nodes"`
}

// AINodeSummary summarizes one node's AI workload & GPU resource state inside cluster overview.
type AINodeSummary struct {
	NodeID          string                      `json:"node_id"`
	Hostname        string                      `json:"hostname"`
	Status          string                      `json:"status"`
	CollectedAtUnix int64                       `json:"collected_at_unix"`
	Error           string                      `json:"error,omitempty"`
	GPUCount        int                         `json:"gpu_count"`
	GPUUtilAvgPct   float64                     `json:"gpu_util_avg_pct"`
	VRAMUsedMB      uint64                      `json:"vram_used_mb"`
	VRAMTotalMB     uint64                      `json:"vram_total_mb"`
	ServiceCount    int                         `json:"service_count"`
	TrainingCount   int                         `json:"training_count"`
	GPUs            []protocol.GPUDynamicMetric `json:"gpus,omitempty"`
	GPUProcesses    []protocol.AIGPUProcess     `json:"gpu_processes,omitempty"`
}

// AIOverviewResponse is served by GET /api/v1/ai/overview.
type AIOverviewResponse struct {
	CollectedAtUnix int64                       `json:"collected_at_unix"`
	Summary         AIOverviewSummary           `json:"summary"`
	Services        []protocol.AIServiceRecord  `json:"services"`
	Nodes           []AINodeSummary             `json:"nodes"`
	Trends          []protocol.AITrendPoint     `json:"trends"`
	ManualEndpoints []protocol.ManualAIEndpoint `json:"manual_endpoints"`
}

// AINodeDetailResponse is served by GET /api/v1/nodes/{id}/ai.
type AINodeDetailResponse struct {
	NodeID          string                      `json:"node_id"`
	Hostname        string                      `json:"hostname"`
	Status          string                      `json:"status"`
	CollectedAtUnix int64                       `json:"collected_at_unix"`
	Error           string                      `json:"error,omitempty"`
	Summary         AIOverviewSummary           `json:"summary"`
	Services        []protocol.AIServiceRecord  `json:"services"`
	GPUs            []protocol.GPUDynamicMetric `json:"gpus,omitempty"`
	GPUProcesses    []protocol.AIGPUProcess     `json:"gpu_processes,omitempty"`
	Trends          []protocol.AITrendPoint     `json:"trends"`
	ManualEndpoints []protocol.ManualAIEndpoint `json:"manual_endpoints"`
}

type nodeAISnapshot struct {
	Snapshot    protocol.AIServicesSnapshot
	CollectedAt int64
	// LastGoodAt 是最近一次成功采集的时间戳；Stale 在轮询失败时置位。
	// 失败后旧快照不得以新时间戳重复输出（F-05 stale-sample 修复）。
	LastGoodAt int64
	Stale      bool
	Error      string
}

// AIMonitor polls online agents periodically for AI services/metrics and retains a 30-minute in-memory trend ring.
type AIMonitor struct {
	store          Store
	executor       CommandExecutor
	logger         *log.Logger
	pollInterval   time.Duration
	pollReloadCh   chan time.Duration
	maxTrendPoints int
	// history 为 F-05 每服务持久化历史存储（由 Server 注入 DataDir 落盘实现；nil 时静默跳过）。
	history *aiHistoryStore
	// ipStats 为 S2 per-IP 统计存储：pollSingleNode 成功后摄取网关客户端归因
	// （source=gateway），nil 时静默跳过。
	ipStats *aiIPStatsStore
	// accelHistory 为 S5 有界加速卡观测环：成功轮询的真实 GPU 观测（拓扑回退用
	// CollectedAt 时间戳）入环，供诊断关联；始终非 nil。
	accelHistory *aiAcceleratorHistory

	// collectMu/collecting 为 Job Center ai_snapshot 的同节点 in-flight 守卫，
	// 避免后台监控与任务采集对同一节点重复下发。
	collectMu  sync.Mutex
	collecting map[string]bool

	pollMu     sync.Mutex
	lastPollAt time.Time

	// P1-09b/P1-07 关停时序：closeMu 守护 closed/cancelCtx/lifecycleWG。准入检查与
	// lifecycleWG.Add(1) 在同一临界区内原子完成：closeMu 拿到时若 closed 已置位则
	// 立即返回（绝不追加 lifecycleWG）；否则注册本次完整操作（PollAll/PollNode 从
	// 入口到退出，含 pollSingleNode 与 recordSnapshot）。Close 先置 closed 关闭
	// 采集入口并捕获 cancel，再取消 ctx、join 全部已准入操作（lifecycleWG.Wait），
	// 最后才 history.Flush——保证最终 flush 之后不再有任何采样或异步写盘活动。
	closeMu     sync.Mutex
	closed      bool
	cancelCtx   context.CancelFunc
	lifecycleWG sync.WaitGroup

	mu            sync.RWMutex
	snapshots     map[string]*nodeAISnapshot
	clusterTrends []protocol.AITrendPoint
	nodeTrends    map[string][]protocol.AITrendPoint
}

// NewAIMonitor constructs an AIMonitor with default 15s polling and 30-minute (120-point) trend history.
func NewAIMonitor(store Store, executor CommandExecutor, logger *log.Logger) *AIMonitor {
	if logger == nil {
		logger = log.Default()
	}
	return &AIMonitor{
		store:          store,
		executor:       executor,
		logger:         logger,
		pollInterval:   defaultAIPollInterval,
		pollReloadCh:   make(chan time.Duration, 1),
		maxTrendPoints: maxAITrendPoints,
		snapshots:      make(map[string]*nodeAISnapshot),
		nodeTrends:     make(map[string][]protocol.AITrendPoint),
		collecting:     make(map[string]bool),
		accelHistory:   newAIAcceleratorHistory(),
	}
}

// SetPollInterval updates AI service polling cadence dynamically.
func (m *AIMonitor) SetPollInterval(d time.Duration) {
	if d < 2*time.Second {
		d = 2 * time.Second
	}
	m.mu.Lock()
	m.pollInterval = d
	ch := m.pollReloadCh
	m.mu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		default:
		}
		ch <- d
	}
}

// SetExecutor allows updating the command executor (e.g. in unit tests).
func (m *AIMonitor) SetExecutor(exec CommandExecutor) {
	m.mu.Lock()
	m.executor = exec
	m.mu.Unlock()
}

// SetHistoryStore attaches the F-05 persistent per-service AI history store.
func (m *AIMonitor) SetHistoryStore(st *aiHistoryStore) {
	m.mu.Lock()
	m.history = st
	m.mu.Unlock()
}

// SetIPStatsStore attaches the S2 per-IP stats store for gateway client attribution.
func (m *AIMonitor) SetIPStatsStore(st *aiIPStatsStore) {
	m.mu.Lock()
	m.ipStats = st
	m.mu.Unlock()
}

// Start runs the background AI service collector loop until ctx is canceled.
func (m *AIMonitor) Start(ctx context.Context) {
	// 派生可取消 ctx 供 Close 取消（幂等：重复 Start 取最后一次）。Close 取消
	// cancelCtx 即让 Start 循环与全部在途 poller 快速退出；循环本身改用派生 ctx，
	// 否则 Close 的 cancel 传不进去。
	m.closeMu.Lock()
	runCtx, cancelCtx := context.WithCancel(ctx)
	m.cancelCtx = cancelCtx
	m.closeMu.Unlock()
	defer cancelCtx()

	// Wait briefly on startup so reconnecting agents establish Yamux sessions first.
	select {
	case <-runCtx.Done():
		return
	case <-time.After(3 * time.Second):
	}

	m.PollAll(runCtx)

	m.mu.RLock()
	initInterval := m.pollInterval
	m.mu.RUnlock()
	ticker := time.NewTicker(initInterval)
	defer ticker.Stop()
	for {
		select {
		case <-runCtx.Done():
			return
		case nextDur := <-m.pollReloadCh:
			if nextDur > 0 {
				ticker.Reset(nextDur)
			}
		case <-ticker.C:
			m.PollAll(runCtx)
		}
	}
}

// Close stops and joins all AI sampling producers, then force-flushes the history store
// (idempotent). 关停时序（P1-09b/P1-07）：先置 closed 关闭采集入口（此后 PollAll/
// PollNode 的准入检查失败，绝不注册 lifecycleWG），再取消 Start 派生的主 ctx 并 join
// 全部已准入操作（lifecycleWG.Wait：PollAll/PollNode 从入口到退出整体在册，进行中的
// pollSingleNode 经 ctx 取消快速退出并落完 gap 采样），最后才调用 history.Flush——
// 保证最终 flush 之后绝无任何采样或异步写盘活动。
func (m *AIMonitor) Close() {
	m.closeMu.Lock()
	if m.closed {
		m.closeMu.Unlock()
		return
	}
	m.closed = true
	cancel := m.cancelCtx
	m.closeMu.Unlock()
	if cancel != nil {
		cancel()
	}
	m.lifecycleWG.Wait()
	m.history.Flush()
}

// RefreshAll triggers an on-demand cluster poll with a short debounce to avoid thundering herds.
func (m *AIMonitor) RefreshAll(ctx context.Context) {
	m.pollMu.Lock()
	if time.Since(m.lastPollAt) < manualRefreshMinInterval {
		m.pollMu.Unlock()
		return
	}
	m.pollMu.Unlock()
	m.PollAll(ctx)
}

// PollAll fans out `ai_services_list` across all online nodes and appends a cluster + per-node trend sample.
func (m *AIMonitor) PollAll(ctx context.Context) {
	m.pollMu.Lock()
	defer m.pollMu.Unlock()

	m.mu.RLock()
	exec := m.executor
	m.mu.RUnlock()
	if exec == nil {
		return
	}

	// P1-07：准入检查与 lifecycleWG 注册原子完成——持 closeMu 检查 closed，未关闭
	// 则就地注册本次完整操作（入口到退出，含 pollSingleNode 与 recordSnapshot）。
	// Close 拿到 closeMu 后置 closed：已注册的操作必被 lifecycleWG.Wait join，
	// 后到的调用检查失败直接返回，绝不产生 Close 之后的采样。
	m.closeMu.Lock()
	if m.closed {
		m.closeMu.Unlock()
		return
	}
	m.lifecycleWG.Add(1)
	m.closeMu.Unlock()
	defer m.lifecycleWG.Done()

	// 准入后再复核一次（Close 可能恰在准入后、此处之前完成置位）：已关闭则退出，
	// 不再发起任何采集。
	m.closeMu.Lock()
	closed := m.closed
	m.closeMu.Unlock()
	if closed {
		return
	}

	nodes := m.store.ListNodes()
	var targets []NodeRecord
	hasAnyLiveSession := exec.ActiveCount() > 0
	for _, n := range nodes {
		if n.Status != graph.StatusOnline {
			continue
		}
		if hasAnyLiveSession && !exec.HasSession(n.ID) {
			continue
		}
		targets = append(targets, n)
	}

	// P1-07：fan-out goroutine 用本次调用私有的 WaitGroup（与 lifecycleWG 解耦，
	// 避免 PollNode 的注册与 PollAll 的 Wait 重叠）；lifecycleWG 仍覆盖整个 PollAll。
	var fanoutWG sync.WaitGroup
	sem := make(chan struct{}, maxAIPollConcurrency)
	for _, node := range targets {
		fanoutWG.Add(1)
		go func(n NodeRecord) {
			defer fanoutWG.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			m.pollSingleNode(ctx, exec, n)
		}(node)
	}
	fanoutWG.Wait()

	m.lastPollAt = time.Now()
	m.recordTrendsLocked(nodes)
}

// PollNode immediately polls a single node and refreshes its cached snapshot.
func (m *AIMonitor) PollNode(ctx context.Context, nodeID string) {
	m.mu.RLock()
	exec := m.executor
	m.mu.RUnlock()
	if exec == nil {
		return
	}
	// P1-07：准入检查与 lifecycleWG 注册原子完成（语义同 PollAll）：持 closeMu 检查
	// closed，未关闭则就地注册本次完整操作（入口到退出，含 pollSingleNode 与
	// recordSnapshot）；Close 拿到 closeMu 后置 closed，已注册操作必被 join。
	m.closeMu.Lock()
	if m.closed {
		m.closeMu.Unlock()
		return
	}
	m.lifecycleWG.Add(1)
	m.closeMu.Unlock()
	defer m.lifecycleWG.Done()

	// 准入后再复核一次（Close 可能恰在准入后、此处之前完成置位）：已关闭则退出。
	m.closeMu.Lock()
	closed := m.closed
	m.closeMu.Unlock()
	if closed {
		return
	}
	node, ok := m.store.GetNode(nodeID)
	if !ok || node.Status != graph.StatusOnline {
		return
	}
	if exec.ActiveCount() > 0 && !exec.HasSession(node.ID) {
		return
	}
	m.pollSingleNode(ctx, exec, *node)
	m.recordSingleNodeTrend(*node)
}

// CollectNode 立即对单个节点执行一次 ai_services_list 采集并返回快照（Job Center
// ai_snapshot 用）。复用手工端点注入、节点所有权、超时语义；不改动监控缓存/趋势。
// 同节点并发去重：后台监控与该采集不同时对同一节点重复下发（in-flight 守卫）。
func (m *AIMonitor) CollectNode(ctx context.Context, nodeID string) (protocol.AIServicesSnapshot, error) {
	return m.CollectNodeWithRevalidate(ctx, nodeID, nil)
}

// CollectNodeWithRevalidate 是带派发终界复核钩子的 CollectNode：beforeExec 在
// 全部阻塞准备（采集锁、节点查找、会话查找、手工端点注入）完成后、Agent 执行
// 器调用之前运行（P0-02：类型专属准备期间的凭据/分组变更在派发前生效）。
func (m *AIMonitor) CollectNodeWithRevalidate(ctx context.Context, nodeID string, beforeExec func() error) (protocol.AIServicesSnapshot, error) {
	m.mu.RLock()
	exec := m.executor
	m.mu.RUnlock()
	if exec == nil {
		return protocol.AIServicesSnapshot{}, errors.New("指令执行器未初始化")
	}
	m.collectMu.Lock()
	if m.collecting[nodeID] {
		m.collectMu.Unlock()
		return protocol.AIServicesSnapshot{}, errors.New("节点正在被采集，请稍后重试")
	}
	m.collecting[nodeID] = true
	m.collectMu.Unlock()
	defer func() {
		m.collectMu.Lock()
		delete(m.collecting, nodeID)
		m.collectMu.Unlock()
	}()

	node, ok := m.store.GetNode(nodeID)
	if !ok {
		return protocol.AIServicesSnapshot{}, errors.New("节点不存在")
	}
	if node.Status != graph.StatusOnline {
		return protocol.AIServicesSnapshot{}, errors.New("节点离线")
	}
	if exec.ActiveCount() > 0 && !exec.HasSession(node.ID) {
		return protocol.AIServicesSnapshot{}, errors.New("节点 Agent 会话不存在")
	}

	manuals := m.store.ListManualAIEndpoints(node.ID)
	params := map[string]any{}
	if len(manuals) > 0 {
		params["manual_endpoints"] = manuals
	}
	cmdCtx, cancel := context.WithTimeout(ctx, perNodeAIPollTimeout)
	defer cancel()
	if beforeExec != nil {
		if err := beforeExec(); err != nil {
			return protocol.AIServicesSnapshot{}, err
		}
	}
	resp, err := exec.ExecuteCommand(cmdCtx, node.ID, protocol.CommandRequest{
		Action: "ai_services_list",
		Params: params,
	})
	if err != nil {
		return protocol.AIServicesSnapshot{}, err
	}
	if resp == nil || !resp.OK {
		msg := "AI 服务采集失败"
		if resp != nil && strings.TrimSpace(resp.Error) != "" {
			msg = strings.TrimSpace(resp.Error)
		}
		return protocol.AIServicesSnapshot{}, errors.New(msg)
	}
	var snap protocol.AIServicesSnapshot
	// P1-14：ai_snapshot 载荷必须存在且可解析；缺失绝不是空成功快照。
	var hasSnap bool
	if resp.Data != nil {
		if raw, ok := resp.Data["ai_snapshot"]; ok && raw != nil {
			b, mErr := json.Marshal(raw)
			if mErr != nil {
				return protocol.AIServicesSnapshot{}, fmt.Errorf("AI 快照序列化失败: %w", mErr)
			}
			if uErr := json.Unmarshal(b, &snap); uErr != nil {
				return protocol.AIServicesSnapshot{}, fmt.Errorf("AI 快照解析失败: %w", uErr)
			}
			hasSnap = true
		}
	}
	if !hasSnap {
		return protocol.AIServicesSnapshot{}, errors.New("Agent 未返回 AI 快照载荷（ai_snapshot 缺失）") //nolint:staticcheck // ST1005: 保留专有名词 Agent 开头
	}
	if snap.CollectedAtUnix == 0 {
		snap.CollectedAtUnix = time.Now().Unix()
	}
	for i := range snap.Services {
		snap.Services[i].NodeID = node.ID
		snap.Services[i].Hostname = node.Host.Hostname
	}
	if len(snap.GPUs) == 0 {
		if rep, ok := m.store.GetTopologyReport(node.ID); ok && len(rep.GPUMetrics) > 0 {
			snap.GPUs = append([]protocol.GPUDynamicMetric(nil), rep.GPUMetrics...)
		}
	}
	return snap, nil
}

func (m *AIMonitor) pollSingleNode(ctx context.Context, exec CommandExecutor, node NodeRecord) {
	// 与 CollectNode 共享同一 in-flight 守卫（P1-14）：后台监控与 Job Center
	// 绝不对同一节点同时重复下发 ai_services_list；已被占用则跳过本轮。
	m.collectMu.Lock()
	if m.collecting[node.ID] {
		m.collectMu.Unlock()
		return
	}
	m.collecting[node.ID] = true
	m.collectMu.Unlock()
	defer func() {
		m.collectMu.Lock()
		delete(m.collecting, node.ID)
		m.collectMu.Unlock()
	}()

	manuals := m.store.ListManualAIEndpoints(node.ID)
	params := map[string]any{}
	if len(manuals) > 0 {
		params["manual_endpoints"] = manuals
	}

	cmdCtx, cancel := context.WithTimeout(ctx, perNodeAIPollTimeout)
	defer cancel()

	resp, err := exec.ExecuteCommand(cmdCtx, node.ID, protocol.CommandRequest{
		Action: "ai_services_list",
		Params: params,
	})
	nowUnix := time.Now().Unix()

	if err != nil {
		m.history.recordNodePollFailed(node.ID, time.Unix(nowUnix, 0))
		m.mu.Lock()
		prev := m.snapshots[node.ID]
		if prev == nil {
			m.snapshots[node.ID] = &nodeAISnapshot{
				CollectedAt: nowUnix,
				Stale:       true,
				Error:       err.Error(),
			}
		} else {
			prev.Stale = true
			prev.Error = err.Error()
		}
		m.mu.Unlock()
		return
	}

	if resp == nil || !resp.OK {
		errMsg := "AI 服务采集失败"
		if resp != nil && strings.TrimSpace(resp.Error) != "" {
			errMsg = strings.TrimSpace(resp.Error)
		}
		m.history.recordNodePollFailed(node.ID, time.Unix(nowUnix, 0))
		m.mu.Lock()
		prev := m.snapshots[node.ID]
		if prev == nil {
			m.snapshots[node.ID] = &nodeAISnapshot{
				CollectedAt: nowUnix,
				Stale:       true,
				Error:       errMsg,
			}
		} else {
			prev.Stale = true
			prev.Error = errMsg
		}
		m.mu.Unlock()
		return
	}

	var snap protocol.AIServicesSnapshot
	if resp.Data != nil {
		if raw, ok := resp.Data["ai_snapshot"]; ok && raw != nil {
			if b, mErr := json.Marshal(raw); mErr == nil {
				_ = json.Unmarshal(b, &snap)
			}
		}
	}
	if snap.CollectedAtUnix == 0 {
		snap.CollectedAtUnix = nowUnix
	}
	for i := range snap.Services {
		snap.Services[i].NodeID = node.ID
		snap.Services[i].Hostname = node.Host.Hostname
	}
	// S5：先捕获 GPU 观测来源（新鲜轮询 vs 拓扑回退），再执行拓扑回退填充。
	// 回退观测必须以 NodeTopologyReport.CollectedAt 为时间戳入环，绝不重新打上
	// 当前时间戳（陈旧回退由诊断邻近窗口排除，不制造伪新鲜读数）。
	if len(snap.GPUs) > 0 {
		m.accelHistory.record(node.ID, snap.GPUs, nowUnix, false)
	} else if rep, ok := m.store.GetTopologyReport(node.ID); ok && len(rep.GPUMetrics) > 0 {
		snap.GPUs = append([]protocol.GPUDynamicMetric(nil), rep.GPUMetrics...)
		m.accelHistory.record(node.ID, rep.GPUMetrics, rep.CollectedAt, true)
	}

	m.mu.Lock()
	m.snapshots[node.ID] = &nodeAISnapshot{
		Snapshot:    snap,
		CollectedAt: snap.CollectedAtUnix,
		LastGoodAt:  nowUnix,
		Error:       "",
	}
	m.mu.Unlock()

	m.history.recordSnapshot(node.ID, snap.Services, time.Unix(nowUnix, 0))

	// S2：网关客户端归因摄取（观测去重 + 高水位回退），在快照落库后进行。
	m.mu.RLock()
	ipStats := m.ipStats
	m.mu.RUnlock()
	if ipStats != nil {
		ipStats.ingestGatewaySnapshots(node.ID, snap.Services, time.Unix(nowUnix, 0))
	}
}

func (m *AIMonitor) recordSingleNodeTrend(node NodeRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	nowUnix := time.Now().Unix()
	pt := m.computeNodeTrendPointLocked(node, nowUnix)
	if pt != nil {
		m.nodeTrends[node.ID] = appendTrendPoint(m.nodeTrends[node.ID], *pt, m.maxTrendPoints)
	}
}

// aiSnapshotStaleLocked 判断节点快照是否陈旧：从未成功采集、或最近一次成功采集超过
// 90 秒（约 6 个轮询周期）即视为陈旧。轮询失败后旧快照不得以新时间戳重复输出。
func aiSnapshotStaleLocked(snap *nodeAISnapshot, nowUnix int64) bool {
	if snap == nil || snap.Stale || snap.LastGoodAt == 0 {
		return true
	}
	return nowUnix-snap.LastGoodAt > 90
}

// NodeAIFresh 报告节点是否存在非陈旧的 AI 快照（最近一次成功采集在 90s 内）。
// S1 告警评估器用它在告警 tick 内判断数据新鲜度，不触发任何 Agent 命令。
func (m *AIMonitor) NodeAIFresh(nodeID string, nowUnix int64) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return !aiSnapshotStaleLocked(m.snapshots[nodeID], nowUnix)
}

func (m *AIMonitor) recordTrendsLocked(nodes []NodeRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()

	nowUnix := time.Now().Unix()
	var totalGPUs int
	var gpuUtilSum float64
	var vramUsedMB, vramTotalMB uint64
	var genToks, promptToks float64
	var reqRun, reqWait int
	var kvSum float64
	var kvCount int
	var activeServices, trainingJobs int
	var deepSumTTFT, deepCntTTFT float64
	var deepSumTPOT, deepCntTPOT float64
	var deepSumQueue, deepCntQueue float64
	var deepSumPrefixHit, deepCntPrefixHit float64
	var deepSumPrefill, deepCntPrefill float64
	var deepSumE2E, deepCntE2E float64
	var deepKVOffload, deepPreempt float64

	for _, n := range nodes {
		if n.Status != graph.StatusOnline {
			continue
		}
		pt := m.computeNodeTrendPointLocked(n, nowUnix)
		if pt != nil {
			m.nodeTrends[n.ID] = appendTrendPoint(m.nodeTrends[n.ID], *pt, m.maxTrendPoints)
		}

		gpus := m.effectiveNodeGPUsLocked(n)
		for _, g := range gpus {
			totalGPUs++
			gpuUtilSum += g.UtilGPU
			vramUsedMB += g.MemUsedMB
			vramTotalMB += g.MemTotalMB
		}
		if snap := m.snapshots[n.ID]; snap != nil && !aiSnapshotStaleLocked(snap, nowUnix) {
			for _, svc := range snap.Snapshot.Services {
				if svc.Role == "training" || svc.Engine == "training" {
					trainingJobs++
				} else if svc.Status == "healthy" || svc.Status == "running" {
					activeServices++
				}
				if svc.Metrics != nil {
					genToks += svc.Metrics.GenToksPerSec
					promptToks += svc.Metrics.PromptToksPerSec
					reqRun += svc.Metrics.RequestsRunning
					reqWait += svc.Metrics.RequestsWaiting
					if svc.Metrics.HasPrometheusMetrics {
						kvSum += svc.Metrics.KVCacheUsagePct
						kvCount++
					}
					// 加权均值：分子累计 avg*权重，分母累计权重；权重为计入该均值的
					// 当前窗口请求数（TTFTSampleCount/TPOTSampleCount 指针语义，P1-09a：
					// nil=旧 Agent 无计数回退 1 每服务等权；0=当前窗口 0 新增请求，
					// 权重 0 剔除出 active 加权均值，绝不回退 lifetime 均值）。
					// avg 本身是均值，绝不能只加一次分子而让分母按 sampleCount 膨胀。
					if svc.Metrics.AvgTTFTMs > 0 {
						w := aiLatencyWeightLocked(svc.Metrics.TTFTSampleCount)
						deepSumTTFT += svc.Metrics.AvgTTFTMs * w
						deepCntTTFT += w
					}
					if svc.Metrics.AvgTPOTMs > 0 {
						w := aiLatencyWeightLocked(svc.Metrics.TPOTSampleCount)
						deepSumTPOT += svc.Metrics.AvgTPOTMs * w
						deepCntTPOT += w
					}
					deepSumQueue += svc.Metrics.AvgQueueTimeMs
					deepCntQueue += boolCount(svc.Metrics.AvgQueueTimeMs > 0)
					deepSumPrefixHit += svc.Metrics.PrefixCacheHitRatePct
					deepCntPrefixHit += boolCount(svc.Metrics.PrefixCacheHitRatePct > 0)
					deepSumPrefill += svc.Metrics.AvgPrefillMs
					deepCntPrefill += boolCount(svc.Metrics.AvgPrefillMs > 0)
					deepSumE2E += svc.Metrics.AvgE2EMs
					deepCntE2E += boolCount(svc.Metrics.AvgE2EMs > 0)
					deepKVOffload += svc.Metrics.KVOffloadTokensTotal
					deepPreempt += svc.Metrics.PreemptionTotal
				}
			}
		}
	}

	clusterPt := protocol.AITrendPoint{
		TimestampUnix:         nowUnix,
		VRAMUsedMB:            vramUsedMB,
		VRAMTotalMB:           vramTotalMB,
		GenToksPerSec:         round1(genToks),
		PromptToksPerSec:      round1(promptToks),
		RequestsRunning:       reqRun,
		RequestsWaiting:       reqWait,
		ActiveServices:        activeServices,
		TrainingJobs:          trainingJobs,
		AvgTTFTMs:             avgOf(deepSumTTFT, deepCntTTFT),
		AvgTPOTMs:             avgOf(deepSumTPOT, deepCntTPOT),
		AvgPrefillMs:          avgOf(deepSumPrefill, deepCntPrefill),
		AvgE2EMs:              avgOf(deepSumE2E, deepCntE2E),
		AvgQueueTimeMs:        avgOf(deepSumQueue, deepCntQueue),
		PrefixCacheHitRatePct: avgOf(deepSumPrefixHit, deepCntPrefixHit),
		KVOffloadTokensTotal:  deepKVOffload,
		PreemptionTotal:       deepPreempt,
	}
	if totalGPUs > 0 {
		clusterPt.GPUUtilAvgPct = round1(gpuUtilSum / float64(totalGPUs))
	}
	if vramTotalMB > 0 {
		clusterPt.VRAMUtilPct = round1(float64(vramUsedMB) * 100.0 / float64(vramTotalMB))
	}
	if kvCount > 0 {
		clusterPt.KVCacheAvgPct = round1(kvSum / float64(kvCount))
	}
	m.clusterTrends = appendTrendPoint(m.clusterTrends, clusterPt, m.maxTrendPoints)
}

func (m *AIMonitor) computeNodeTrendPointLocked(n NodeRecord, nowUnix int64) *protocol.AITrendPoint {
	gpus := m.effectiveNodeGPUsLocked(n)
	snap := m.snapshots[n.ID]
	var services []protocol.AIServiceRecord
	if snap != nil && !aiSnapshotStaleLocked(snap, nowUnix) {
		services = snap.Snapshot.Services
	}
	if len(gpus) == 0 && len(services) == 0 {
		return nil
	}

	pt := protocol.AITrendPoint{TimestampUnix: nowUnix}
	var utilSum float64
	for _, g := range gpus {
		utilSum += g.UtilGPU
		pt.VRAMUsedMB += g.MemUsedMB
		pt.VRAMTotalMB += g.MemTotalMB
	}
	if len(gpus) > 0 {
		pt.GPUUtilAvgPct = round1(utilSum / float64(len(gpus)))
	}
	if pt.VRAMTotalMB > 0 {
		pt.VRAMUtilPct = round1(float64(pt.VRAMUsedMB) * 100.0 / float64(pt.VRAMTotalMB))
	}

	var kvSum float64
	var kvCount int
	var deepSumTTFT, deepCntTTFT float64
	var deepSumTPOT, deepCntTPOT float64
	var deepSumQueue, deepCntQueue float64
	var deepSumPrefixHit, deepCntPrefixHit float64
	var deepSumPrefill, deepCntPrefill float64
	var deepSumE2E, deepCntE2E float64
	var deepKVOffload, deepPreempt float64
	for _, svc := range services {
		if svc.Role == "training" || svc.Engine == "training" {
			pt.TrainingJobs++
		} else if svc.Status == "healthy" || svc.Status == "running" {
			pt.ActiveServices++
		}
		if svc.Metrics != nil {
			pt.GenToksPerSec += svc.Metrics.GenToksPerSec
			pt.PromptToksPerSec += svc.Metrics.PromptToksPerSec
			pt.RequestsRunning += svc.Metrics.RequestsRunning
			pt.RequestsWaiting += svc.Metrics.RequestsWaiting
			if svc.Metrics.HasPrometheusMetrics {
				kvSum += svc.Metrics.KVCacheUsagePct
				kvCount++
			}
			// 加权均值：分子累计 avg*权重，分母累计权重；权重为计入该均值的
			// 当前窗口请求数（指针语义见 aiLatencyWeightLocked，P1-09a）。
			if svc.Metrics.AvgTTFTMs > 0 {
				w := aiLatencyWeightLocked(svc.Metrics.TTFTSampleCount)
				deepSumTTFT += svc.Metrics.AvgTTFTMs * w
				deepCntTTFT += w
			}
			if svc.Metrics.AvgTPOTMs > 0 {
				w := aiLatencyWeightLocked(svc.Metrics.TPOTSampleCount)
				deepSumTPOT += svc.Metrics.AvgTPOTMs * w
				deepCntTPOT += w
			}
			deepSumQueue += svc.Metrics.AvgQueueTimeMs
			if svc.Metrics.AvgQueueTimeMs > 0 {
				deepCntQueue++
			}
			deepSumPrefixHit += svc.Metrics.PrefixCacheHitRatePct
			if svc.Metrics.PrefixCacheHitRatePct > 0 {
				deepCntPrefixHit++
			}
			deepSumPrefill += svc.Metrics.AvgPrefillMs
			if svc.Metrics.AvgPrefillMs > 0 {
				deepCntPrefill++
			}
			deepSumE2E += svc.Metrics.AvgE2EMs
			if svc.Metrics.AvgE2EMs > 0 {
				deepCntE2E++
			}
			deepKVOffload += svc.Metrics.KVOffloadTokensTotal
			deepPreempt += svc.Metrics.PreemptionTotal
		}
	}
	pt.GenToksPerSec = round1(pt.GenToksPerSec)
	pt.PromptToksPerSec = round1(pt.PromptToksPerSec)
	if kvCount > 0 {
		pt.KVCacheAvgPct = round1(kvSum / float64(kvCount))
	}
	pt.AvgTTFTMs = avgOf(deepSumTTFT, deepCntTTFT)
	pt.AvgTPOTMs = avgOf(deepSumTPOT, deepCntTPOT)
	pt.AvgPrefillMs = avgOf(deepSumPrefill, deepCntPrefill)
	pt.AvgE2EMs = avgOf(deepSumE2E, deepCntE2E)
	pt.AvgQueueTimeMs = avgOf(deepSumQueue, deepCntQueue)
	pt.PrefixCacheHitRatePct = avgOf(deepSumPrefixHit, deepCntPrefixHit)
	pt.KVOffloadTokensTotal = deepKVOffload
	pt.PreemptionTotal = deepPreempt
	return &pt
}

func (m *AIMonitor) effectiveNodeGPUsLocked(n NodeRecord) []protocol.GPUDynamicMetric {
	// Prefer freshly sampled AI snapshot GPUs (polled every 15s), fallback to latest topology report GPUMetrics.
	if snap := m.snapshots[n.ID]; snap != nil && len(snap.Snapshot.GPUs) > 0 {
		return snap.Snapshot.GPUs
	}
	if rep, ok := m.store.GetTopologyReport(n.ID); ok && len(rep.GPUMetrics) > 0 {
		return rep.GPUMetrics
	}
	return nil
}

// Overview builds the cluster-wide AI monitoring snapshot.
func (m *AIMonitor) Overview() AIOverviewResponse {
	nodes := m.store.ListNodes()
	manuals := maskManualEndpoints(m.store.ListManualAIEndpoints(""))

	m.mu.RLock()
	defer m.mu.RUnlock()

	resp := AIOverviewResponse{
		CollectedAtUnix: time.Now().Unix(),
		Services:        []protocol.AIServiceRecord{},
		Nodes:           []AINodeSummary{},
		Trends:          append([]protocol.AITrendPoint(nil), m.clusterTrends...),
		ManualEndpoints: manuals,
	}
	if resp.Trends == nil {
		resp.Trends = []protocol.AITrendPoint{}
	}

	var gpuUtilSum float64
	var kvSum float64
	var kvCount int
	seenModels := make(map[string]struct{})

	for _, n := range nodes {
		if n.Status == graph.StatusOnline {
			resp.Summary.OnlineNodes++
		}

		gpus := m.effectiveNodeGPUsLocked(n)
		snap := m.snapshots[n.ID]

		nodeSum := AINodeSummary{
			NodeID:   n.ID,
			Hostname: n.Host.Hostname,
			Status:   string(n.Status),
			GPUCount: len(gpus),
			GPUs:     append([]protocol.GPUDynamicMetric(nil), gpus...),
		}

		var nodeUtilSum float64
		for _, g := range gpus {
			nodeUtilSum += g.UtilGPU
			nodeSum.VRAMUsedMB += g.MemUsedMB
			nodeSum.VRAMTotalMB += g.MemTotalMB
			if n.Status == graph.StatusOnline {
				resp.Summary.TotalGPUs++
				gpuUtilSum += g.UtilGPU
				resp.Summary.VRAMUsedMB += g.MemUsedMB
				resp.Summary.VRAMTotalMB += g.MemTotalMB
			}
		}
		if len(gpus) > 0 {
			nodeSum.GPUUtilAvgPct = round1(nodeUtilSum / float64(len(gpus)))
		}

		if snap != nil {
			nodeSum.CollectedAtUnix = snap.CollectedAt
			nodeSum.Error = snap.Error
			nodeSum.GPUProcesses = append([]protocol.AIGPUProcess(nil), snap.Snapshot.GPUProcesses...)

			if n.Status == graph.StatusOnline {
				for _, svc := range snap.Snapshot.Services {
					svc.NodeID = n.ID
					svc.Hostname = n.Host.Hostname
					resp.Services = append(resp.Services, svc)
					if svc.Role == "training" || svc.Engine == "training" {
						nodeSum.TrainingCount++
						resp.Summary.TrainingJobs++
					} else {
						nodeSum.ServiceCount++
						resp.Summary.InferenceServices++
					}
					resp.Summary.TotalServices++
					switch svc.Status {
					case "healthy", "running":
						resp.Summary.HealthyServices++
					case "degraded", "error":
						resp.Summary.DegradedServices++
					}
					for _, mod := range svc.Models {
						if svc.Engine == "ollama" && !mod.Loaded {
							continue
						}
						key := svc.NodeID + "|" + svc.ID + "|" + mod.ID
						seenModels[key] = struct{}{}
					}
					if svc.Metrics != nil {
						resp.Summary.GenToksPerSec += svc.Metrics.GenToksPerSec
						resp.Summary.PromptToksPerSec += svc.Metrics.PromptToksPerSec
						resp.Summary.RequestsRunning += svc.Metrics.RequestsRunning
						resp.Summary.RequestsWaiting += svc.Metrics.RequestsWaiting
						if svc.Metrics.HasPrometheusMetrics {
							kvSum += svc.Metrics.KVCacheUsagePct
							kvCount++
						}
					}
				}
			}
		}

		if nodeSum.ServiceCount > 0 || nodeSum.TrainingCount > 0 {
			resp.Summary.NodesWithAI++
		}
		if nodeSum.GPUCount > 0 || nodeSum.ServiceCount > 0 || nodeSum.TrainingCount > 0 {
			resp.Nodes = append(resp.Nodes, nodeSum)
		}
	}

	resp.Summary.LoadedModels = len(seenModels)
	if resp.Summary.TotalGPUs > 0 {
		resp.Summary.GPUUtilAvgPct = round1(gpuUtilSum / float64(resp.Summary.TotalGPUs))
	}
	if resp.Summary.VRAMTotalMB > 0 {
		resp.Summary.VRAMUtilPct = round1(float64(resp.Summary.VRAMUsedMB) * 100.0 / float64(resp.Summary.VRAMTotalMB))
	}
	resp.Summary.GenToksPerSec = round1(resp.Summary.GenToksPerSec)
	resp.Summary.PromptToksPerSec = round1(resp.Summary.PromptToksPerSec)
	if kvCount > 0 {
		resp.Summary.KVCacheAvgPct = round1(kvSum / float64(kvCount))
	}

	sortAIServices(resp.Services)
	sort.Slice(resp.Nodes, func(i, j int) bool {
		ai := resp.Nodes[i].ServiceCount + resp.Nodes[i].TrainingCount
		aj := resp.Nodes[j].ServiceCount + resp.Nodes[j].TrainingCount
		if ai != aj {
			return ai > aj
		}
		if resp.Nodes[i].GPUCount != resp.Nodes[j].GPUCount {
			return resp.Nodes[i].GPUCount > resp.Nodes[j].GPUCount
		}
		return resp.Nodes[i].Hostname < resp.Nodes[j].Hostname
	})
	return resp
}

// NodeDetail builds the per-node AI services & trend response.
func (m *AIMonitor) NodeDetail(node NodeRecord) AINodeDetailResponse {
	manuals := maskManualEndpoints(m.store.ListManualAIEndpoints(node.ID))

	m.mu.RLock()
	defer m.mu.RUnlock()

	gpus := m.effectiveNodeGPUsLocked(node)
	snap := m.snapshots[node.ID]
	trends := append([]protocol.AITrendPoint(nil), m.nodeTrends[node.ID]...)
	if trends == nil {
		trends = []protocol.AITrendPoint{}
	}

	resp := AINodeDetailResponse{
		NodeID:          node.ID,
		Hostname:        node.Host.Hostname,
		Status:          string(node.Status),
		CollectedAtUnix: time.Now().Unix(),
		Services:        []protocol.AIServiceRecord{},
		GPUs:            append([]protocol.GPUDynamicMetric(nil), gpus...),
		Trends:          trends,
		ManualEndpoints: manuals,
	}

	if node.Status == graph.StatusOnline {
		resp.Summary.OnlineNodes = 1
	}

	var gpuUtilSum float64
	for _, g := range gpus {
		resp.Summary.TotalGPUs++
		gpuUtilSum += g.UtilGPU
		resp.Summary.VRAMUsedMB += g.MemUsedMB
		resp.Summary.VRAMTotalMB += g.MemTotalMB
	}
	if resp.Summary.TotalGPUs > 0 {
		resp.Summary.GPUUtilAvgPct = round1(gpuUtilSum / float64(resp.Summary.TotalGPUs))
	}
	if resp.Summary.VRAMTotalMB > 0 {
		resp.Summary.VRAMUtilPct = round1(float64(resp.Summary.VRAMUsedMB) * 100.0 / float64(resp.Summary.VRAMTotalMB))
	}

	var kvSum float64
	var kvCount int
	seenModels := make(map[string]struct{})
	if snap != nil {
		resp.CollectedAtUnix = snap.CollectedAt
		resp.Error = snap.Error
		resp.GPUProcesses = append([]protocol.AIGPUProcess(nil), snap.Snapshot.GPUProcesses...)
		for _, svc := range snap.Snapshot.Services {
			svc.NodeID = node.ID
			svc.Hostname = node.Host.Hostname
			resp.Services = append(resp.Services, svc)
			resp.Summary.TotalServices++
			if svc.Role == "training" || svc.Engine == "training" {
				resp.Summary.TrainingJobs++
			} else {
				resp.Summary.InferenceServices++
			}
			switch svc.Status {
			case "healthy", "running":
				resp.Summary.HealthyServices++
			case "degraded", "error":
				resp.Summary.DegradedServices++
			}
			for _, mod := range svc.Models {
				if svc.Engine == "ollama" && !mod.Loaded {
					continue
				}
				seenModels[svc.ID+"|"+mod.ID] = struct{}{}
			}
			if svc.Metrics != nil {
				resp.Summary.GenToksPerSec += svc.Metrics.GenToksPerSec
				resp.Summary.PromptToksPerSec += svc.Metrics.PromptToksPerSec
				resp.Summary.RequestsRunning += svc.Metrics.RequestsRunning
				resp.Summary.RequestsWaiting += svc.Metrics.RequestsWaiting
				if svc.Metrics.HasPrometheusMetrics {
					kvSum += svc.Metrics.KVCacheUsagePct
					kvCount++
				}
			}
		}
	}
	resp.Summary.LoadedModels = len(seenModels)
	if resp.Summary.TotalServices > 0 {
		resp.Summary.NodesWithAI = 1
	}
	resp.Summary.GenToksPerSec = round1(resp.Summary.GenToksPerSec)
	resp.Summary.PromptToksPerSec = round1(resp.Summary.PromptToksPerSec)
	if kvCount > 0 {
		resp.Summary.KVCacheAvgPct = round1(kvSum / float64(kvCount))
	}
	sortAIServices(resp.Services)
	return resp
}

// NodeAIPresence reports whether any AI services, manual AI endpoints, or active GPU compute
// processes are currently known for the given node, alongside the service count and whether
// at least one AI monitor snapshot has been recorded.
func (m *AIMonitor) NodeAIPresence(nodeID string) (hasAI bool, serviceCount int, snapshotReady bool) {
	manuals := m.store.ListManualAIEndpoints(nodeID)

	m.mu.RLock()
	snap := m.snapshots[nodeID]
	var hasGPUProcs bool
	if snap != nil {
		snapshotReady = true
		serviceCount = len(snap.Snapshot.Services)
		hasGPUProcs = len(snap.Snapshot.GPUProcesses) > 0
	}
	m.mu.RUnlock()

	hasAI = serviceCount > 0 || len(manuals) > 0 || hasGPUProcs
	return hasAI, serviceCount, snapshotReady
}

func maskManualEndpoints(in []protocol.ManualAIEndpoint) []protocol.ManualAIEndpoint {
	out := make([]protocol.ManualAIEndpoint, 0, len(in))
	for _, ep := range in {
		ep.HasKey = ep.APIKey != "" || ep.HasKey
		ep.APIKey = ""
		out = append(out, ep)
	}
	return out
}

func appendTrendPoint(buf []protocol.AITrendPoint, pt protocol.AITrendPoint, maxLen int) []protocol.AITrendPoint {
	buf = append(buf, pt)
	if maxLen > 0 && len(buf) > maxLen {
		buf = append([]protocol.AITrendPoint(nil), buf[len(buf)-maxLen:]...)
	}
	return buf
}

func sortAIServices(svcs []protocol.AIServiceRecord) {
	roleRank := func(r string) int {
		switch r {
		case "router":
			return 0
		case "inference":
			return 1
		case "prefill":
			return 2
		case "decode":
			return 3
		case "training":
			return 4
		default:
			return 5
		}
	}
	sort.Slice(svcs, func(i, j int) bool {
		ri, rj := roleRank(svcs[i].Role), roleRank(svcs[j].Role)
		if ri != rj {
			return ri < rj
		}
		if svcs[i].Hostname != svcs[j].Hostname {
			return svcs[i].Hostname < svcs[j].Hostname
		}
		if svcs[i].Port != svcs[j].Port {
			return svcs[i].Port < svcs[j].Port
		}
		return svcs[i].Name < svcs[j].Name
	})
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

// avgOf returns sum/count rounded to 1 decimal, or 0 when no samples reported the metric.
func avgOf(sum, count float64) float64 {
	if count <= 0 {
		return 0
	}
	return round1(sum / count)
}

// aiLatencyWeightLocked 返回一次服务快照在某项延迟均值上的权重（P1-09a 指针语义）：
//   - nil（旧 Agent 未上报计数）：回退 1（每服务等权），避免无计数服务把整个集群均值拉偏；
//   - 0（当前窗口 0 新增请求，idle 服务）：权重 0，剔除出 active 加权均值——绝不回退
//     lifetime 均值（Agent 在 idle 时仍上报 lifetime Avg*，但其窗口计数为 0，语义由此区分）；
//   - n>0：权重为该均值覆盖的当前窗口请求数。
//
// 调用方仅在 avg>0 时使用；w==0 时分子分母均不加，等价于该服务不参与本窗口均值。
func aiLatencyWeightLocked(sampleCount *int) float64 {
	if sampleCount == nil {
		return 1
	}
	if *sampleCount <= 0 {
		return 0
	}
	return float64(*sampleCount)
}

func boolCount(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// validateManualEndpoint validates user-supplied custom AI endpoint parameters.
func validateManualEndpoint(ep protocol.ManualAIEndpoint) error {
	if strings.TrimSpace(ep.NodeID) == "" {
		return fmt.Errorf("请选择所属节点")
	}
	if strings.TrimSpace(ep.Name) == "" {
		return fmt.Errorf("请填写服务名称")
	}
	u := strings.TrimSpace(ep.URL)
	if u == "" || (!strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://")) {
		return fmt.Errorf("服务地址必须以 http:// 或 https:// 开头")
	}
	return nil
}

func (s *Server) handleAIOverview(w http.ResponseWriter, r *http.Request) {
	refresh := r.URL.Query().Get("refresh")
	if refresh == "1" || strings.EqualFold(refresh, "true") {
		s.aiMonitor.RefreshAll(r.Context())
	} else {
		// If cache is completely empty on first page open, populate once immediately.
		s.aiMonitor.mu.RLock()
		empty := len(s.aiMonitor.snapshots) == 0 && len(s.aiMonitor.clusterTrends) == 0
		s.aiMonitor.mu.RUnlock()
		if empty {
			s.aiMonitor.RefreshAll(r.Context())
		}
	}
	writeJSON(w, http.StatusOK, s.aiMonitor.Overview())
}

func (s *Server) handleNodeAI(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("id")
	node, ok := s.store.GetNode(nodeID)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	refresh := r.URL.Query().Get("refresh")
	if refresh == "1" || strings.EqualFold(refresh, "true") {
		s.aiMonitor.PollNode(r.Context(), nodeID)
	} else {
		s.aiMonitor.mu.RLock()
		_, hasSnap := s.aiMonitor.snapshots[nodeID]
		s.aiMonitor.mu.RUnlock()
		if !hasSnap && node.Status == graph.StatusOnline {
			s.aiMonitor.PollNode(r.Context(), nodeID)
		}
	}
	writeJSON(w, http.StatusOK, s.aiMonitor.NodeDetail(*node))
}

func (s *Server) handleListManualAIEndpoints(w http.ResponseWriter, r *http.Request) {
	nodeID := strings.TrimSpace(r.URL.Query().Get("node_id"))
	eps := maskManualEndpoints(s.store.ListManualAIEndpoints(nodeID))
	writeJSON(w, http.StatusOK, map[string]any{
		"endpoints": eps,
	})
}

func (s *Server) handleUpsertManualAIEndpoint(w http.ResponseWriter, r *http.Request) {
	var ep protocol.ManualAIEndpoint
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&ep); err != nil {
		writeJSONError(w, http.StatusBadRequest, "端点配置格式无效")
		return
	}
	ep.NodeID = strings.TrimSpace(ep.NodeID)
	ep.Name = strings.TrimSpace(ep.Name)
	ep.Engine = strings.TrimSpace(ep.Engine)
	ep.URL = strings.TrimRight(strings.TrimSpace(ep.URL), "/")
	if ep.Engine == "" {
		ep.Engine = "openai"
	}
	if err := validateManualEndpoint(ep); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, ok := s.store.GetNode(ep.NodeID); !ok {
		writeJSONError(w, http.StatusNotFound, "所属节点不存在")
		return
	}
	saved, err := s.store.UpsertManualAIEndpoint(ep)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("保存端点失败: %v", err))
		return
	}

	// Probe the target node synchronously (bounded) so newly registered endpoint appears right away.
	probeCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	s.aiMonitor.PollNode(probeCtx, saved.NodeID)

	masked := saved
	masked.HasKey = saved.APIKey != ""
	masked.APIKey = ""
	writeJSON(w, http.StatusOK, map[string]any{
		"endpoint": masked,
	})
}

func (s *Server) handleDeleteManualAIEndpoint(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少端点 ID")
		return
	}
	existing, exists := s.store.GetManualAIEndpoint(id)
	if !exists {
		writeJSONError(w, http.StatusNotFound, "未找到指定的 AI 端点")
		return
	}
	if err := s.store.DeleteManualAIEndpoint(id); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if existing.NodeID != "" {
		go func(nodeID string) {
			bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			s.aiMonitor.PollNode(bgCtx, nodeID)
		}(existing.NodeID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}
