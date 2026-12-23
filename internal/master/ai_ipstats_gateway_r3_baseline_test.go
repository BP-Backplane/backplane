// ai_ipstats_gateway_r3_baseline_test.go — AI 网关基线对账回归（R2-P1-02/R13：播种、淘汰、对账预算、快照刷新）。
// 自 ai_ipstats_gateway_r3_test.go 纯结构拆分，测试与断言未改动。

package master

import (
	"fmt"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestAIGatewayPreUpgradePreciseOnlyStaysPrecise 验收 R8-P2-01：format-3 精确-only
// 网关序列（approximate=false，指纹观察，天然无高水位/无淘汰基线）加载不得标记
// 估算器丢失；Approximate 保持 false；后续精确观察正常计数且不强制近似。
func TestAIGatewayPreUpgradePreciseOnlyStaysPrecise(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":3,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.2","requests":50,"last_seen_unix":%d}]}`,
		now.Unix()-3600)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.2"}]
	st.mu.Unlock()
	if se == nil || se.GwBaselineLost || se.Approximate {
		t.Fatalf("precise-only pre-upgrade series must not be marked estimator-lost/approximate: %+v", se)
	}
	// 后续精确观察正常计数，Approximate 保持 false。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "z1", ClientIP: "10.0.0.2", Status: 200, FinishedAtUnix: float64(now.Unix())},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.2", Window: "all"}, 0)
	if res.TotalReqs != 51 || res.Rows[0].Approximate {
		t.Fatalf("precise-only series must count normally and stay precise: %+v", res.Rows)
	}
}

// TestAIGatewayFingerprintChainedDualWriteRewrite 验收 R3-P1-02（R8）：
// 8c7dac1 -> 9215ad9 -> e897098 链路的实际文档。8c7dac1 对 T+0.10 观察双写
// H2|T（V2 全精度）+ H1|T|1（合成 V1，%.0f 取整到同秒 T）；9215ad9 把合成 H1
// 复制进 gatewaySeen 并序列化 H1|T（无标记）+ H1|T|1（标记）+ H2|T，全部
// gw_seen_fmt=2。Round-7 同哈希孪生判定把 H1 误认为 9215ad9 携带的真正历史 V1；
// Round-8 按同秒相异 V2 哈希判定：秒 T 存在 H2 != H1，H1|T|1 为 8c7dac1 合成
// 双写，丢弃。重放 T+0.10 由 H2 去重，亚秒区分的 T+0.20 观察（全精度指纹 H3，
// 取整指纹仍 H1）正常接受，lifetime = 2（旧实现经 H1 兼容条目拒绝，lifetime = 1）。
// TestAIGatewayFingerprintChainedR1GenuineRewrite 验收 R3-P1-02（R8）：
// 1522689 -> 9215ad9 -> e897098 链路的实际文档。1522689（#177 之前，%.0f 取整
// 指纹）把 T+0.20 观察收录为 H1|T（无 gw_seen_fmt）；9215ad9 加载进两个 map 并
// 序列化 H1|T（无标记）+ H1|T|1（标记），gw_seen_fmt=2，同秒 T 无相异 H2。
// Round-8 判定：秒 T 只有 H1 自身，无相异 V2 哈希，H1|T|1 为 1522689 真正历史
// V1，保留进兼容集合；重放 T+0.20 原观察经 V1 兼容集合去重（全精度指纹不在 V2
// 集合），lifetime = 1。
// TestAIGatewayInterveningAggregatePollRetainsReconcileBudget 验收 R2-P1-02（R9）：
// 升级前 format-3 聚合序列（lifetime 100、approximate=true、无高水位/无淘汰基线/
// 无迁移边界）加载保守标记估算器丢失；首批精确观察到达前先有未变化聚合轮询
// （100 -> 100）：增量 0 保守重建不得丢弃对账预算，GwBaselineLost 转换为
// count-only 对账边界（以序列 lifetime 为上限，时间界限 = 序列 LastSeen）并随
// 文档持久化；重启后精确批次（同一批 100 条近期请求）对账保留边界，lifetime 与
// 滚动窗口均保持 100（而非 200），Approximate 保持；预算耗尽后真正新观察正常
// 计数。
func TestAIGatewayInterveningAggregatePollRetainsReconcileBudget(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	t0 := now.Unix() - 300 // 升级前文档写盘时刻：聚合桶仍在滚动窗口内。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":3,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d,"min":{"%d":{"r":100}},"hour":{"%d":{"r":100}}}]}`,
		t0, minuteKey(t0), hourKey(t0))
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st1 := newAIIPStatsStore(dir)
	st1.mu.Lock()
	se1 := st1.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st1.mu.Unlock()
	if se1 == nil || !se1.GwBaselineLost || !se1.Approximate {
		_ = st1.Close()
		t.Fatalf("pre-upgrade aggregate series must be marked baseline-lost: %+v", se1)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 重启 1：未变化聚合轮询（100 -> 100）先于精确批次到达：增量 0 保守重建
	// 把 GwBaselineLost 转换为 count-only 对账边界（lifetime 上限），标志清除。
	st2 := newAIIPStatsStore(dir)
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now.Add(time.Minute))
	st2.mu.Lock()
	bq := st2.gwAggBoundary["n1|svc|gw|10.0.0.1"]
	se2 := st2.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st2.mu.Unlock()
	if len(bq) != 1 || bq[0].Count != 100 || !bq[0].LegacyCountOnly {
		_ = st2.Close()
		t.Fatalf("delta-0 rebuild must retain the reconciliation budget: %+v", bq)
	}
	if se2 == nil || se2.GwBaselineLost {
		_ = st2.Close()
		t.Fatalf("baseline-lost flag must clear on conservative rebuild: %+v", se2)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 重启 2：预算跨重启存活；精确批次（同一批 100 条近期请求）对账保留边界。
	st3 := newAIIPStatsStore(dir)
	defer func() { _ = st3.Close() }()
	var obs []protocol.AIGatewayIPObservation
	for i := 0; i < 100; i++ {
		obs = append(obs, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("q%d", i), ClientIP: "10.0.0.1", Status: 200,
			PromptTokens: 5, CompletionTokens: 3,
			FinishedAtUnix: float64(t0 - 99 + int64(i)),
		})
	}
	st3.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now.Add(2*time.Minute))
	res := st3.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		t.Fatalf("precise batch after intervening aggregate poll must reconcile retained budget (100 -> 200 forbidden): %+v", res.Rows)
	}
	res = st3.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "1h"}, 0)
	if res.TotalReqs != 100 {
		t.Fatalf("rolling window must also stay 100, not double-count (200): %+v", res.Rows)
	}
	st3.mu.Lock()
	left := len(st3.gwAggBoundary["n1|svc|gw|10.0.0.1"])
	se3 := st3.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st3.mu.Unlock()
	if left != 0 {
		t.Fatalf("retained budget must be exhausted by the batch: %d", left)
	}
	if se3 == nil || se3.GwBaselineLost || !se3.Approximate {
		t.Fatalf("series must stay approximate with flag cleared: %+v", se3)
	}
	// 预算耗尽后真正新观察正常计数。
	st3.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "q100", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(now.Unix())},
	}}, now.Add(3*time.Minute))
	res = st3.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 101 {
		t.Fatalf("post-budget observation must count normally: %+v", res.Rows)
	}
}

