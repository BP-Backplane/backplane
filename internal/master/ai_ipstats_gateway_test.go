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
	defer func() { _ = st.Close() }()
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
	defer func() { _ = st.Close() }()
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
	defer func() { _ = st.Close() }()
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

// TestAIGatewayNodeIsolation 验收：两节点相同服务 ID 相互隔离。存储按节点分序列；
// group_by=ip_source 的输出维度为 (ip, source)，跨节点同 IP 同来源合并为一行
// （P1-07），节点隔离经 node_id 过滤验证。
func TestAIGatewayNodeIsolation(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer func() { _ = st.Close() }()
	now := time.Now()
	st.ingestGatewayService("n1", "docker:vllm", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		gwObs("r1", "10.0.0.1", now.Unix(), 200),
	}}, now)
	st.ingestGatewayService("n2", "docker:vllm", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		gwObs("r1", "10.0.0.1", now.Unix(), 200), // 同 request ID，不同节点
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all", GroupBy: "ip_source"}, 0)
	if res.TotalReqs != 2 || res.TotalRows != 1 || res.Rows[0].Requests != 2 {
		t.Fatalf("cross-node merge by (ip, source): %+v", res.Rows)
	}
	// 节点隔离：node_id 过滤各自只见自己的计数。
	n1 := st.query(func(k aiIPSeriesKey) bool { return k.NodeID == "n1" }, aiIPQueryFilter{Window: "all", GroupBy: "ip_source"}, 0)
	n2 := st.query(func(k aiIPSeriesKey) bool { return k.NodeID == "n2" }, aiIPQueryFilter{Window: "all", GroupBy: "ip_source"}, 0)
	if n1.TotalReqs != 1 || n2.TotalReqs != 1 {
		t.Fatalf("nodes must stay isolated: n1=%+v n2=%+v", n1.Rows, n2.Rows)
	}
}

// TestAIGatewayLegacyAgentFallback 验收旧 Agent 回退路径：recent_requests 去重、
// client_ips 高水位增量（扣除 recent 覆盖部分，P1-04）、approximate=true、
// 聚合不变不虚构。
func TestAIGatewayLegacyAgentFallback(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer func() { _ = st.Close() }()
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
	// 10.0.0.1: 聚合 10（含 2 条 recent，增量扣除覆盖部分后 +8，共 10）；10.0.0.2: 3。
	if res.TotalReqs != 13 {
		t.Fatalf("legacy fallback counts: %+v", res.Rows)
	}
	if res.Rows[0].Requests != 10 || res.Rows[1].Requests != 3 {
		t.Fatalf("legacy per-IP counts: %+v", res.Rows)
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
	if res.TotalReqs != 15 { // +2 增量
		t.Fatalf("high-watermark delta: %+v", res.Rows)
	}
}

// TestAIGatewayLegacyHighWaterSurvivesRestart 验收 P1-04：高水位估计边界随文档
// 持久化，重启后重复同一快照不重计，增量语义保持。
func TestAIGatewayLegacyHighWaterSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	gw := &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "rr1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(now.Unix() - 5)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.1", Requests: 10, LastSeenUnix: now.Unix()},
		},
	}
	st1 := newAIIPStatsStore(dir)
	st1.ingestGatewayService("n1", "svc", gw, now)
	if err := st1.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 重启后重复同一快照：recent 去重 + 高水位从盘恢复 → 计数不变。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	st2.ingestGatewayService("n1", "svc", gw, now.Add(time.Minute))
	res := st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 10 {
		t.Fatalf("high-water must survive restart: %+v", res.Rows)
	}
	// 聚合增长仍只计增量。
	gw.ClientIPs[0].Requests = 13
	st2.ingestGatewayService("n1", "svc", gw, now.Add(2*time.Minute))
	res = st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 13 {
		t.Fatalf("post-restart delta: %+v", res.Rows)
	}
}

// TestAIGatewayLegacyRollingQueueNoUnderflow 验收 P1-05：滚动队列缩水
// （10 → 8）不发生 uint64 回绕：该字段增量 0，高水位保留旧值。
func TestAIGatewayLegacyRollingQueueNoUnderflow(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer func() { _ = st.Close() }()
	now := time.Now()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.1", Requests: 10, Errors: 4, PromptTokens: 100, CompletionTokens: 50},
		},
	}, now)
	// 队列滚出旧请求：全部字段缩水。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.1", Requests: 8, Errors: 3, PromptTokens: 80, CompletionTokens: 40},
		},
	}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	row := res.Rows[0]
	if row.Requests != 10 || row.Errors != 4 || row.PromptTokens != 100 || row.CompletionTokens != 50 {
		t.Fatalf("rolling queue shrink must not underflow or add: %+v", row)
	}
	// 部分缩水（requests 涨、errors 跌）：涨的计增量，跌的计 0。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.1", Requests: 12, Errors: 2, PromptTokens: 80, CompletionTokens: 40},
		},
	}, now.Add(2*time.Minute))
	res = st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	row = res.Rows[0]
	if row.Requests != 12 || row.Errors != 4 || row.PromptTokens != 100 || row.CompletionTokens != 50 {
		t.Fatalf("partial shrink: +%d req, errors %d: %+v", row.Requests-10, row.Errors, row)
	}
}

