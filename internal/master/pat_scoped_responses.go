package master

// WP-01 · PAT 作用域响应过滤：聚合/告警/AI/历史类接口按令牌 node_ids/分组收窄。
//
// 语义（与 token_policy.go 冻结语义一致）：
//   - 受限令牌（policy != nil）：列表类响应按 scopeNodeAllowed 过滤（node_ids 命中
//     或节点实时分组命中）；单对象类接口越权节点 403；无节点归属的集群级聚合
//     （如 AI 趋势环）对受限令牌输出空序列。
//   - 无限制令牌（policy == nil）与 Cookie 会话：行为不变。

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// ---------------- 告警事件 ----------------

// filterAlertEventsByScope 按 PAT 作用域过滤告警事件并基于过滤结果重算 firing 计数。
func filterAlertEventsByScope(s *Server, events []AlertEvent, scope tokenPolicyScope) ([]AlertEvent, int) {
	kept := make([]AlertEvent, 0, len(events))
	firing := 0
	for _, e := range events {
		if !scopeNodeAllowed(s, e.NodeID, scope) {
			continue
		}
		kept = append(kept, e)
		if e.Status == AlertStatusFiring {
			firing++
		}
	}
	return kept, firing
}

// alertEventByID 在告警事件全集里按 id 查找（ack 前做作用域预检，避免越权 ack）。
func alertEventByID(st *AlertStore, id string) (AlertEvent, bool) {
	events, _ := st.ListEvents("")
	for _, e := range events {
		if e.ID == id {
			return e, true
		}
	}
	return AlertEvent{}, false
}

// ---------------- AI 历史（GET /api/v1/ai/history 作用域包装） ----------------

// aiHistoryScopedParams 复刻 handleAIHistory 的 range/step 解析（默认 1h、~180 点），
// 供受限令牌逐节点查询后合并。非法 range 返回 ok=false（调用方回 400，与原生语义一致）。
func aiHistoryScopedParams(r *http.Request) (from, to, step int64, rangeStr string, ok bool) {
	rangeStr = strings.TrimSpace(r.URL.Query().Get("range"))
	if rangeStr == "" {
		rangeStr = "1h"
	}
	rangeSec, ok := aiHistoryRanges[rangeStr]
	if !ok {
		return 0, 0, 0, rangeStr, false
	}
	step = 0
	if v := strings.TrimSpace(r.URL.Query().Get("step")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, 0, rangeStr, false
		}
		step = n
	}
	if step == 0 {
		step = rangeSec / 180
		switch {
		case step < 15:
			step = 15
		case step < 60:
			step = 60
		case step < 300:
			step = 300
		case step < 900:
			step = 900
		default:
			step = 3600
		}
	}
	if step > rangeSec {
		step = rangeSec
	}
	// P1-02/P2-01（R5-E P2 统一口径）：与 handleAIHistory 同公式的分辨率校验——
	// 步长不得细于 ceil(range/(maxPoints-1))（queryAIHistory 输出
	// floor(range/step)+1 个点、含两端，由此保证点数 ≤ maxPoints）。旧式
	// ceil(range/maxPoints) 在 maxPoints 整除 range 时（如 7d：604800/2016=300）
	// 会产生 maxPoints+1=2017 个点。
	if minStep := (rangeSec + aiHistoryMaxPoints - 2) / (aiHistoryMaxPoints - 1); step < minStep {
		step = minStep
	}
	to = time.Now().Unix()
	from = to - rangeSec
	return from, to, step, rangeStr, true
}