// TestAIGatewayFingerprintChainedMultiObsHistoricalBatch 验收 R3-P1-02（R9，
// 反例 A）：1522689 -> 9215ad9 链路的单次历史轮询含多条真正观察：两条观察完成
// 时间均取整到收录秒 T（V1 指纹 H1、H2），9215ad9 把两者各自复制为同哈希无标记
// 孪生，落盘 gw_seen_fmt=2 文档 H1|T + H1|T|1 + H2|T + H2|T|1。Round-8 的
// "同秒相异 V2 哈希" 判定把 H1、H2 互相视为合成而双双丢弃（lifetime 2 -> 4）。
// R9 同秒孤立 V2 检查：秒 T 全部无标记哈希都有各自的 "|1" 孪生（无孤立 V2），
// 两者均为真正历史批次，全部保留；重放原观察（全精度 V2 指纹与取整 V1 哈希不同）
// 经 V1 兼容集合逐条去重，lifetime 保持 2。
// TestAIGatewayFingerprintFmt4RewrittenSyntheticDrop 验收 R3-P1-02（R9，反例 B）：
// e897098 已写 gw_seen_fmt=4，其同哈希孪生判定把 8c7dac1 合成 H1|T|1 保留为真正
// （9215ad9 复制出无标记孪生 H1|T），随后续保存序列化进 format-4 文档（H2|T +
// H1|T + H1|T|1）。当前实现仅对 fmt==2 执行迁移检查，format-4 文档的合成条目
// 绕过迁移：重放 T+0.10（H2 去重）后，亚秒区分的 T+0.20（取整指纹仍 H1）被合成
// 条目误拒（lifetime = 1）。R9：aiGatewaySeenFmtCurrent 提升为 5，加载 fmt==4
// 文档执行同一同秒孤立 V2 检查（秒 T 存在无 "|1" 孪生的 H2 → H1|T|1 为合成，
// 丢弃），T+0.20 正常接受，lifetime = 2。fmt==4 的真正历史批次（1522689 链路：
// H1|T + H1|T|1，无孤立 V2）保留不变。
// TestAIGatewayBaselineLostNewTrafficCountsNormally 验收 R2-P1-02（R10 反例 A）：
// 历史聚合序列（lifetime 100、approximate=true、LastSeen=T、无估计器/边界）加载
// 标记估算器丢失后，直接到达的精确批次完成时间晚于 LastSeen（T+500..T+599）：
// count-only 对账边界时间界限 = 历史 LastSeen，晚于界限的新观察正常计数
// （100 -> 110，而非被历史预算吞掉保持 100）；混合批次（旧 <= T 对账 + 新 > T
// 计数）lifetime 只增加新观察数。
func TestAIGatewayBaselineLostNewTrafficCountsNormally(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	tHist := now.Unix() - 600 // 历史聚合最后观察时间 T。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":3,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d}]}`, tHist)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if se == nil || !se.GwBaselineLost {
		_ = st.Close()
		t.Fatalf("pre-upgrade aggregate series must be marked baseline-lost: %+v", se)
	}
	// 批次 1：10 条真正新请求完成于 T+500..T+599（晚于 LastSeen）。
	var obs1 []protocol.AIGatewayIPObservation
	for i := 0; i < 10; i++ {
		obs1 = append(obs1, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("n%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(tHist + 500 + int64(i)),
		})
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs1}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 110 {
		_ = st.Close()
		t.Fatalf("new traffic after historical LastSeen must count normally (110, not 100): %+v", res.Rows)
	}
	if !res.Rows[0].Approximate {
		_ = st.Close()
		t.Fatalf("reconciled historical aggregate series must stay approximate: %+v", res.Rows[0])
	}
	// 批次 2：混合到达顺序——旧观察（<= T）对账预算，新观察（> T）正常计数。
	obs2 := []protocol.AIGatewayIPObservation{
		{RequestID: "o1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tHist - 2)},
		{RequestID: "o2", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tHist - 1)},
		{RequestID: "n10", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tHist + 600)},
		{RequestID: "n11", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tHist + 601)},
		{RequestID: "n12", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tHist + 602)},
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs2}, now.Add(time.Minute))
	res = st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 113 {
		_ = st.Close()
		t.Fatalf("mixed batch: old reconciles (110 unchanged) + new counts (+3 = 113): %+v", res.Rows)
	}
	st.mu.Lock()
	var bCount uint64
	for _, b := range st.gwAggBoundary["n1|svc|gw|10.0.0.1"] {
		bCount += b.Count
	}
	st.mu.Unlock()
	if bCount != 98 {
		_ = st.Close()
		t.Fatalf("historical budget must retain 98 after 2 reconciliations: %d", bCount)
	}
}

