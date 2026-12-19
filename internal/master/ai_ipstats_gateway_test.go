package master

// S2 网关摄取与去重验收测试（ai_ipstats_gateway_test.go）。

import (
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func gwObs(rid, ip string, ts int64, status int) protocol.AIGatewayIPObservation {
	return protocol.AIGatewayIPObservation{RequestID: rid, ClientIP: ip, FinishedAtUnix: float64(ts), Status: status}
}

// TestAIGatewayRepeatedSnapshot100Polls 验收：同一快照重复 100 次轮询不放大计数。
func TestAIGatewayRepeatedSnapshot100Polls(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer st.Close()
	now := time.Now()
	gw := &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		gwObs("r1", "10.0.0.1", now.Unix(), 200),
		gwObs("r2", "10.0.0.2", now.Unix()-1, 503),
	}}
	for i := 0; i < 100; i++ {
		st.ingestGatewayService("n1", "svc", gw, now.Add(time.Duration(i)*time.Millisecond))
	}
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("100 identical polls must count 2 observations, got %+v", res.Rows)
	}
	for _, row := range res.Rows {
		if row.Approximate {
			t.Fatalf("precise observations must not be approximate: %+v", row)
		}
	}
}

// TestAIGatewayQueueRollAddsExactlyOne 验收：队列 [A,B,C] → [B,C,D] 恰好新增 1 条。
func TestAIGatewayQueueRollAddsExactlyOne(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer st.Close()
	now := time.Now()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		gwObs("A", "10.0.0.1", now.Unix()-30, 200),
		gwObs("B", "10.0.0.2", now.Unix()-20, 200),
		gwObs("C", "10.0.0.3", now.Unix()-10, 200),
	}}, now)
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		gwObs("B", "10.0.0.2", now.Unix()-20, 200),
		gwObs("C", "10.0.0.3", now.Unix()-10, 200),
		gwObs("D", "10.0.0.4", now.Unix()-5, 200),
	}}, now.Add(time.Second))
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 4 {
		t.Fatalf("queue roll must add exactly 1 (total 4), got %+v", res.Rows)
	}
	// 历史保留：A/B/C 仍在 lifetime 计数内。
	for _, row := range res.Rows {
		if row.Requests != 1 {
			t.Fatalf("each request counted once: %+v", res.Rows)
		}
	}
}

// TestAIGatewayQueueRollBeyondHistory 验收：队列滚出原始内容后历史计数仍保留。
func TestAIGatewayQueueRollBeyondHistory(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer st.Close()
	now := time.Now()
	for i, rid := range []string{"r1", "r2", "r3"} {
		st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
			gwObs(rid, "10.0.0.1", now.Unix()-int64(3-i)*10, 200),
		}}, now)
	}
	// 后续队列完全滚出 r1..r3，仅新请求。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		gwObs("r9", "10.0.0.5", now.Unix(), 200),
	}}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 4 {
		t.Fatalf("history must be retained beyond queue window: %+v", res.Rows)
	}
}

// TestAIGatewayNodeIsolation 验收：两节点相同服务 ID 相互隔离。
func TestAIGatewayNodeIsolation(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer st.Close()
	now := time.Now()
	st.ingestGatewayService("n1", "docker:vllm", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		gwObs("r1", "10.0.0.1", now.Unix(), 200),
	}}, now)
	st.ingestGatewayService("n2", "docker:vllm", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		gwObs("r1", "10.0.0.1", now.Unix(), 200), // 同 request ID，不同节点
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all", GroupBy: "ip_source"}, 0)
	if res.TotalReqs != 2 || res.TotalRows != 2 {
		t.Fatalf("nodes must stay isolated: %+v", res.Rows)
	}
}

// TestAIGatewayLegacyAgentFallback 验收旧 Agent 回退路径：recent_requests 去重、
// client_ips 高水位增量、approximate=true、聚合不变不虚构。
func TestAIGatewayLegacyAgentFallback(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer st.Close()
	now := time.Now()
	gw := &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "rr1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(now.Unix() - 5)},
			{RequestID: "rr2", ClientIP: "10.0.0.1", Status: 500, FinishedAtUnix: float64(now.Unix() - 4)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.1", Requests: 10, Errors: 2, PromptTokens: 100, CompletionTokens: 50, LastSeenUnix: now.Unix()},
			{IP: "10.0.0.2", Requests: 3, LastSeenUnix: now.Unix()},
		},
	}
	st.ingestGatewayService("n1", "svc", gw, now)
	// 重复轮询：recent 去重；client_ips 快照不变 → 无新增。
	st.ingestGatewayService("n1", "svc", gw, now.Add(time.Second))
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	// 10.0.0.1: 2 recent + (10 hw - 0) = 12；10.0.0.2: 3。
	if res.TotalReqs != 15 {
		t.Fatalf("legacy fallback counts: %+v", res.Rows)
	}
	for _, row := range res.Rows {
		if !row.Approximate {
			t.Fatalf("legacy rows must be approximate: %+v", row)
		}
	}
	// client_ips 增长 → 仅计增量。
	gw.ClientIPs[0].Requests = 12
	st.ingestGatewayService("n1", "svc", gw, now.Add(2*time.Second))
	res = st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 17 { // +2 增量
		t.Fatalf("high-watermark delta: %+v", res.Rows)
	}
}

// TestAIGatewayLegacyToPreciseBoundary 验收旧→精确升级边界：recent_requests 已
// 去重的记录不会在首批观察中重计。
func TestAIGatewayLegacyToPreciseBoundary(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer st.Close()
	now := time.Now()
	shared := []protocol.AIGatewayRequestSample{
		{RequestID: "rr1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(now.Unix() - 5)},
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{RecentRequests: shared}, now)
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "rr1", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix() - 5), Status: 200},
		{RequestID: "rr2", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix() - 1), Status: 200},
	}}, now.Add(time.Second))
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 { // rr1 只计一次 + rr2
		t.Fatalf("upgrade boundary double-count: %+v", res.Rows)
	}
}

// TestAIGatewayIgnoresMalformed 验收：非法 IP、负 token、不合理时间戳被忽略。
func TestAIGatewayIgnoresMalformed(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer st.Close()
	now := time.Now()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "m1", ClientIP: "not-an-ip", FinishedAtUnix: float64(now.Unix())},
		{RequestID: "m2", ClientIP: "10.0.0.1", FinishedAtUnix: 0},
		{RequestID: "m3", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix() + 3600)},
		{RequestID: "m4", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix() - 1), Status: 200, PromptTokens: -5},
		{RequestID: "ok1", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix() - 2), Status: 200},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 1 {
		t.Fatalf("malformed observations must be ignored: %+v", res.Rows)
	}
}

// TestAIGatewayGatewayErrorTokensRecorded 验收网关错误与 token 计数。
func TestAIGatewayGatewayErrorTokensRecorded(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer st.Close()
	now := time.Now()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "e1", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix()), Status: 503, PromptTokens: 100, CompletionTokens: 0},
		{RequestID: "e2", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix() - 1), Status: 200, PromptTokens: 50, CompletionTokens: 20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	row := res.Rows[0]
	if row.Errors != 1 || row.PromptTokens != 150 || row.CompletionTokens != 20 {
		t.Fatalf("gateway error/token accounting: %+v", row)
	}
}