// mergeAIHistoryPoints 把多个节点的聚合点按时间戳合并（P2-03，R8-B）：
//   - 计数求和（SampleCount/ValidSamples/PreemptTotal）；
//   - 延迟类均值按有效样本数加权重算——queryAIHistory 输出的 Avg* 已是
//     round1(Avg/valid) 舍入值，直接按总样本数再平均会引入二次舍入误差且
//     分母口径（valid vs total）不一致：此处以 Avg*×各自 valid 还原加权和，
//     统一除以合计 valid，与原生 queryAIHistory 的 valid 分母口径对齐；
//   - 吞吐/并发类（GenToksPerSec/PromptToksSec/RunAvg/WaitAvg）原生分母是
//     总样本数，按各自 SampleCount 加权还原求和后除以合计样本数；
//   - MaxTTFT 取最大；
//   - Gap 仅在"该时间戳所有来源序列都无有效样本"时置位（任一序列有数据即
//     非 gap——与原生 queryAIHistory 的 gaps>0 && valid==0 语义一致，避免
//     多节点场景下个别节点缺数就把整个合并点标成缺失）。
func mergeAIHistoryPoints(groups [][]aiHistoryPoint) []aiHistoryPoint {
	type acc struct {
		ts                         int64
		samples, valid             int
		latWeight                  float64
		ttftSum, tpotSum, e2eSum   float64
		prefillSum, qtimeSum       float64
		kvSum, prefixSum           float64
		maxTTFT                    float64
		genW, promptW, runW, waitW float64
		genSum, promptSum          float64
		runSum, waitSum            float64
		preempt                    float64
		gwValid                    int
		gwReq, gwErr               float64
	}
	byTS := make(map[int64]*acc)
	order := make([]int64, 0)
	for _, group := range groups {
		for _, p := range group {
			a, ok := byTS[p.TimestampUnix]
			if !ok {
				a = &acc{ts: p.TimestampUnix}
				byTS[p.TimestampUnix] = a
				order = append(order, p.TimestampUnix)
			}
			a.samples += p.SampleCount
			a.valid += p.ValidSamples
			vw := float64(p.ValidSamples)
			a.latWeight += vw
			a.ttftSum += p.AvgTTFTMs * vw
			a.tpotSum += p.AvgTPOTMs * vw
			a.e2eSum += p.AvgE2EMs * vw
			a.prefillSum += p.AvgPrefillMs * vw
			a.qtimeSum += p.AvgQueueMs * vw
			a.kvSum += p.KVCachePct * vw
			a.prefixSum += p.PrefixHitPct * vw
			sw := float64(p.SampleCount)
			a.genW += sw
			a.promptW += sw
			a.runW += sw
			a.waitW += sw
			a.genSum += p.GenToksPerSec * sw
			a.promptSum += p.PromptToksSec * sw
			a.runSum += p.RunAvg * sw
			a.waitSum += p.WaitAvg * sw
			if p.MaxTTFTMs > a.maxTTFT {
				a.maxTTFT = p.MaxTTFTMs
			}
			a.preempt += p.PreemptTotal
			a.gwValid += p.GatewayValidSamples
			a.gwReq += p.RequestsDelta
			a.gwErr += p.RequestErrorsDelta
		}
	}
	out := make([]aiHistoryPoint, 0, len(order))
	for _, ts := range order {
		a := byTS[ts]
		latAvg := func(sum float64) float64 {
			if a.latWeight <= 0 {
				return 0
			}
			return sum / a.latWeight
		}
		sampleAvg := func(sum, w float64) float64 {
			if w <= 0 {
				return 0
			}
			return sum / w
		}
		coverage := 0.0
		if a.samples > 0 {
			coverage = float64(a.valid) / float64(a.samples) * 100
		}
		out = append(out, aiHistoryPoint{
			TimestampUnix:       ts,
			SampleCount:         a.samples,
			ValidSamples:        a.valid,
			CoveragePct:         coverage,
			Gap:                 a.samples > 0 && a.valid == 0,
			AvgTTFTMs:           latAvg(a.ttftSum),
			MaxTTFTMs:           a.maxTTFT,
			AvgTPOTMs:           latAvg(a.tpotSum),
			AvgE2EMs:            latAvg(a.e2eSum),
			AvgPrefillMs:        latAvg(a.prefillSum),
			AvgQueueMs:          latAvg(a.qtimeSum),
			GenToksPerSec:       sampleAvg(a.genSum, a.genW),
			PromptToksSec:       sampleAvg(a.promptSum, a.promptW),
			RunAvg:              sampleAvg(a.runSum, a.runW),
			WaitAvg:             sampleAvg(a.waitSum, a.waitW),
			KVCachePct:          latAvg(a.kvSum),
			PrefixHitPct:        latAvg(a.prefixSum),
			PreemptTotal:        a.preempt,
			GatewayValidSamples: a.gwValid,
			RequestsDelta:       a.gwReq,
			RequestErrorsDelta:  a.gwErr,
			ErrorRatePct:        aiGatewayRatePtr(a.gwReq, a.gwErr),
		})
	}
	return out
}