// TestAIGatewayInterveningLegacyRecentRequestsReconcile 验收 R2-P1-02（R10 反例 B）：
// 历史聚合序列（lifetime 100、LastSeen=T、估算器丢失）后 intervene 旧版轮询：聚合
// 100 + 10 条已被该聚合代表的重叠 RecentRequests（obsTS <= T，无存活指纹）。重叠
// recent 观察先对账 lost-estimator 边界（时间界限 = 历史 LastSeen）：lifetime 保持
// 100（而非 110），剩余 90 条精确历史观察对账保留预算后 lifetime 仍为 100；混合
// 到达顺序（新 > T 正常计数 + 旧 <= T 对账）同样成立。
func TestAIGatewayInterveningLegacyRecentRequestsReconcile(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	tHist := now.Unix() - 600
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":3,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d}]}`, tHist)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	// 未变化聚合 + 10 条重叠 recent（obsTS <= T）。
	var rr []protocol.AIGatewayRequestSample
	for i := 0; i < 10; i++ {
		rr = append(rr, protocol.AIGatewayRequestSample{
			RequestID: fmt.Sprintf("rr%d", i), ClientIP: "10.0.0.1", Status: 200,
			PromptTokens: 5, CompletionTokens: 3, FinishedAtUnix: float64(tHist - 10 + int64(i)),
		})
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: rr,
		ClientIPs:      []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st.Close()
		t.Fatalf("overlapping recent requests must reconcile, not stack on lifetime (100, not 110): %+v", res.Rows)
	}
	st.mu.Lock()
	var bCount uint64
	for _, b := range st.gwAggBoundary["n1|svc|gw|10.0.0.1"] {
		bCount += b.Count
	}
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if bCount != 90 {
		_ = st.Close()
		t.Fatalf("recent overlap must consume historical budget (90 left, got %d)", bCount)
	}
	if se == nil || se.GwBaselineLost || !se.Approximate {
		_ = st.Close()
		t.Fatalf("series must stay approximate with flag cleared: %+v", se)
	}
	// 剩余 90 条精确历史观察（obsTS <= T）对账保留预算。
	var obs []protocol.AIGatewayIPObservation
	for i := 0; i < 90; i++ {
		obs = append(obs, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("q%d", i), ClientIP: "10.0.0.1", Status: 200,
			PromptTokens: 5, CompletionTokens: 3, FinishedAtUnix: float64(tHist - 100 + int64(i)),
		})
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now.Add(time.Minute))
	res = st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st.Close()
		t.Fatalf("remaining historical observations must reconcile to 100: %+v", res.Rows)
	}
	st.mu.Lock()
	left := len(st.gwAggBoundary["n1|svc|gw|10.0.0.1"])
	st.mu.Unlock()
	if left != 0 {
		_ = st.Close()
		t.Fatalf("budget must be exhausted by the historical batch: %d", left)
	}
	// 混合到达顺序：新观察（> T）先于旧观察（<= T）到达，同样正确。
	dir2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir2, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st2 := newAIIPStatsStore(dir2)
	defer func() { _ = st2.Close() }()
	var rr2 []protocol.AIGatewayRequestSample
	rr2 = append(rr2, protocol.AIGatewayRequestSample{
		RequestID: "w1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tHist + 10),
	})
	for i := 0; i < 5; i++ {
		rr2 = append(rr2, protocol.AIGatewayRequestSample{
			RequestID: fmt.Sprintf("w%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(tHist - 5 + int64(i)),
		})
	}
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: rr2,
		ClientIPs:      []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now)
	res = st2.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 101 {
		_ = st2.Close()
		t.Fatalf("mixed recent order: new (>T) counts (+1 = 101), old (<=T) reconciles: %+v", res.Rows)
	}
}

