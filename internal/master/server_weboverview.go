package master

// Web 服务全集群总览聚合路由（GET /api/v1/webservices/overview）。
// 契约类型 WebOverview* 冻结于 weboverview_types.go（只引用不修改）。
//
// 安全红线：
//   - 严禁把 WebSvcTargetConfig（含 Password/APIKey/Username 原文）或
//     WebSvcMetric.RawDetails 序列化进任何响应；服务行逐字段映射自
//     protocol.WebSvcMetric（无凭据字段），RawDetails 有意不携带；
//   - 节点级 Error 必须经 s.redactErr(nodeID, err) 脱敏后方可写入
//     WebOverviewNode.Error；
//   - ConfiguredTargets 仅计数，绝不带出任何凭据。

import (
	"context"
	"net/http"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const (
	// webOverviewCacheTTL 总览短 TTL 缓存默认时长：高频轮询场景下避免每次
	// 请求都向全集群并发下发采集指令。
	webOverviewCacheTTL = 10 * time.Second
	// webOverviewNodeTimeout 单个在线节点的采集超时（每节点独立 context）。
	webOverviewNodeTimeout = 10 * time.Second
	// webOverviewFanoutLimit 并发扇出上限：限制单次总览聚合对在线节点
	// 的并发下发数量，防止大集群打爆 executor。
	webOverviewFanoutLimit = 6
)

// ─────────────────────────── Server 状态字段 ───────────────────────────
// 总览聚合状态内聚于 Server 实例字段 webOverview（server.go），
// 由 NewServer 初始化为 &webOverviewState{ttl: webOverviewCacheTTL}；
// 多实例间天然隔离，无需全局注册表。

// webOverviewState 单 Server 的总览聚合状态（缓存 + 单飞 + 可注入 TTL）。
// mu 保护全部字段读写；inFlightCh 广播当前采集代际的完成信号。
type webOverviewState struct {
	mu         sync.Mutex
	cache      *WebOverviewResponse
	cachedAt   time.Time // cache 的采集时刻；零值表示无缓存
	ttl        time.Duration
	gen        uint64        // 采集代际计数：每启动一次新采集 +1
	inFlightCh chan struct{} // 当前代际的完成信号（关闭即完成）；nil 表示无进行中采集
}

// webOverviewState 访问器返回本 Server 的总览聚合状态（字段名 webOverview
// 与类型名同名，Go 不允许字段与方法重名，故访问器命名为 webOverviewState）。
// 正常路径（NewServer 构造）下字段已在构造期一次性初始化，此后只读不写、
// 天然并发安全；nil 兜底仅在零值构造 *Server 的异常/单测路径生效：每次新建
// 独立实例（该路径本就无初始化机会，缓存命中语义退化为不缓存，不影响正常路径行为）。
func (s *Server) webOverviewState() *webOverviewState {
	if s.webOverview == nil {
		return &webOverviewState{ttl: webOverviewCacheTTL}
	}
	return s.webOverview
}

// SetWebOverviewCacheTTLForTest 仅供单测注入缩短缓存 TTL（仿 SetPerfCacheTTLForTest）。
func (s *Server) SetWebOverviewCacheTTLForTest(d time.Duration) {
	s.SetWebOverviewCacheTTL(d)
}

// SetWebOverviewCacheTTL updates the Web overview short-TTL cache duration dynamically.
func (s *Server) SetWebOverviewCacheTTL(d time.Duration) {
	st := s.webOverviewState()
	st.mu.Lock()
	st.ttl = d
	st.mu.Unlock()
}

// RegisterWebOverviewRoutes 注册全集群 Web 服务总览路由（导出方法）。
// 默认已由 Server.registerRoutes（server.go）挂载到主 mux，Master 正常
// 启动无需再手动调用；导出保留仅为外部测试包可另建专用 mux 做端到端测试。
// 挂载的是 PAT 作用域包装版（受限令牌按节点过滤 Nodes/Services 并重算 Summary）。
func (s *Server) RegisterWebOverviewRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/webservices/overview", s.handleWebServicesOverviewScoped)
}