// aiGatewayRatePtr 按窗口加权错误率构造可选输出：分母（请求增量和）为零时
// 返回 nil（缺省），真实零错误率保留 0 值指针。绝不平均各服务/桶的百分比。
func aiGatewayRatePtr(req, errs float64) *float64 {
	if req <= 0 {
		return nil
	}
	rate := round1(errs * 100 / req)
	return &rate
}

// handleAIHistoryScoped 是 GET /api/v1/ai/history 的作用域包装：
// 受限令牌指定 node_id 时校验作用域（越权 403）；未指定时仅聚合作用域内节点
// （逐节点查询后按时间戳加权合并），杜绝跨节点越权历史泄露。
func (s *Server) handleAIHistoryScoped(w http.ResponseWriter, r *http.Request) {
	scope := requestPATScope(r)
	if !scope.active() {
		s.handleAIHistory(w, r)
		return
	}
	nodeID := strings.TrimSpace(r.URL.Query().Get("node_id"))
	serviceID := strings.TrimSpace(r.URL.Query().Get("service_id"))
	from, to, step, rangeStr, ok := aiHistoryScopedParams(r)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "不支持的 range 或 step")
		return
	}
	if nodeID != "" {
		if !scopeNodeAllowed(s, nodeID, scope) {
			writeJSONError(w, http.StatusForbidden, "令牌权限策略不包含该节点")
			return
		}
		s.handleAIHistory(w, r)
		return
	}
	nodes := scope.filterNodes(s.store.ListNodes())
	groups := make([][]aiHistoryPoint, 0, len(nodes))
	for _, n := range nodes {
		groups = append(groups, s.aiMonitor.history.queryAIHistory(n.ID, serviceID, from, to, step))
	}
	pts := mergeAIHistoryPoints(groups)
	out := make([]aiHistoryPointResponse, 0, len(pts))
	for _, p := range pts {
		out = append(out, aiHistoryPointResponse{
			TimestampUnix:       p.TimestampUnix,
			SampleCount:         p.SampleCount,
			ValidSamples:        p.ValidSamples,
			CoveragePct:         p.CoveragePct,
			Gap:                 p.Gap,
			AvgTTFTMs:           p.AvgTTFTMs,
			MaxTTFTMs:           p.MaxTTFTMs,
			AvgTPOTMs:           p.AvgTPOTMs,
			AvgE2EMs:            p.AvgE2EMs,
			AvgPrefillMs:        p.AvgPrefillMs,
			AvgQueueMs:          p.AvgQueueMs,
			GenToksPerSec:       p.GenToksPerSec,
			PromptToksSec:       p.PromptToksSec,
			RunAvg:              p.RunAvg,
			WaitAvg:             p.WaitAvg,
			KVCachePct:          p.KVCachePct,
			PrefixHitPct:        p.PrefixHitPct,
			PreemptTotal:        p.PreemptTotal,
			GatewayValidSamples: p.GatewayValidSamples,
			RequestsDelta:       p.RequestsDelta,
			RequestErrorsDelta:  p.RequestErrorsDelta,
			ErrorRatePct:        p.ErrorRatePct,
		})
	}
	writeJSON(w, http.StatusOK, aiHistoryAPIResponse{
		ServiceID: serviceID,
		Range:     rangeStr,
		StepSec:   step,
		Generated: to,
		Points:    out,
	})
}

// ---------------- AI 回归（GET /api/v1/ai/regressions 作用域包装） ----------------

// captureResponseWriter 是最小 http.ResponseWriter 捕获器（供作用域包装改写下游 JSON）。
type captureResponseWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (c *captureResponseWriter) Header() http.Header {
	if c.header == nil {
		c.header = make(http.Header)
	}
	return c.header
}

func (c *captureResponseWriter) Write(b []byte) (int, error) { return c.body.Write(b) }

func (c *captureResponseWriter) WriteHeader(code int) { c.status = code }