// TestAIGatewayFingerprintPartialConsumptionOrphanSecondDrop 验收 R3-P1-02（R11）：
// 1522689 -> 9215ad9 -> e897098 链路的真正历史批次被部分消费：e897098 在更晚秒 U
// 重放观察 A（消费 H_A|T|1、登记 V2_A|U），留下 H_A|T 无标记孤立哈希。加载 fmt=4
// 文档 H_A|T + H_B|T + H_B|T|1 + V2_A|U（U > T）：秒 T 存在孤立无标记哈希（H_A），
// 该秒全部 "|1" 候选来源不可逐哈希重建（H_B|T|1 既可能是部分消费残留的真正兼容
// 条目，也可能是 8c7dac1 合成双写；全局更晚秒 V2 条目不能证明任何具体候选），
// R11 全部丢弃 H_B|T|1 并对网关序列显式标 Approximate。重放观察 B 的 V1 兼容
// 保护已丢失，正常接受（lifetime 2 -> 3，保守记账宁可重放去重损失）。fmt=2
// （9215ad9 同秒部分消费）同规则。
// TestAIGatewayFingerprintUnrelatedLaterV2DoesNotPreserveSynthetic 验收
// R3-P1-02（R11 反例）：多节点/多服务 fmt=4 文档含观察 A 的合成双写
// （V2_A|T + H_A|T + H_A|T|1，A 完成于 T+0.10）与无关节点 n2/服务 other/IP
// 10.9.9.9 的 V2_X|U（U > T）。旧实现以全局 maxV2Second > T 判定 H_A|T|1 为
// 被部分消费的真正兼容条目并保留：重放 A（V2_A 去重）后，亚秒区分的 B（T+0.20，
// 取整指纹仍 H_A）被合成孪生误拒（lifetime = 1）。R11：孤立秒 T 的全部 "|1"
// 候选丢弃，B 正常接受（lifetime = 2）。
// TestAIGatewayFingerprintMixedSyntheticGenuineOrphanSecondDrop 验收 R3-P1-02
// （R11）：混合合成/真正 fmt=2 文档，秒 T 同时含 8c7dac1 合成双写（V2_A|T +
// H_A|T + H_A|T|1）与 1522689 真正历史批次（H_C|T + H_C|T|1，C 完成于 T+0.3），
// 另有无关 V2_X|U（U > T）。秒 T 孤立（V2_A 无 "|1" 孪生）：全部 "|1" 候选
// （含真正的 H_C|T|1）丢弃，序列标 Approximate。重放 A 经 V2_A 去重，重放 C
// 的 V1 兼容保护已丢失正常接受（lifetime 2 -> 3）。
// TestAIGatewayFingerprintFmt5IntermediateRewriteIrrecoverable 验收 R3-P1-02
// （R11）：经过 09356e3 中间重写的安装已永久丢失歧义 "|1" 候选（该版本丢弃候选
// 后序列化 fmt=5 文档：V2_A|T + H_A|T，H_A|T|1 缺席）。fmt=5 加载无歧义证据
// 可重建，全部保留；重放 A 经 V2_A 去重，B（T+0.20，取整指纹仍 H_A）因兼容
// 条目永久缺席正常接受（lifetime 2）。不可恢复 fmt<=4 歧义的文档化行为。
// TestAIGatewayPreciseFallbackLegacyNoDoubleCount 验收 R2-P1-02（R11 反例 C）：
// 历史聚合序列（lifetime 100、approximate=true、LastSeen=T、无估计器/边界）加载
// 标记估算器丢失后，首批精确批次（同一批 100 条近期观察，<= T）到达：转换出
// count-only 对账边界并播种淘汰基线（无活动高水位），100 条对账 lifetime 保持
// 100。重启后旧版聚合快照回退（聚合不变 100、无 gwHighWater、无 gwEvictedBaseline
// 盘上条目之外的状态）：以播种基线为 prev，增量 0，lifetime 保持 100（而非 200）。
func TestAIGatewayPreciseFallbackLegacyNoDoubleCount(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	tHist := now.Unix() - 600
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":3,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d}]}`, tHist)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if se == nil || !se.GwBaselineLost {
		_ = st.Close()
		t.Fatalf("pre-upgrade aggregate series must be marked baseline-lost: %+v", se)
	}
	// 精确批次：同一批 100 条历史观察（完成时间 <= T）对账保留预算。
	var obs []protocol.AIGatewayIPObservation
	for i := 0; i < 100; i++ {
		obs = append(obs, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("q%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(tHist - 100 + int64(i)),
		})
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st.Close()
		t.Fatalf("precise reconciliation of unchanged historical batch must keep 100: %+v", res.Rows)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 重启后旧版聚合快照回退（聚合不变 100）：播种基线为 prev，增量 0。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now.Add(time.Minute))
	res = st2.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st2.Close()
		t.Fatalf("unchanged legacy fallback after precise reconciliation must keep 100 (200 forbidden): %+v", res.Rows)
	}
	if !res.Rows[0].Approximate {
		_ = st2.Close()
		t.Fatalf("series must stay approximate: %+v", res.Rows[0])
	}
}

