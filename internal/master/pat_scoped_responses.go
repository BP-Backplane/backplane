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
	to = time.Now().Unix()
	from = to - rangeSec
	return from, to, step, rangeStr, true
}

// mergeAIHistoryPoints 把多个节点的聚合点按时间戳合并：计数求和，均值按样本数加权，
// MaxTTFT 取最大，PreemptTotal 求和，Gap 任一命中即置位。
func mergeAIHistoryPoints(groups [][]aiHistoryPoint) []aiHistoryPoint {
	type acc struct {
		ts                       int64
		samples, valid           int
		gap                      bool
		ttftSum, tpotSum, e2eSum float64
		prefillSum, qtimeSum     float64
		genSum, promptSum        float64
		runSum, waitSum, kvSum   float64
		prefixSum                float64
		maxTTFT                  float64
		preempt                  float64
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
			w := float64(p.SampleCount)
			a.samples += p.SampleCount
			a.valid += p.ValidSamples
			a.gap = a.gap || p.Gap
			a.ttftSum += p.AvgTTFTMs * w
			a.tpotSum += p.AvgTPOTMs * w
			a.e2eSum += p.AvgE2EMs * w
			a.prefillSum += p.AvgPrefillMs * w
			a.qtimeSum += p.AvgQueueMs * w
			a.genSum += p.GenToksPerSec * w
			a.promptSum += p.PromptToksSec * w
			a.runSum += p.RunAvg * w
			a.waitSum += p.WaitAvg * w
			a.kvSum += p.KVCachePct * w
			a.prefixSum += p.PrefixHitPct * w
			if p.MaxTTFTMs > a.maxTTFT {
				a.maxTTFT = p.MaxTTFTMs
			}
			a.preempt += p.PreemptTotal
		}
	}
	out := make([]aiHistoryPoint, 0, len(order))
	for _, ts := range order {
		a := byTS[ts]
		w := float64(a.samples)
		avg := func(sum float64) float64 {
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
			TimestampUnix: ts,
			SampleCount:   a.samples,
			ValidSamples:  a.valid,
			CoveragePct:   coverage,
			Gap:           a.gap,
			AvgTTFTMs:     avg(a.ttftSum),
			MaxTTFTMs:     a.maxTTFT,
			AvgTPOTMs:     avg(a.tpotSum),
			AvgE2EMs:      avg(a.e2eSum),
			AvgPrefillMs:  avg(a.prefillSum),
			AvgQueueMs:    avg(a.qtimeSum),
			GenToksPerSec: avg(a.genSum),
			PromptToksSec: avg(a.promptSum),
			RunAvg:        avg(a.runSum),
			WaitAvg:       avg(a.waitSum),
			KVCachePct:    avg(a.kvSum),
			PrefixHitPct:  avg(a.prefixSum),
			PreemptTotal:  a.preempt,
		})
	}
	return out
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
			TimestampUnix: p.TimestampUnix,
			SampleCount:   p.SampleCount,
			ValidSamples:  p.ValidSamples,
			CoveragePct:   p.CoveragePct,
			Gap:           p.Gap,
			AvgTTFTMs:     p.AvgTTFTMs,
			MaxTTFTMs:     p.MaxTTFTMs,
			AvgTPOTMs:     p.AvgTPOTMs,
			AvgE2EMs:      p.AvgE2EMs,
			AvgPrefillMs:  p.AvgPrefillMs,
			AvgQueueMs:    p.AvgQueueMs,
			GenToksPerSec: p.GenToksPerSec,
			PromptToksSec: p.PromptToksSec,
			RunAvg:        p.RunAvg,
			WaitAvg:       p.WaitAvg,
			KVCachePct:    p.KVCachePct,
			PrefixHitPct:  p.PrefixHitPct,
			PreemptTotal:  p.PreemptTotal,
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
// 受限令牌指定 node_id 时校验作用域（越权 403）；未指定时捕获原生响应并按
// finding.node_id 过滤作用域外序列。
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
	cap := &captureResponseWriter{status: http.StatusOK}
	s.handleAIRegressions(cap, r)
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
	var resp aiRegressionsAPIResponse
	if err := json.Unmarshal(cap.body.Bytes(), &resp); err != nil {
		_, _ = w.Write(cap.body.Bytes())
		return
	}
	kept := make([]aiRegressionFinding, 0, len(resp.Findings))
	for _, f := range resp.Findings {
		if scopeNodeAllowed(s, f.NodeID, scope) {
			kept = append(kept, f)
		}
	}
	resp.Findings = kept
	writeJSON(w, http.StatusOK, resp)
}

// ---------------- AI 总览（GET /api/v1/ai/overview 作用域补充） ----------------

// scopeAIOverviewResponse 对 AI 总览响应做受限令牌收窄：Services 按节点过滤；
// Trends 为无节点归属的集群级聚合环，受限令牌输出空序列（拒绝泄露集群总量）。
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