// handleAIRegressionsScoped 是 GET /api/v1/ai/regressions 的作用域包装：
// 受限令牌指定 node_id 时校验作用域（越权 403）；未指定时把作用域判定注入
// evaluateAIRegressions 的目标选择阶段（P1-02，R8-B）——排序/64 截断/
// sufficientCount 全部基于过滤后的作用域内序列，杜绝作用域外序列挤掉
// 作用域内序列或让空/低覆盖作用域误报健康。
func (s *Server) handleAIRegressionsScoped(w http.ResponseWriter, r *http.Request) {
	scope := requestPATScope(r)
	if !scope.active() {
		s.handleAIRegressions(w, r)
		return
	}
	if nodeID := strings.TrimSpace(r.URL.Query().Get("node_id")); nodeID != "" {
		if !scopeNodeAllowed(s, nodeID, scope) {
			writeJSONError(w, http.StatusForbidden, "令牌权限策略不包含该节点")
			return
		}
		s.handleAIRegressions(w, r)
		return
	}
	windowStr := strings.TrimSpace(r.URL.Query().Get("window"))
	if windowStr == "" {
		windowStr = "1h"
	}
	windowSec, ok := aiHistoryRanges[windowStr]
	if !ok || windowSec > 7*24*3600 {
		writeJSONError(w, http.StatusBadRequest, "不支持的 window，可选 30m/1h/6h/24h/7d")
		return
	}
	// 与无限制路径共享 baseline 校验（仅 previous）。
	if !validateAIRegressionsBaseline(r.URL.Query()) {
		writeJSONError(w, http.StatusBadRequest, "不支持的 baseline，仅支持 previous")
		return
	}
	serviceID := strings.TrimSpace(r.URL.Query().Get("service_id"))
	writeJSON(w, http.StatusOK, s.evaluateAIRegressions(windowStr, windowSec, "", serviceID, func(nodeID string) bool {
		return scopeNodeAllowed(s, nodeID, scope)
	}, time.Now().Unix()))
}

// ---------------- AI 总览（GET /api/v1/ai/overview 作用域补充） ----------------

// scopeAIOverviewResponse 对 AI 总览响应做受限令牌收窄：Nodes/Services/ManualEndpoints
// 按节点过滤；Trends 为无节点归属的集群级聚合环，受限令牌输出空序列（拒绝泄露集群总量）；
// Summary 基于过滤后的 Nodes/Services 重算（绝不泄露作用域外集群总量）。
// 重算口径与 AIMonitor.Overview 对齐，但 GPU 维度仅能基于保留的 Node 行求和
// （Summary.GPU* 为作用域内节点 GPU 聚合；OnlineNodes/NodesWithAI 按保留节点数计）。
func scopeAIOverviewResponse(s *Server, resp *AIOverviewResponse, scope tokenPolicyScope) {
	if !scope.active() {
		return
	}
	keptNodes := make([]AINodeSummary, 0, len(resp.Nodes))
	for _, n := range resp.Nodes {
		if scopeNodeAllowed(s, n.NodeID, scope) {
			keptNodes = append(keptNodes, n)
		}
	}
	resp.Nodes = keptNodes
	keptManuals := make([]protocol.ManualAIEndpoint, 0, len(resp.ManualEndpoints))
	for _, ep := range resp.ManualEndpoints {
		if scopeNodeAllowed(s, ep.NodeID, scope) {
			keptManuals = append(keptManuals, ep)
		}
	}
	resp.ManualEndpoints = keptManuals
	keptServices := make([]protocol.AIServiceRecord, 0, len(resp.Services))
	for _, svc := range resp.Services {
		if scopeNodeAllowed(s, svc.NodeID, scope) {
			keptServices = append(keptServices, svc)
		}
	}
	resp.Services = keptServices
	resp.Trends = []protocol.AITrendPoint{}

	// Summary 重算：服务维度按保留 Services 逐行累计（与 Overview 同口径）。
	sum := AIOverviewSummary{}
	seenModels := make(map[string]struct{})
	kvSum := 0.0
	kvCount := 0
	for _, svc := range keptServices {
		if svc.Role == "training" || svc.Engine == "training" {
			sum.TrainingJobs++
		} else {
			sum.InferenceServices++
		}
		sum.TotalServices++
		switch svc.Status {
		case "healthy", "running":
			sum.HealthyServices++
		case "degraded", "error":
			sum.DegradedServices++
		}
		for _, mod := range svc.Models {
			if svc.Engine == "ollama" && !mod.Loaded {
				continue
			}
			key := svc.NodeID + "|" + svc.ID + "|" + mod.ID
			seenModels[key] = struct{}{}
		}
		if svc.Metrics != nil {
			sum.GenToksPerSec += svc.Metrics.GenToksPerSec
			sum.PromptToksPerSec += svc.Metrics.PromptToksPerSec
			sum.RequestsRunning += svc.Metrics.RequestsRunning
			sum.RequestsWaiting += svc.Metrics.RequestsWaiting
			if svc.Metrics.HasPrometheusMetrics {
				kvSum += svc.Metrics.KVCacheUsagePct
				kvCount++
			}
		}
	}
	// GPU 维度：基于保留节点行的 GPU 聚合（Node 行已含 GPUCount/VRAM/利用率均值）。
	var utilSum float64
	for _, n := range keptNodes {
		if n.Status == "online" {
			sum.TotalGPUs += n.GPUCount
			utilSum += n.GPUUtilAvgPct * float64(n.GPUCount)
			sum.VRAMUsedMB += n.VRAMUsedMB
			sum.VRAMTotalMB += n.VRAMTotalMB
		}
	}
	sum.LoadedModels = len(seenModels)
	if sum.TotalGPUs > 0 {
		sum.GPUUtilAvgPct = round1(utilSum / float64(sum.TotalGPUs))
	}
	if sum.VRAMTotalMB > 0 {
		sum.VRAMUtilPct = round1(float64(sum.VRAMUsedMB) * 100.0 / float64(sum.VRAMTotalMB))
	}
	sum.GenToksPerSec = round1(sum.GenToksPerSec)
	sum.PromptToksPerSec = round1(sum.PromptToksPerSec)
	if kvCount > 0 {
		sum.KVCacheAvgPct = round1(kvSum / float64(kvCount))
	}
	for _, n := range keptNodes {
		if n.Status == "online" {
			sum.OnlineNodes++
		}
		if n.ServiceCount > 0 || n.TrainingCount > 0 {
			sum.NodesWithAI++
		}
	}
	resp.Summary = sum
}