// TestAIGatewayLegacyCounterResetRecounts 验收 P1-05：计数器重置（队列清空）后
// 高水位归零，重新填充的聚合整体计为新流量。
func TestAIGatewayLegacyCounterResetRecounts(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer func() { _ = st.Close() }()
	now := time.Now()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 10, Errors: 2}},
	}, now)
	// 网关重启清空队列：全字段归零。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 0, Errors: 0}},
	}, now.Add(time.Minute))
	// 重新填充：整体计为新流量（10 旧 + 5 新 = 15）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 5, Errors: 1}},
	}, now.Add(2*time.Minute))
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	row := res.Rows[0]
	if row.Requests != 15 || row.Errors != 3 {
		t.Fatalf("counter reset must recount: %+v", row)
	}
}

// TestAIGatewaySeenTimestampPersisted 验收 P1-06：去重指纹收录时间随文档持久化，
// 重启后不以加载时间顶替。
func TestAIGatewaySeenTimestampPersisted(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	st1 := newAIIPStatsStore(dir)
	st1.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		gwObs("r1", "10.0.0.1", now.Unix(), 200),
	}}, now)
	fp := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(now.Unix()), 200)
	st1.mu.Lock()
	wantTS := st1.gatewaySeen[fp]
	st1.mu.Unlock()
	if wantTS == 0 {
		t.Fatal("fingerprint not recorded")
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	st2.mu.Lock()
	gotTS := st2.gatewaySeen[fp]
	st2.mu.Unlock()
	if gotTS != wantTS {
		t.Fatalf("fingerprint timestamp must persist: want %d got %d", wantTS, gotTS)
	}
}

// TestAIGatewayLastSeenMonotonic 验收 P1-06：较旧完成时间的观察不得回拨 LastSeen。
func TestAIGatewayLastSeenMonotonic(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer func() { _ = st.Close() }()
	now := time.Now()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		gwObs("r1", "10.0.0.1", now.Unix(), 200),
	}}, now)
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		gwObs("r2", "10.0.0.1", now.Unix()-3600, 200), // 一小时前完成
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.Rows[0].LastSeenUnix != now.Unix() {
		t.Fatalf("LastSeen must stay monotonic: %+v", res.Rows[0])
	}
	if res.TotalReqs != 2 {
		t.Fatalf("old observation must still count: %+v", res.Rows)
	}
}

// TestAIGatewayMissingRequestIDApproximate 验收 P1-06：缺 request ID 的
// best-effort 指纹与完成时间顶替的观察标记 approximate。
func TestAIGatewayMissingRequestIDApproximate(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer func() { _ = st.Close() }()
	now := time.Now()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix()), Status: 200},                                     // 无 request ID
		{RequestID: "r2", ClientIP: "10.0.0.2", FinishedAtUnix: float64(now.Unix()), Status: 200, Approximate: true}, // 完成时间顶替
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all", GroupBy: "ip_source"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("counts: %+v", res.Rows)
	}
	for _, row := range res.Rows {
		if !row.Approximate {
			t.Fatalf("best-effort observations must be approximate: %+v", row)
		}
	}
}

// TestAIGatewayLegacyToPreciseBoundary 验收旧→精确升级边界：recent_requests 已
// 去重的记录不会在首批观察中重计。
func TestAIGatewayLegacyToPreciseBoundary(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer func() { _ = st.Close() }()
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
	defer func() { _ = st.Close() }()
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

func TestAIGatewayLegacyIgnoresMalformed(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer func() { _ = st.Close() }()
	now := time.Now()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{RecentRequests: []protocol.AIGatewayRequestSample{
		{RequestID: "m1", ClientIP: "not-an-ip", FinishedAtUnix: float64(now.Unix())},
		{RequestID: "m2", ClientIP: "10.0.0.1", FinishedAtUnix: 0},
		{RequestID: "m3", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix() + 3600)},
		{RequestID: "m4", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix() - 1), Status: 200, PromptTokens: -5},
		{RequestID: "m5", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix() - 1), Status: 200, CompletionTokens: -2},
		{RequestID: "ok1", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix() - 2), Status: 200},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 1 {
		t.Fatalf("malformed legacy recent requests must be ignored: %+v", res.Rows)
	}
}

// TestAIGatewayGatewayErrorTokensRecorded 验收网关错误与 token 计数。
func TestAIGatewayGatewayErrorTokensRecorded(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer func() { _ = st.Close() }()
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