// handleWebServicesOverview 聚合全集群 Web 服务总览：
// 短 TTL 缓存（默认 10s，?refresh=1/?refresh=true 强制穿透）+ 单飞防重入
// （并发请求等待并复用进行中的采集结果，不重复下发全集群指令）。
// Nodes/Services 始终初始化非 nil（绝不 JSON null）。
func (s *Server) handleWebServicesOverview(w http.ResponseWriter, r *http.Request) {
	refresh := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true"
	st := s.webOverviewState()

	// ── 锁内判定：缓存命中 / 复用进行中采集 / 启动新采集 ──
	st.mu.Lock()
	now := time.Now()
	ttl := st.ttl
	if !refresh && st.cache != nil && now.Sub(st.cachedAt) < ttl {
		resp := st.cache
		st.mu.Unlock()
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if st.inFlightCh != nil {
		ch, gen := st.inFlightCh, st.gen
		st.mu.Unlock()
		select {
		case <-ch:
			st.mu.Lock()
			// 采集已完成：若本代结果仍新鲜则复用；过期（罕见：慢采集+短 TTL）
			// 或已被新代替代则递归重走判定（递归深度受 TTL 与采集耗时约束）。
			if !refresh && st.cache != nil && st.gen == gen && now.Sub(st.cachedAt) < ttl {
				resp := st.cache
				st.mu.Unlock()
				writeJSON(w, http.StatusOK, resp)
				return
			}
			st.mu.Unlock()
			s.handleWebServicesOverview(w, r)
			return
		case <-r.Context().Done():
			writeJSONError(w, http.StatusServiceUnavailable, "请求已取消，总览聚合仍在后台进行，请稍后重试")
			return
		}
	}
	st.gen++
	ch := make(chan struct{})
	st.inFlightCh = ch
	st.mu.Unlock()

	resp := s.collectWebOverview(r.Context())

	st.mu.Lock()
	if resp != nil {
		st.cache = resp
		st.cachedAt = time.Now()
	}
	st.inFlightCh = nil
	close(ch)
	st.mu.Unlock()

	if resp == nil {
		writeJSONError(w, http.StatusInternalServerError, "Web 服务总览聚合失败，请稍后重试")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// webOverviewNodeResult 单节点采集中间产物（内部类型，不直接对外序列化）。
type webOverviewNodeResult struct {
	nodeID   string
	hostname string
	status   string
	metrics  []protocol.WebSvcMetric
	execErr  error
}

// webOverviewAgentError 包装 Agent 响应级失败（resp.OK==false）。
type webOverviewAgentError struct{ msg string }

func (e *webOverviewAgentError) Error() string { return e.msg }

// collectWebOverview 遍历 s.store.ListNodes()，对「在线且有会话」的节点
// 以有限信号量（上限 webOverviewFanoutLimit）+ 每节点独立 10s 超时并发
// 下发 ActionWebSvcMetrics，汇总为 WebOverviewResponse。单节点失败不
// 阻塞其他节点（错误仅记入该节点行，经 redactErr 脱敏后对外）。
func (s *Server) collectWebOverview(ctx context.Context) *WebOverviewResponse {
	nodes := s.store.ListNodes()

	nodeResults := make([]webOverviewNodeResult, len(nodes))
	// 信号量通道：容量即并发上限，获取令牌后才能派发该节点。
	sem := make(chan struct{}, webOverviewFanoutLimit)
	var wg sync.WaitGroup

	for i, node := range nodes {
		nodeResults[i] = webOverviewNodeResult{
			nodeID:   node.ID,
			hostname: node.Host.Hostname,
			status:   string(node.Status),
		}

		// 仅「在线且有会话」的节点下发采集；离线/无会话节点跳过（Error 留空）。
		if node.Status != graph.StatusOnline || !s.executor.HasSession(node.ID) {
			continue
		}
		wg.Add(1)
		go func(idx int, nodeID string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			// 每节点独立 10s 超时（独立 context，不阻塞其他节点）。
			nodeCtx, cancel := context.WithTimeout(ctx, webOverviewNodeTimeout)
			defer cancel()

			// 注：下发 targets 参数需注入真实凭据（仅注入给 Agent，Master 不回显）。
			targets := s.wsTargets.enabledByNode(nodeID)
			resp, err := s.executor.ExecuteCommand(nodeCtx, nodeID, protocol.CommandRequest{
				Action: protocol.ActionWebSvcMetrics,
				Params: map[string]any{"targets": targets},
			})
			switch {
			case err != nil:
				nodeResults[idx].execErr = err
			case !resp.OK:
				nodeResults[idx].execErr = &webOverviewAgentError{msg: resp.Error}
			default:
				nodeResults[idx].metrics = decodeAgentSlice[protocol.WebSvcMetric](resp.Data, "metrics")
			}
		}(i, node.ID)
	}
	wg.Wait()

	// ── 汇总（Nodes/Services 恒为初始化后的切片，绝不 JSON null）──
	nodeOut := make([]WebOverviewNode, 0, len(nodeResults))
	svcOut := make([]WebOverviewService, 0)
	sum := WebOverviewSummary{TotalNodes: len(nodes)}

	now := time.Now().Unix()
	for _, nr := range nodeResults {
		nn := WebOverviewNode{
			NodeID:          nr.nodeID,
			Hostname:        nr.hostname,
			Status:          nr.status,
			CollectedAtUnix: now,
			ServiceCount:    len(nr.metrics),
		}
		if nr.execErr != nil {
			// 红线：节点错误必须经 s.redactErr 脱敏后方可写入响应。
			nn.Error = s.redactErr(nr.nodeID, nr.execErr)
		}
		for _, m := range nr.metrics {
			nn.HealthyCount += boolInt(m.Status == "healthy")
			sum.TotalServices++
			if m.Status == "healthy" {
				sum.HealthyServices++
				// TotalQPS 口径（见类型注释）：仅全部健康服务的 requests_per_sec 之和。
				sum.TotalQPS += m.RequestsPerSec
			} else {
				sum.UnhealthyServices++
			}
			// TotalActiveConns：全部服务累加。
			sum.TotalActiveConns += m.ActiveConns
			// 服务行逐字段映射：绝不携带 RawDetails/任何凭据字段。
			svcOut = append(svcOut, WebOverviewService{
				NodeID:          nr.nodeID,
				Hostname:        nr.hostname,
				NodeStatus:      nr.status,
				ID:              m.ID,
				Kind:            m.Kind,
				Name:            m.Name,
				Status:          m.Status,
				StatusSource:    m.StatusSource,
				CollectedAtUnix: m.CollectedAtUnix,
				RequestsPerSec:  m.RequestsPerSec,
				ActiveConns:     m.ActiveConns,
				RSSBytes:        m.RSSBytes,
				Threads:         m.Threads,
				OpenFds:         m.OpenFds,
			})
		}
		nodeOut = append(nodeOut, nn)
	}

	// ConfiguredTargets 口径：累计 wsTargets.listByNode(node.ID) 长度——
	// 仅计数，绝不将 Password/APIKey/Username 带出。
	for _, node := range nodes {
		sum.ConfiguredTargets += len(s.wsTargets.listByNode(node.ID))
	}
	// OnlineNodes：按「Status==online 且有会话」口径统计。
	for _, node := range nodes {
		if node.Status == graph.StatusOnline && s.executor.HasSession(node.ID) {
			sum.OnlineNodes++
		}
	}

	return &WebOverviewResponse{
		CollectedAtUnix: now,
		Summary:         sum,
		Nodes:           nodeOut,
		Services:        svcOut,
	}
}

// boolInt 将布尔转为 0/1（避免为单个计数引入 strconv）。
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