// ---------------- AI 端点列表（GET /api/v1/ai/endpoints 作用域包装） ----------------

// handleListManualAIEndpointsScoped 是 GET /api/v1/ai/endpoints 的作用域包装：
// 受限令牌按 node_ids/分组过滤 manual endpoint（NodeID 越权条目直接剔除）；
// 无限制令牌与 Cookie 会话行为不变。
func (s *Server) handleListManualAIEndpointsScoped(w http.ResponseWriter, r *http.Request) {
	scope := requestPATScope(r)
	if !scope.active() {
		s.handleListManualAIEndpoints(w, r)
		return
	}
	nodeID := strings.TrimSpace(r.URL.Query().Get("node_id"))
	eps := maskManualEndpoints(s.store.ListManualAIEndpoints(nodeID))
	kept := make([]protocol.ManualAIEndpoint, 0, len(eps))
	for _, ep := range eps {
		if scopeNodeAllowed(s, ep.NodeID, scope) {
			kept = append(kept, ep)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"endpoints": kept})
}

// ---------------- BMC 清单（GET /api/v1/bmc 作用域包装） ----------------

// handleListBMCsScoped 是 GET /api/v1/bmc 的作用域包装：受限令牌仅保留
// ManagedNodeID 落在作用域内的 BMC 条目（ARP 发现/缓存合并出的无归属条目
// 无法过滤，一并剔除——宁缺勿泄露）。不改 server_bmc.go 本体。
func (s *Server) handleListBMCsScoped(w http.ResponseWriter, r *http.Request) {
	scope := requestPATScope(r)
	if !scope.active() {
		s.handleListBMCs(w, r)
		return
	}
	cap := &captureResponseWriter{status: http.StatusOK}
	s.handleListBMCs(cap, r)
	if cap.status != http.StatusOK {
		for k, vs := range cap.header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(cap.status)
		_, _ = w.Write(cap.body.Bytes())
		return
	}
	var resp struct {
		BMCs        []BmcDeviceRecord `json:"bmcs"`
		DefaultAuth map[string]any    `json:"default_auth"`
	}
	if err := json.Unmarshal(cap.body.Bytes(), &resp); err != nil {
		// P2-04：fail-closed——重解码失败绝不回退到未过滤的原始响应。
		writeJSONError(w, http.StatusInternalServerError, "BMC 清单响应解码失败")
		return
	}
	// P1-01：SeenBy 仅保留作用域内节点的主机名（ARP 发现来自任意节点，跨节点
	// 泄露拓扑观测）；无归属条目（ManagedNodeID 为空）一并剔除。
	inScopeHosts := make(map[string]bool)
	for _, n := range s.store.ListNodes() {
		if scopeNodeAllowed(s, n.ID, scope) {
			inScopeHosts[strings.TrimSpace(n.Host.Hostname)] = true
		}
	}
	kept := make([]BmcDeviceRecord, 0, len(resp.BMCs))
	for _, b := range resp.BMCs {
		if b.ManagedNodeID != "" && scopeNodeAllowed(s, b.ManagedNodeID, scope) {
			if len(b.SeenBy) > 0 {
				trimmed := make([]string, 0, len(b.SeenBy))
				for _, h := range b.SeenBy {
					if inScopeHosts[strings.TrimSpace(h)] {
						trimmed = append(trimmed, h)
					}
				}
				b.SeenBy = trimmed
			}
			kept = append(kept, b)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"bmcs": kept})
}