// TestAIGatewayLegacyRecentOnlyIPReconciles 验收 R2-P1-02（R11 反例 D）：旧 Agent
// 可上报 recent_requests 中出现但被有界聚合 IP 列表（ClientIPs）省略的 IP。历史
// 聚合序列（lifetime 100、LastSeen=T、估算器丢失）后旧版轮询：10 条重叠 recent
// 观察（<= T）针对 ClientIPs 中不存在的 IP A。预覆盖范围含 recent-only IP：A 的
// count-only 边界照常重建，重叠 recent 观察对账，lifetime 保持 100（而非 101）。
func TestAIGatewayLegacyRecentOnlyIPReconciles(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	tHist := now.Unix() - 600
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":3,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d}]}`, tHist)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if se == nil || !se.GwBaselineLost {
		_ = st.Close()
		t.Fatalf("pre-upgrade aggregate series must be marked baseline-lost: %+v", se)
	}
	// 10 条重叠 recent 观察（<= T）；ClientIPs 省略 10.0.0.1（仅含无关 IP）。
	var rr []protocol.AIGatewayRequestSample
	for i := 0; i < 10; i++ {
		rr = append(rr, protocol.AIGatewayRequestSample{
			RequestID: fmt.Sprintf("rr%d", i), ClientIP: "10.0.0.1", Status: 200,
			PromptTokens: 5, CompletionTokens: 3, FinishedAtUnix: float64(tHist - 10 + int64(i)),
		})
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: rr,
		ClientIPs:      []protocol.AIGatewayClientIPStat{{IP: "10.0.0.9", Requests: 50}},
	}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st.Close()
		t.Fatalf("recent-only IP overlapping historical aggregate must reconcile (100, not 101): %+v", res.Rows)
	}
	st.mu.Lock()
	var bCount uint64
	for _, b := range st.gwAggBoundary["n1|svc|gw|10.0.0.1"] {
		bCount += b.Count
	}
	se = st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if bCount != 90 {
		_ = st.Close()
		t.Fatalf("recent-only overlap must consume historical budget (90 left, got %d)", bCount)
	}
	if se == nil || se.GwBaselineLost || !se.Approximate {
		_ = st.Close()
		t.Fatalf("series must stay approximate with flag cleared: %+v", se)
	}
}

// TestAIGatewayContinuousSnapshotFingerprintRefresh 验收 R10-P1-02：网关活跃队列
// 持续不变的精确快照（[A,B] 重复轮询 >24h）刷新去重指纹收录时间；维护（过期裁剪）
// 与重启后指纹不随 24h 保留期过期，后续轮询不重计（lifetime 保持 2，而非 4/6）。
func TestAIGatewayContinuousSnapshotFingerprintRefresh(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	// t0 距真实当前 23h：首次收录在真实时间裁剪下存活；轮询跨 t0+24h 保留边界。
	t0 := now.Add(-23 * time.Hour)
	st := newAIIPStatsStore(dir)
	gw := &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		gwObs("A", "10.0.0.1", t0.Unix(), 200),
		gwObs("B", "10.0.0.1", t0.Unix()-1, 503),
	}}
	st.ingestGatewayService("n1", "svc", gw, t0)
	// 持续轮询（队列不变）跨 24h 保留边界：刷新收录时间。
	st.ingestGatewayService("n1", "svc", gw, t0.Add(24*time.Hour))
	fpA := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "A", float64(t0.Unix()), 200)
	st.mu.Lock()
	gotTS := st.gatewaySeen[fpA]
	// 维护：t0+25h 时刻裁剪（首观察后 25h）。未刷新的收录时间 t0 已过期，
	// 刷新后的 t0+24h 存活。
	st.trimExpiredLocked(t0.Add(25 * time.Hour))
	_, survived := st.gatewaySeen[fpA]
	st.mu.Unlock()
	if gotTS != t0.Add(24*time.Hour).Unix() {
		_ = st.Close()
		t.Fatalf("continuously observed fingerprint must refresh recorded time: want %d got %d", t0.Add(24*time.Hour).Unix(), gotTS)
	}
	if !survived {
		_ = st.Close()
		t.Fatal("refreshed fingerprint must survive retention trimming")
	}
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("continuous polling must not inflate lifetime: %+v", res.Rows)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 重启后再轮询：经持久化指纹去重，lifetime 保持 2。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	st2.ingestGatewayService("n1", "svc", gw, t0.Add(25*time.Hour))
	res = st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("continuously observed requests must not be recounted after expiry (2, not 4/6): %+v", res.Rows)
	}
}

// TestAIGatewayRecentOnlyThenAggregateAfterRestart 验收 R2-P1-02（R12 反例 E）：
// 历史聚合序列（lifetime 100、LastSeen=T、估算器丢失）后旧版轮询：10 条重叠
// recent 观察（<= T）针对被 ClientIPs 省略的 IP（recent-only）。预覆盖重建
// count-only 边界并重叠对账（lifetime 保持 100、剩余预算 90）；recent-only IP
// 不进入聚合循环，lostConservative 无从消费，预覆盖 pass 以当前聚合总量播种
// gwEvictedBaseline。重启后同一 IP 以未变化聚合（100）返回 ClientIPs：以播种
// 基线为 prev，增量 0，lifetime 保持 100（而非 200）。
// TestAIGatewayPreciseOnlyThenLegacySameSnapshot 验收 R2-P1-02（R12 反例 F）：
// 全新精确-only 网关序列（无历史迁移、GwBaselineLost 恒 false）接受 100 条唯一
// 精确观察（lifetime 100），每条被接受的观察同步推进聚合回退基线（无高水位/
// 淘汰基线时以当前 lifetime 播种 gwEvictedBaseline）。旧版快照报告同样 100 累计
// 请求（另含 10 条已指纹化的 recent 请求，去重不贡献 covered）：以播种基线为
// prev，增量 0，lifetime 保持 100（而非 200）。
func TestAIGatewayPreciseOnlyThenLegacySameSnapshot(t *testing.T) {
	now := time.Now()
	st := newAIIPStatsStore(t.TempDir())
	defer func() { _ = st.Close() }()
	var obs []protocol.AIGatewayIPObservation
	for i := 0; i < 100; i++ {
		obs = append(obs, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("p%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(now.Unix() - 200 + int64(i)),
		})
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st.Close()
		t.Fatalf("precise-only lifetime: %+v", res.Rows)
	}
	if res.Rows[0].Approximate {
		_ = st.Close()
		t.Fatalf("precise-only series must stay precise: %+v", res.Rows[0])
	}
	// 旧版快照：同样 100 累计 + 10 条已指纹化 recent 请求（p0..p9 去重）。
	var rr []protocol.AIGatewayRequestSample
	for i := 0; i < 10; i++ {
		rr = append(rr, protocol.AIGatewayRequestSample{
			RequestID: fmt.Sprintf("p%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(now.Unix() - 200 + int64(i)),
		})
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: rr,
		ClientIPs:      []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now.Add(time.Minute))
	res = st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st.Close()
		t.Fatalf("unchanged legacy snapshot after precise-only series must keep 100 (200 forbidden): %+v", res.Rows)
	}
}