// ---------------- Web 服务总览（GET /api/v1/webservices/overview 作用域包装） ----------------

// handleWebServicesOverviewScoped 是 GET /api/v1/webservices/overview 的作用域包装：
// 受限令牌按节点过滤 Nodes/Services 并重算 Summary；缓存复用路径同样生效
// （缓存内是未过滤全量，逐请求收窄后输出，不污染缓存）。
func (s *Server) handleWebServicesOverviewScoped(w http.ResponseWriter, r *http.Request) {
	scope := requestPATScope(r)
	if !scope.active() {
		s.handleWebServicesOverview(w, r)
		return
	}
	cap := &captureResponseWriter{status: http.StatusOK}
	s.handleWebServicesOverview(cap, r)
	if cap.status != http.StatusOK {
		for k, vs := range cap.header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(cap.status)
		_, _ = w.Write(cap.body.Bytes())
		return
	}
	var resp WebOverviewResponse
	if err := json.Unmarshal(cap.body.Bytes(), &resp); err != nil {
		// P2-04：fail-closed——重解码失败绝不回退到未过滤的原始响应。
		writeJSONError(w, http.StatusInternalServerError, "Web 服务总览响应解码失败")
		return
	}
	keptNodes := make([]WebOverviewNode, 0, len(resp.Nodes))
	for _, n := range resp.Nodes {
		if scopeNodeAllowed(s, n.NodeID, scope) {
			keptNodes = append(keptNodes, n)
		}
	}
	keptServices := make([]WebOverviewService, 0, len(resp.Services))
	for _, svc := range resp.Services {
		if scopeNodeAllowed(s, svc.NodeID, scope) {
			keptServices = append(keptServices, svc)
		}
	}
	sum := WebOverviewSummary{}
	for _, n := range keptNodes {
		sum.TotalNodes++
		if n.Status == "online" {
			sum.OnlineNodes++
		}
		sum.ConfiguredTargets += len(s.wsTargets.listByNode(n.NodeID))
	}
	for _, svc := range keptServices {
		sum.TotalServices++
		switch svc.Status {
		case "healthy":
			sum.HealthyServices++
			sum.TotalQPS += svc.RequestsPerSec
		case "degraded", "error":
			sum.UnhealthyServices++
		}
		sum.TotalActiveConns += svc.ActiveConns
	}
	resp.Nodes = keptNodes
	resp.Services = keptServices
	resp.Summary = sum
	writeJSON(w, http.StatusOK, resp)
}

// ---------------- 通用指令通道 bmc_power 收敛 ----------------

// dispatchGenericBMCPower 把通用指令通道的 action=bmc_power 收敛到专用已验证端点
// handleBMCPowerPower：同一 confirm 门禁（off/cycle 必须 confirm:true）、凭据解析、
// bmcVerifier 操作跟踪与 bmc_power 分类审计，杜绝绕过专用端点的旁路。
// 兼容平铺参数与 bmc_power_request 嵌套参数两种形态。
func (s *Server) dispatchGenericBMCPower(w http.ResponseWriter, r *http.Request, req protocol.CommandRequest) {
	params := req.Params
	if nested, ok := params["bmc_power_request"].(map[string]any); ok {
		params = nested
	}
	str := func(key string) string {
		if v, ok := params[key].(string); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	confirm := false
	if v, ok := params["confirm"].(bool); ok {
		confirm = v
	}
	pw := protocol.BmcPowerRequest{
		TargetIP:  str("target_ip"),
		Operation: str("operation"),
		Username:  str("username"),
		Password:  str("password"),
		Confirm:   confirm,
	}
	body, err := json.Marshal(pw)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "BMC 电源参数序列化失败")
		return
	}
	sub := r.Clone(r.Context())
	sub.Body = io.NopCloser(bytes.NewReader(body))
	sub.ContentLength = int64(len(body))
	s.handleBMCPowerPower(w, sub)
}