// TestAIGatewayPreciseNewTrafficThenLegacyFallback 验收 R2-P1-02（R12 反例 G）：
// 反例 C 扩展。历史聚合 100（估算器丢失）→ 首批 100 条精确观察（<= LastSeen）
// 对账（count-only 边界 + 播种淘汰基线 100）→ 10 条真正新精确观察（> LastSeen）
// 正常计数（lifetime 110），每条被接受的观察同步推进播种基线（100 -> 110）。
// 重启后旧版聚合快照报告同样 110：以推进后的基线为 prev，增量 0，lifetime 保持
// 110（而非 120）。
func TestAIGatewayPreciseNewTrafficThenLegacyFallback(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	tHist := now.Unix() - 600
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":3,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d}]}`, tHist)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	// 首批 100 条历史精确观察（完成时间 <= LastSeen）对账保留预算。
	var obs []protocol.AIGatewayIPObservation
	for i := 0; i < 100; i++ {
		obs = append(obs, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("q%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(tHist - 100 + int64(i)),
		})
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now)
	// 10 条真正新精确观察（> LastSeen）正常计数。
	var obs2 []protocol.AIGatewayIPObservation
	for i := 0; i < 10; i++ {
		obs2 = append(obs2, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("n%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(tHist + 10 + int64(i)),
		})
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs2}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 110 {
		_ = st.Close()
		t.Fatalf("historical reconcile + new precise traffic must reach 110: %+v", res.Rows)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 重启后旧版聚合快照报告同样 110：推进后的基线为 prev，增量 0。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 110}},
	}, now.Add(2*time.Minute))
	res = st2.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 110 {
		_ = st2.Close()
		t.Fatalf("legacy fallback after new precise traffic must keep 110 (120 forbidden): %+v", res.Rows)
	}
}

// TestAIGatewayNewRecentOnlyThenAggregate 验收 R2-P1-02（R13 反例 I）：新出现的
// recent-only IP（旧 Agent 独立限长，recent 中合法存在但被 ClientIPs Top-N 省略）
// recent 接受后以当前 lifetime 播种淘汰基线并随文档持久化。重启后 X 因聚合计数
// 增长重进 Top 32（聚合 2）：recent a1 去重、a2 新接受（lifetime 2），聚合增量以
// 播种基线为 prev 并经 covered 扣减，lifetime 保持 2（而非 3）。
func TestAIGatewayNewRecentOnlyThenAggregate(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	// 轮询 1：X（10.0.0.8）仅 1 条 recent 请求；ClientIPs 省略 X（仅含无关 IP）。
	st := newAIIPStatsStore(dir)
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "a1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(now.Unix() - 5)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.9", Requests: 7}},
	}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 1 {
		_ = st.Close()
		t.Fatalf("recent-only first poll lifetime: %+v", res.Rows)
	}
	st.mu.Lock()
	bl, blOK := st.gwEvictedBaseline["n1|svc|gw|10.0.0.8"]
	st.mu.Unlock()
	if !blOK || bl.Counts.Requests != 1 {
		_ = st.Close()
		t.Fatalf("accepted recent-only IP must seed the evicted baseline: %+v", bl)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 轮询 2（重启）：X 重进 Top 32（聚合 2）；recent a1 去重 + a2 新接受。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "a1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(now.Unix() - 5)},
			{RequestID: "a2", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(now.Unix() - 4)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.8", Requests: 2},
			{IP: "10.0.0.9", Requests: 7},
		},
	}, now.Add(time.Minute))
	res = st2.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st2.Close()
		t.Fatalf("recent-only IP re-entering aggregate Top-N must not double-count overlap (2, not 3): %+v", res.Rows)
	}
}

// TestAIGatewayPreciseBaselineEvictionSameSecond 验收 R13-P1-01：精确-only 序列的
// 回退淘汰基线被全局上限裁剪（序列存活）时置 GwPreciseLostBaseline（而非
// GwBaselineLost）：不存在历史未指纹聚合请求，不得创建 count-only 对账预算。
// 同一完成秒的独立精确观察 B（不同 request ID）正常计数（lifetime 1 -> 2），
// 指纹照常登记，回退基线随新观察重新播种后标记清除。历史聚合序列（approximate）
// 的基线裁剪仍走 GwBaselineLost 对账预算路径。
func TestAIGatewayPreciseBaselineEvictionSameSecond(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	dir := t.TempDir()
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "a1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now)
	// 淘汰基线填满至上限并加入更新的占位条目：目标键（最旧）必被首先裁剪。
	st.mu.Lock()
	for i := 0; i < maxAIGatewayHighWater; i++ {
		st.gwEvictedBaseline[aiHWTestKey(200000+i)] = aiGatewayHWEntry{
			Counts: aiIPBucketCounts{Requests: uint64(i + 1)}, UpdatedAt: now.Unix() + 10,
		}
	}
	st.trimGatewayEvictedBaselineLocked()
	_, blOK := st.gwEvictedBaseline["n1|svc|gw|10.0.0.8"]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.8"}]
	st.mu.Unlock()
	if blOK {
		t.Fatal("target precise fallback baseline must be capacity-evicted")
	}
	if se == nil || se.GwBaselineLost || !se.GwPreciseLostBaseline || !se.Approximate {
		t.Fatalf("precise-only baseline eviction must mark GwPreciseLostBaseline (not budget-creating GwBaselineLost): %+v", se)
	}
	// 同秒独立观察 B（完成秒与 A 相同，request ID 不同）：必须正常计数。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "b1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("baseline eviction must not swallow a distinct same-second precise observation (2, not 1): %+v", res.Rows)
	}
	fpB := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "b1", float64(tSec), 200)
	st.mu.Lock()
	_, fpOK := st.gatewaySeen[fpB]
	se2 := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.8"}]
	st.mu.Unlock()
	if !fpOK {
		t.Fatal("B fingerprint must be registered")
	}
	if se2 == nil || se2.GwPreciseLostBaseline {
		t.Fatalf("fallback baseline reseeding must clear the loss marker: %+v", se2)
	}
	// 历史聚合序列（approximate=true）的基线裁剪仍置 GwBaselineLost（对账预算路径）。
	dir2 := t.TempDir()
	st2 := newAIIPStatsStore(dir2)
	defer func() { _ = st2.Close() }()
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.9", Requests: 50}},
	}, now)
	st2.mu.Lock()
	e := st2.gwHighWater["n1|svc|gw|10.0.0.9"]
	e.UpdatedAt = now.Unix() - aiGatewayHWRetentionSec - 10
	st2.gwHighWater["n1|svc|gw|10.0.0.9"] = e
	// 占位基线必须有对应存活序列（trimExpiredLocked 的保留时间刷新循环删除无
	// 序列条目）；目标键字典序最先，同时间戳下必被首先裁剪。
	for i := 0; i < maxAIGatewayHighWater; i++ {
		ip := aiHWTestIP(400000 + i)
		st2.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: ip}] = &aiIPSeries{
			Requests: uint64(i + 1), UpdatedAt: now.Unix(),
		}
		st2.gwEvictedBaseline[aiHWTestKey(400000+i)] = aiGatewayHWEntry{
			Counts: aiIPBucketCounts{Requests: uint64(i + 1)}, UpdatedAt: now.Unix() + 10,
		}
	}
	st2.trimExpiredLocked(now)
	_, blOK2 := st2.gwEvictedBaseline["n1|svc|gw|10.0.0.9"]
	se3 := st2.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.9"}]
	st2.mu.Unlock()
	if blOK2 {
		_ = st2.Close()
		t.Fatal("aggregate-history baseline must be capacity-evicted")
	}
	if se3 == nil || !se3.GwBaselineLost || se3.GwPreciseLostBaseline {
		_ = st2.Close()
		t.Fatalf("aggregate-history baseline eviction must use the GwBaselineLost budget path: %+v", se3)
	}
}
