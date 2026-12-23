// ai_ipstats_gateway_r3_ipv6_test.go — AI 网关高水位/计数器重置回归与 IPv6 规范化摄取/查询去重回归。
// 自 ai_ipstats_gateway_r3_test.go 纯结构拆分，测试与断言未改动。

package master

import (
	"fmt"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
	"hash/fnv"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestAIGatewayPreciseBaselineRepeatedEviction 验收 R13-P1-01（R14 重复裁剪）：
// 精确-only 序列的回退淘汰基线被全局上限裁剪 N 次（序列存活、无关历史指纹过期、
// X 键字典序最先）：来源分类用独立的 GwLegacyAggregate 标记（精确-only 序列恒
// false），第二次及后续裁剪仍置 GwPreciseLostBaseline，绝不置 GwBaselineLost、
// 不创建 count-only 对账预算。同秒完成的独立观察 C 正常计数（lifetime 3）且
// 分钟桶存在（旧实现第二次裁剪落入 GwBaselineLost 预算路径，C 被吞掉保持 2）。
func TestAIGatewayPreciseBaselineRepeatedEviction(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	dir := t.TempDir()
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	// 接受 A：精确-only，lifetime 1，回退基线以 lifetime 播种。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "a1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now)
	// 第一次裁剪：基线填满至上限并加入更新的占位条目；目标键最旧，必被首先裁剪。
	st.mu.Lock()
	for i := 0; i < maxAIGatewayHighWater; i++ {
		st.gwEvictedBaseline[aiHWTestKey(300000+i)] = aiGatewayHWEntry{
			Counts: aiIPBucketCounts{Requests: uint64(i + 1)}, UpdatedAt: now.Unix() + 10,
		}
	}
	st.trimGatewayEvictedBaselineLocked()
	_, blOK1 := st.gwEvictedBaseline["n1|svc|gw|10.0.0.8"]
	se1 := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.8"}]
	st.mu.Unlock()
	if blOK1 {
		t.Fatal("first eviction must remove the target fallback baseline")
	}
	if se1 == nil || se1.GwBaselineLost || !se1.GwPreciseLostBaseline || se1.GwLegacyAggregate {
		_ = st.Close()
		t.Fatalf("first eviction: precise-only series must use GwPreciseLostBaseline: %+v", se1)
	}
	// 接受 B（同完成秒、不同 request ID）：正常计数，基线重新播种，标记清除。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "b1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("B must count normally after the first eviction: %+v", res.Rows)
	}
	// 第二次裁剪：新一轮占位条目（键不重叠）再次填满并触发上限裁剪。
	st.mu.Lock()
	for i := 0; i < maxAIGatewayHighWater; i++ {
		st.gwEvictedBaseline[aiHWTestKey(500000+i)] = aiGatewayHWEntry{
			Counts: aiIPBucketCounts{Requests: uint64(i + 1)}, UpdatedAt: now.Unix() + 10,
		}
	}
	st.trimGatewayEvictedBaselineLocked()
	_, blOK2 := st.gwEvictedBaseline["n1|svc|gw|10.0.0.8"]
	se2 := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.8"}]
	st.mu.Unlock()
	if blOK2 {
		t.Fatal("second eviction must remove the reseeded target baseline")
	}
	if se2 == nil || se2.GwBaselineLost || !se2.GwPreciseLostBaseline || se2.GwLegacyAggregate {
		_ = st.Close()
		t.Fatalf("repeated eviction must stay on the precise-only path (no GwBaselineLost budget): %+v", se2)
	}
	// 接受独立观察 C（完成于 B 的同一 Unix 秒）：必须正常计数且桶贡献存在。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "c1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now)
	res = st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("C must count normally after repeated evictions (3, not 2): %+v", res.Rows)
	}
	res = st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "1h"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("C bucket contribution must be present in the rolling window: %+v", res.Rows)
	}
	st.mu.Lock()
	se3 := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.8"}]
	st.mu.Unlock()
	if se3 != nil && se3.GwBaselineLost {
		_ = st.Close()
		t.Fatal("repeated precise-only evictions must never set GwBaselineLost")
	}
	boundTotal := aiAggBoundaryTotal(st, "n1|svc|gw|10.0.0.8")
	if boundTotal != 0 {
		_ = st.Close()
		t.Fatalf("repeated precise-only evictions must never create a reconcile budget: %d", boundTotal)
	}
}

// TestAIGatewayHighWaterRecentOnlyOmissionReentry 验收 R2-P1-02（R15 反例 L）：
// 存在活动高水位时，被 ClientIPs（聚合 Top-32）省略的 IP 的每条已接受 recent-only
// 观察逐条推进高水位（requests/errors/双 token 全维度并刷新 UpdatedAt）：X 以聚合
// 重进 Top-32 时 prev 为已推进值，聚合增量经 covered 扣减为 0，lifetime 3（旧实现
// 高水位停在 1，聚合增量 2 只扣本次 covered 的 1，lifetime 4）。
func TestAIGatewayHighWaterRecentOnlyOmissionReentry(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	tSec := now.Unix() - 30
	// 轮询 1：X（10.0.0.8）聚合 1（recent a1 重叠，covered 扣减），高水位 = 1。
	st := newAIIPStatsStore(dir)
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "a1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.8", Requests: 1},
			{IP: "10.0.0.9", Requests: 2},
		},
	}, now)
	st.mu.Lock()
	hw1 := st.gwHighWater["n1|svc|gw|10.0.0.8"]
	st.mu.Unlock()
	if hw1.Counts.Requests != 1 {
		_ = st.Close()
		t.Fatalf("poll 1 high-water must be 1: %+v", hw1)
	}
	// 轮询 2：X 新增请求 a2；ClientIPs 省略 X（聚合 Top-32 截断，旧 Agent 独立
	// 限长可合法产生）。高水位必须推进到 2（旧实现 hasHW 分支完全跳过更新）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "a1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec)},
			{RequestID: "a2", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec + 1)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.9", Requests: 4},
		},
	}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("poll 2 recent-only acceptance lifetime: %+v", res.Rows)
	}
	st.mu.Lock()
	hw2 := st.gwHighWater["n1|svc|gw|10.0.0.8"]
	st.mu.Unlock()
	if hw2.Counts.Requests != 2 {
		_ = st.Close()
		t.Fatalf("accepted recent-only observation must advance the active high-water mark (2, not 1): %+v", hw2)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 轮询 3（重启）：X 以聚合 3 重进 Top-32；a1/a2 去重、a3 新接受。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "a1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec)},
			{RequestID: "a2", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec + 1)},
			{RequestID: "a3", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec + 2)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.8", Requests: 3},
			{IP: "10.0.0.9", Requests: 4},
		},
	}, now.Add(2*time.Minute))
	res = st2.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st2.Close()
		t.Fatalf("high-water re-entry after Top-32 omission must yield lifetime 3 (not 4): %+v", res.Rows)
	}
}

// TestAIGatewayReconciledAggregateBaselineEvictionCountsNormally 验收 R13-P1-01
// （R15）：聚合边界外的历史聚合请求 A 经精确重放对账耗尽（边界耗尽即清除
// GwLegacyAggregate），高水位 7 天过期转入回退基线；期间精确重放 A 仅刷新指纹不
// 刷新高水位。99,999 条无关回退基线占满上限后接受新精确观察 B，再加入 1 条无关
// 基线触发容量裁剪（X 最旧必被裁剪）：分类为精确-only（GwPreciseLostBaseline，
// 非 GwBaselineLost），同秒完成的独立观察 C 正常计数（lifetime 3，分钟桶存在）。
// 旧实现 GwLegacyAggregate 持续为 true，裁剪置 GwBaselineLost，C 被全 lifetime
// count-only 预算吞掉（lifetime 2，无桶贡献）。
func TestAIGatewayReconciledAggregateBaselineEvictionCountsNormally(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	// 内存 store（无 data-dir）：不启动 30s 周期 flush ticker。带 data-dir 时
	// ticker 的 writeSnapshot -> trimExpiredLocked(time.Now()) 会在填充与容量
	// 裁剪之间把无对应存活序列的填充基线全部删除（基线保留期循环按序列存活
	// 过滤），len(gwEvictedBaseline) 跌回个位数，容量裁剪成为无操作，X 基线
	// 存活（全量 -race 负载下 ticker 落入窗口即 flake）。
	// 轮询 1（旧版）：X（10.0.0.8）聚合 1（请求 a1，在 10 条展示 recent 之外），
	// recent 全部属于无关 IP 10.0.0.9。
	var rr []protocol.AIGatewayRequestSample
	for i := 0; i < 10; i++ {
		rr = append(rr, protocol.AIGatewayRequestSample{
			RequestID: fmt.Sprintf("rr%d", i), ClientIP: "10.0.0.9", Status: 200,
			FinishedAtUnix: float64(tSec - 10 + int64(i)),
		})
	}
	st := newAIIPStatsStore("")
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: rr,
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.8", Requests: 1},
			{IP: "10.0.0.9", Requests: 10},
		},
	}, now)
	boundTotal := aiAggBoundaryTotal(st, "n1|svc|gw|10.0.0.8")
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.8"}]
	st.mu.Unlock()
	if se == nil || se.Requests != 1 || !se.GwLegacyAggregate || boundTotal != 1 {
		_ = st.Close()
		t.Fatalf("legacy aggregate seed: series=%+v boundary=%d", se, boundTotal)
	}
	// 重放 A（精确，完成于边界记录时间内）：对账耗尽边界，GwLegacyAggregate 清除。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "a1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now)
	st.mu.Lock()
	se = st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.8"}]
	st.mu.Unlock()
	if se == nil || se.Requests != 1 || se.GwLegacyAggregate {
		_ = st.Close()
		t.Fatalf("reconciled aggregate must clear aggregate provenance: %+v", se)
	}
	if left := aiAggBoundaryTotal(st, "n1|svc|gw|10.0.0.8"); left != 0 {
		_ = st.Close()
		t.Fatalf("boundary must be exhausted: %d", left)
	}
	// 7 天过期：高水位时间戳回拨，期间精确重放 A 仅刷新指纹（不刷新高水位）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "a1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now.Add(time.Minute))
	st.mu.Lock()
	hw := st.gwHighWater["n1|svc|gw|10.0.0.8"]
	hw.UpdatedAt = now.Unix() - aiGatewayHWRetentionSec - 10
	st.gwHighWater["n1|svc|gw|10.0.0.8"] = hw
	st.trimExpiredLocked(now)
	st.mu.Unlock()
	// 占满上限：99,999 条无关回退基线（X 的基线时间戳置为最旧，裁剪时必首先被删；
	// B 的接受会把 X 基线刷新到 now+120，此处显式回拨）。
	st.mu.Lock()
	for i := 0; i < maxAIGatewayHighWater-1; i++ {
		st.gwEvictedBaseline[aiHWTestKey(600000+i)] = aiGatewayHWEntry{
			Counts: aiIPBucketCounts{Requests: uint64(i + 1)}, UpdatedAt: now.Unix() + 10,
		}
	}
	blX := st.gwEvictedBaseline["n1|svc|gw|10.0.0.8"]
	blX.UpdatedAt = now.Unix()
	st.gwEvictedBaseline["n1|svc|gw|10.0.0.8"] = blX
	st.mu.Unlock()
	// 接受新精确观察 B（完成于 tSec+0.10）：正常计数，回退基线同步推进。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "b1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec) + 0.10},
	}}, now.Add(2*time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("B must count normally after high-water expiry: %+v", res.Rows)
	}
	// 加入 1 条无关基线并执行容量裁剪：X 基线时间戳回拨为最旧（B 的接受已把它
	// 刷新到 now+120），排序最先，必被首先裁剪；分类为精确-only。
	st.mu.Lock()
	st.gwEvictedBaseline[aiHWTestKey(700000)] = aiGatewayHWEntry{
		Counts: aiIPBucketCounts{Requests: 1}, UpdatedAt: now.Unix() + 10,
	}
	blX = st.gwEvictedBaseline["n1|svc|gw|10.0.0.8"]
	blX.UpdatedAt = now.Unix()
	st.gwEvictedBaseline["n1|svc|gw|10.0.0.8"] = blX
	st.trimGatewayEvictedBaselineLocked()
	_, blOK := st.gwEvictedBaseline["n1|svc|gw|10.0.0.8"]
	se = st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.8"}]
	st.mu.Unlock()
	if blOK {
		_ = st.Close()
		t.Fatal("target fallback baseline must be capacity-evicted")
	}
	if se == nil || se.GwBaselineLost || !se.GwPreciseLostBaseline || se.GwLegacyAggregate {
		_ = st.Close()
		t.Fatalf("fully reconciled aggregate history must classify as precise-only: %+v", se)
	}
	// 接受独立观察 C（完成于 B 的同一 Unix 秒）：必须正常计数且桶贡献存在。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "c1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec) + 0.20},
	}}, now.Add(3*time.Minute))
	res = st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("C must count normally after reconciled-history eviction (3, not 2): %+v", res.Rows)
	}
	res = st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "1h"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("C bucket contribution must be present in the rolling window: %+v", res.Rows)
	}
	st.mu.Lock()
	se = st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.8"}]
	st.mu.Unlock()
	// C 的接受以当前 lifetime 重新播种回退基线并清除 GwPreciseLostBaseline；
	// 关键断言：GwBaselineLost 不得重建（count-only 预算路径）。
	if se == nil || se.GwBaselineLost {
		_ = st.Close()
		t.Fatalf("reconciled history must never recreate the baseline-lost budget: %+v", se)
	}
	if left := aiAggBoundaryTotal(st, "n1|svc|gw|10.0.0.8"); left != 0 {
		_ = st.Close()
		t.Fatalf("no count-only budget must be created: %d", left)
	}
}

// TestAIGatewayFmt6SyntheticV1SameSecondRefreshedV2DistinctBAccepted 验收
// R3-P1-02（R16 反例 G / R17 反例 G'）：8c7dac1 合成双写（H_A|T|1 与独立 V2_A 配对，
// "req-1" / 503 / T+0.15）的 V2_A 被 5815697/fb292c1 重复收录刷新到更晚秒 V，且无关
// 观察 V2_X 与 V2_A 同秒 V 收录（独立节点轮询可在同一 Unix 秒完成）。同秒孤立检查
// 因 H_A 同哈希孪生失效；R17 保守策略：maxV2Second（V）> T -> 合成候选丢弃并标
// Approximate。重放 A（V2_A 去重）后，亚秒区分的 B（T+0.25，取整指纹仍 H_A，兼容
// 条目已丢弃）必须接受（lifetime 2）。
func TestAIGatewayFmt6SyntheticV1SameSecondRefreshedV2DistinctBAccepted(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	tSec := base.Unix()
	v := tSec + 3600 // V2_A 刷新收录秒，V2_X 同秒收录（T < V）
	dir := t.TempDir()
	fpV2a := aiGatewayFingerprint("n1", "svc", "10.0.0.7", "req-1", float64(tSec)+0.15, 503)   // V2_A（刷新到 V）
	fpV1a := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "req-1", float64(tSec)+0.15, 503) // H_A（取整到 T）
	fpV2x := aiGatewayFingerprint("n2", "other", "10.9.9.9", "req-2", float64(v)+0.5, 503)     // V2_X（与 V2_A 同秒 V）
	if fpV1a == fpV2a || fpV1a == fpV2x || fpV2a == fpV2x {
		t.Fatal("fixture requires distinct hashes")
	}
	// 73a0e3c 写出的 fmt=6 文档：H_A|T + H_A|T|1（合成候选）+ V2_A|V + V2_X|V。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1","%s|%d"]}`,
		tSec, fpV2a, v, fpV1a, tSec, fpV1a, tSec, fpV2x, v)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	_, v2aOK := st.gatewaySeen[fpV2a]
	_, v2xOK := st.gatewaySeen[fpV2x]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.7"}]
	st.mu.Unlock()
	if v1Len != 0 {
		_ = st.Close()
		t.Fatalf("synthetic H_A|T|1 with same-second refreshed V2 must be dropped on fmt=6 load: %d", v1Len)
	}
	if !v2aOK || !v2xOK {
		_ = st.Close()
		t.Fatal("V2_A and same-second V2_X must survive upgrade")
	}
	if se == nil || !se.Approximate {
		_ = st.Close()
		t.Fatalf("fmt=6 synthetic provenance ambiguity must mark series approximate: %+v", se)
	}
	// 重放 A（T+0.15，V2_A 去重）+ 亚秒区分的 B（T+0.25，取整指纹仍 H_A，兼容条目
	// 已丢弃，必须接受）：lifetime 2。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "req-1", ClientIP: "10.0.0.7", Status: 503, FinishedAtUnix: float64(tSec) + 0.15},
		{RequestID: "req-1", ClientIP: "10.0.0.7", Status: 503, FinishedAtUnix: float64(tSec) + 0.25},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("same-second refreshed V2 must not suppress distinct B (lifetime 2, not 1): %+v", res.Rows)
	}
}

// TestAIGatewayStaleHighWaterUpgradeReentry 验收 R2-P1-02（R16 反例 M）：7aa4fa3
// 的 recent-only 接受不推进活动高水位，Top-32 省略期间落盘的 fmt=7 文档携带陈旧
// 活动高水位（HW=1 < 序列 lifetime=2）。升级到当前 Master（fmt=8 写出者）加载时以
// 序列 lifetime 对账陈旧高水位（HW -> 2）；聚合 X 以 3 重进 Top-32 时 a1/a2 去重、
// a3 新接受，聚合增量 1 经 covered 扣减为 0，lifetime 3（旧实现 HW 停在 1，聚合增量
// 2 只扣 covered 的 1，lifetime 4）。
// TestAIGatewayCounterResetStaleHighWaterNoUpgradeReconcile 验收 R2-P1-02（R17
// 反例 N1）：网关计数器归零重置期间 7aa4fa3 落盘的 fmt=7 文档，活动高水位停在重置点
// （HW=0，UpdatedAt=T+60），序列 lifetime=50 为重置前历史（LastSeen=T+50 不晚于 HW
// 更新时间）。加载时不得把 HW 对账到 50（旧实现无条件 max(hw, se)）：重置后 40 条聚合
// 请求以纯聚合重进 Top-32（cur=40 < 50），对账到 50 会使 prev=50、增量 0，lifetime
// 停在 50；保留 HW=0 时 prev=0、增量 40，lifetime 50 -> 90。
func TestAIGatewayCounterResetStaleHighWaterNoUpgradeReconcile(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	tSec := now.Unix() - 120
	// 7aa4fa3 落盘的 fmt=7 文档：重置前 lifetime=50（LastSeen=T+50），计数器在 T+60
	// 归零（HW=0，UpdatedAt=T+60）。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.8","requests":50,"approximate":true,"last_seen_unix":%d}],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.8","r":0,"u":%d}]}`,
		tSec+50, tSec+60)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	hw := st.gwHighWater["n1|svc|gw|10.0.0.8"]
	st.mu.Unlock()
	if hw.Counts.Requests != 0 {
		_ = st.Close()
		t.Fatalf("counter-reset high-water (LastSeen <= UpdatedAt) must NOT be reconciled to lifetime (0, not 50): %+v", hw)
	}
	// 重置后 40 条聚合请求以纯聚合重进 Top-32（无 recent 重叠）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.8", Requests: 40}},
	}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 90 {
		_ = st.Close()
		t.Fatalf("counter-reset stale high-water must count post-reset aggregate (90, not 50): %+v", res.Rows)
	}
}

// TestAIGatewayQueueTurnoverStaleHighWaterNoUpgradeReconcile 验收 R2-P1-02（R17
// 反例 N2）：普通 100 请求队列轮转，7aa4fa3 落盘的 fmt=7 文档高水位停在旧聚合轮询
// （HW=1，UpdatedAt=T20），序列 lifetime=20 全为 recent-only 累计（LastSeen=T10 不晚于
// HW 更新时间）。加载时不得把 HW 对账到 20：后续聚合以 cur=20 重进，对账到 20 使
// prev=20、增量 0，lifetime 停在 20；保留 HW=1 时增量 19，lifetime 20 -> 39。
func TestAIGatewayQueueTurnoverStaleHighWaterNoUpgradeReconcile(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	t10 := now.Unix() - 100 // 序列最后观察时间（recent-only 累计结束）
	t20 := now.Unix() - 30  // 高水位最后一次聚合更新（轮转后停在 1）
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.8","requests":20,"approximate":true,"last_seen_unix":%d}],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.8","r":1,"u":%d}]}`,
		t10, t20)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	hw := st.gwHighWater["n1|svc|gw|10.0.0.8"]
	st.mu.Unlock()
	if hw.Counts.Requests != 1 {
		_ = st.Close()
		t.Fatalf("queue-turnover high-water (LastSeen <= UpdatedAt) must NOT be reconciled to lifetime (1, not 20): %+v", hw)
	}
	// 聚合以 cur=20 重进 Top-32（无 recent 重叠）：增量 19。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.8", Requests: 20}},
	}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 39 {
		_ = st.Close()
		t.Fatalf("queue-turnover stale high-water must count the post-turnover aggregate delta (39, not 20): %+v", res.Rows)
	}
}

// TestAIGatewayFmt6PureV1MultiPollCarryoverSurvives 验收 R3-P1-02（R18 反例 F'）：
// 纯 V1 携带 fmt=6 文档，多轮轮询（T1 处 H1|T + H1|T|1，T2 处 H2|T + H2|T|1，
// T1 < T2，0 条 V2 指纹）。旧实现 maxV2Second 把无标记 V1 孪生（T2）计入，
// T2 > T1 误杀早秒候选 H1|T1|1 并把干净序列标 Approximate。修复后 maxV2Second
// 只计孤立无标记条目（此处不存在），两个候选都保留在 gatewaySeenV1，Approximate
// 保持 false；重放两条历史观察经 V1 兼容集合去重，lifetime 保持 2。
func TestAIGatewayFmt6PureV1MultiPollCarryoverSurvives(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	t1 := base.Unix()
	t2 := t1 + 3600
	dir := t.TempDir()
	fp1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g1", float64(t1)+0.20, 200)
	fp2 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g2", float64(t2)+0.20, 200)
	if fp1 == fp2 {
		t.Fatal("fixture requires distinct hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":2,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d|1","%s|%d","%s|%d|1"]}`,
		t2, fp1, t1, fp1, t1, fp2, t2, fp2, t2)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	_, v1a := st.gatewaySeenV1[fp1]
	_, v1b := st.gatewaySeenV1[fp2]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.7"}]
	st.mu.Unlock()
	if !v1a || !v1b {
		_ = st.Close()
		t.Fatalf("pure V1 multi-poll carryover must survive fmt=6 load: g1=%v g2=%v", v1a, v1b)
	}
	if se == nil || se.Approximate {
		_ = st.Close()
		t.Fatalf("pure V1 multi-poll carryover must not mark the series approximate: %+v", se)
	}
	// 重放两条历史观察（g1@T1+0.20、g2@T2+0.20）：V1 兼容集合去重，lifetime 保持 2。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g1", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(t1) + 0.20},
		{RequestID: "g2", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(t2) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.7", Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("pure V1 multi-poll carryover must stay deduplicated (2, not 3): %+v", res.Rows)
	}
	st.mu.Lock()
	v1Left := len(st.gatewaySeenV1)
	st.mu.Unlock()
	if v1Left != 0 {
		_ = st.Close()
		t.Fatal("historical V1 entries must be consumed on match")
	}
}

// TestAIGatewayCounterResetRecentOnlyStaleHighWaterNoAbsorb 验收 R2-P1-02（R18
// 反例 N1'）：网关计数器归零重置期间 7aa4fa3 落盘的 fmt=7 文档，活动高水位停在
// 重置点（HW=0，UpdatedAt=T+60），lifetime=51 = 重置前 50（分钟桶在 hw.UpdatedAt
// 所在分钟之前）+ 重置后 recent-only 1（T+70，分钟桶严格晚于该分钟）。旧实现
// se.LastSeen > hw.UpdatedAt 整体 lifetime 对账把 HW 吞到 51：重置后 40 条聚合
// cur<51 缩水增量 0，lifetime 停在 51（丢 39）。修复后 HW 仅以严格晚于 hwMin 的
// 分钟桶推进（0+1=1），聚合增量 39，lifetime 51+39=90。
func TestAIGatewayCounterResetRecentOnlyStaleHighWaterNoAbsorb(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	hwMin := minuteKey(now.Unix() - 120)
	tReset := hwMin + 30 // 重置点（与 hw.UpdatedAt 同分钟）
	tPre := hwMin - 30   // 重置前最后观察（上一分钟，50 条）
	tPost := hwMin + 90  // 重置后 recent-only（下一分钟，1 条）
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.8","requests":51,"approximate":true,"last_seen_unix":%d,"min":{"%d":{"r":50},"%d":{"r":1}}}],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.8","r":0,"u":%d}]}`,
		tPost, minuteKey(tPre), minuteKey(tPost), tReset)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	hw := st.gwHighWater["n1|svc|gw|10.0.0.8"]
	st.mu.Unlock()
	if hw.Counts.Requests != 1 {
		_ = st.Close()
		t.Fatalf("counter-reset high-water with pre-reset minute buckets must advance only by post-hwMin buckets (1, not 51): %+v", hw)
	}
	// 重置后 40 条聚合请求以纯聚合重进 Top-32（无 recent 重叠）：增量 39。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.8", Requests: 40}},
	}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 90 {
		_ = st.Close()
		t.Fatalf("counter-reset recent-only stale high-water must count post-reset aggregate (90, not 51): %+v", res.Rows)
	}
}

// TestAIGatewayQueueTurnoverRecentOnlyStaleHighWaterNoAbsorb 验收 R2-P1-02（R18
// 反例 N2'）：普通 100 请求队列轮转，7aa4fa3 落盘的 fmt=7 文档高水位停在轮转后
// 聚合（HW=1，UpdatedAt=T20），lifetime=21 = 轮转前 20（分钟桶在 hw.UpdatedAt
// 所在分钟之前）+ 轮转后 recent-only 1（T+25 分钟，严格晚于该分钟）。旧实现
// se.LastSeen > hw.UpdatedAt 整体 lifetime 对账把 HW 吞到 21：后续聚合 cur=20
// 缩水增量 0，lifetime 停在 21（丢 18）。修复后 HW 仅以晚分钟桶推进（1+1=2），
// 聚合增量 18，lifetime 21+18=39。
func TestAIGatewayQueueTurnoverRecentOnlyStaleHighWaterNoAbsorb(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	hwMin := minuteKey(now.Unix() - 60)
	t20 := hwMin + 30   // 高水位最后一次聚合更新（轮转后停在 1）
	tTurn := hwMin - 30 // 轮转前最后观察（上一分钟，20 条）
	tRec := hwMin + 90  // 轮转后 recent-only（下一分钟，1 条）
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.8","requests":21,"approximate":true,"last_seen_unix":%d,"min":{"%d":{"r":20},"%d":{"r":1}}}],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.8","r":1,"u":%d}]}`,
		tRec, minuteKey(tTurn), minuteKey(tRec), t20)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	hw := st.gwHighWater["n1|svc|gw|10.0.0.8"]
	st.mu.Unlock()
	if hw.Counts.Requests != 2 {
		_ = st.Close()
		t.Fatalf("queue-turnover high-water with pre-turnover minute buckets must advance only by post-hwMin buckets (2, not 21): %+v", hw)
	}
	// 聚合以 cur=20 重进 Top-32（无 recent 重叠）：增量 18。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.8", Requests: 20}},
	}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 39 {
		_ = st.Close()
		t.Fatalf("queue-turnover recent-only stale high-water must count the post-turnover aggregate delta (39, not 21): %+v", res.Rows)
	}
}

// TestAIGatewayCounterResetEqualAggregateStaleHighWaterNoOverAdvance 验收
// R21-P1-07（R20-P1-02 重置等量变体）：计数器归零重置后等量聚合，7aa4fa3 落盘的
// fmt=7 文档：M-15 聚合-only 观察 10（分钟桶 M-60），M+1 全零聚合重置 HW（HW=0），
// M+15 重置后聚合-only 观察 10（分钟桶 M，与 hw.UpdatedAt=M+15 同秒，HW=10）。
// GatewaySeen 为空（无任何 recent-only 观察）：Minute[M] 桶即 M+15 更新 HW 的聚合
// 自身贡献，已被 HW 吸收。旧实现 se.LastSeen == hw.UpdatedAt 且 pre(10) <= HW(10)
// 即吸收 curMin(10)，HW 推进到 20：M+30 重置后聚合 20 重进 Top-32 时增量 20-20=0，
// lifetime 停在 20（丢重置后增量 10）。修复后无严格晚于 hw.UpdatedAt 的指纹收录秒
// 时 curMin 不吸收（HW 停 10），聚合增量 10，lifetime 20+10=30。
func TestAIGatewayCounterResetEqualAggregateStaleHighWaterNoOverAdvance(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	m := minuteKey(now.Unix() - 120)
	// 7aa4fa3 落盘的 fmt=7 文档：重置前聚合 10（M-60 桶）+ 重置后聚合 10（M 桶），
	// HW=10 更新于 M+15（与序列 LastSeen 同秒），GatewaySeen 为空。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":20,"approximate":true,"last_seen_unix":%d,"min":{"%d":{"r":10},"%d":{"r":10}}}],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.1","r":10,"u":%d}]}`,
		m+15, m-60, m, m+15)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	hw := st.gwHighWater["n1|svc|gw|10.0.0.1"]
	st.mu.Unlock()
	if hw.Counts.Requests != 10 {
		_ = st.Close()
		t.Fatalf("reset-then-equal-aggregate high-water must not absorb the already-absorbed hwMin bucket (10, not 20): %+v", hw)
	}
	// M+30 重置后聚合增长到 20：增量 10。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 20}},
	}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 30 {
		_ = st.Close()
		t.Fatalf("reset-then-equal-aggregate must count the post-reset delta (30, not 20): %+v", res.Rows)
	}
}

// TestAIGatewayIPv6CanonicalIngestQueryDedup 验收 R21-P1-08：展开 IPv6 摄取后
// 规范形态入序列键/指纹，压缩形态精确 IP 查询命中，同 request_id 压缩形态重放
// 去重（合并 lifetime 1）。旧实现以原始字符串入键/指纹：查询 0 命中，重放落入
// 另一序列 lifetime 2。
func TestAIGatewayIPv6CanonicalIngestQueryDedup(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 30
	dir := t.TempDir()
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	expanded := "2001:0db8:0000:0000:0000:0000:0000:0001"
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		IPObservations: []protocol.AIGatewayIPObservation{
			{RequestID: "r1", ClientIP: expanded, Status: 200, FinishedAtUnix: float64(tSec)},
		},
	}, now)
	st.mu.Lock()
	_, ok := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "2001:db8::1"}]
	st.mu.Unlock()
	if !ok {
		_ = st.Close()
		t.Fatal("expanded IPv6 must be canonicalized into the series key")
	}
	res := st.query(nil, aiIPQueryFilter{IP: "2001:db8::1", Window: "all"}, 0)
	if res.TotalReqs != 1 {
		_ = st.Close()
		t.Fatalf("canonical IP query must match the expanded-ingest series (1, not 0): %+v", res.Rows)
	}
	// 同 request_id 以压缩形态重放：指纹一致，去重，合并 lifetime 保持 1。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		IPObservations: []protocol.AIGatewayIPObservation{
			{RequestID: "r1", ClientIP: "2001:db8::1", Status: 200, FinishedAtUnix: float64(tSec)},
		},
	}, now)
	res = st.query(nil, aiIPQueryFilter{IP: "2001:db8::1", Window: "all"}, 0)
	if res.TotalReqs != 1 {
		_ = st.Close()
		t.Fatalf("replay with compressed form must deduplicate (1, not 2): %+v", res.Rows)
	}
}

// TestAIGatewayLegacyNonCanonicalIPSeriesMerged 验收 R21-P1-08：loadDoc 将非规范
// 遗留键规范化后合并（展开 IPv6 与压缩形态同键），高水位键同步规范化。
func TestAIGatewayLegacyNonCanonicalIPSeriesMerged(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	m := minuteKey(tSec)
	dir := t.TempDir()
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":8,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"2001:0db8:0000:0000:0000:0000:0000:0001","requests":2,"last_seen_unix":%d,"min":{"%d":{"r":2}}},{"node_id":"n1","service_id":"svc","source":"gateway","ip":"2001:db8::1","requests":3,"last_seen_unix":%d,"min":{"%d":{"r":3}}}],"gw_high_water":[{"k":"n1|svc|gw|2001:0db8:0000:0000:0000:0000:0000:0001","r":2,"u":%d}]}`,
		tSec, m, tSec+30, m+60, tSec+30)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	merged := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "2001:db8::1"}]
	hw := st.gwHighWater["n1|svc|gw|2001:db8::1"]
	nSeries := 0
	for k := range st.data {
		if k.Source == protocol.AIIPSourceGateway && k.IP == "2001:db8::1" {
			nSeries++
		}
	}
	st.mu.Unlock()
	if merged == nil || merged.Requests != 5 {
		_ = st.Close()
		t.Fatalf("noncanonical legacy series must merge into one canonical series (5, not 2/3): %+v", merged)
	}
	if nSeries != 1 {
		_ = st.Close()
		t.Fatalf("merged forms must collapse into a single series key: %d", nSeries)
	}
	if hw.Counts.Requests != 2 {
		_ = st.Close()
		t.Fatalf("high-water key must be canonicalized: %+v", hw)
	}
	res := st.query(nil, aiIPQueryFilter{IP: "2001:db8::1", Window: "all"}, 0)
	if res.TotalReqs != 5 {
		_ = st.Close()
		t.Fatalf("merged series must be queryable by canonical IP (5): %+v", res.Rows)
	}
}

// TestAIGatewayStaleHighWaterUnrelatedSeriesFingerprintNoOverAdvance 验收
// R22-P1-08（R21-P1-07 跨序列变体）：与
// TestAIGatewayCounterResetEqualAggregateStaleHighWaterNoOverAdvance 同构的
// fmt=7 文档（重置前聚合 10 + 重置后聚合 10，HW=10 更新于 M+15 == LastSeen，
// GatewaySeen 原本为空），另加独立网关序列 B 与其一条真正 V2 指纹（收录秒
// M+20 > hw.UpdatedAt）。旧实现以文档级 maxSeenSecond 判定：B 的晚秒指纹为
// 序列 A 充当 recent-only 证据，curMin(10) 被吸收，HW 推进到 min(10+10, 20)=20，
// M+30 聚合 20 重进 Top-32 时增量 20-20=0，lifetime 停在 20（丢重置后增量 10）。
// 修复后多网关序列文档中晚秒指纹不归属本序列（FNV 哈希无 request ID 不可逐条
// 归属），curMin 不吸收，聚合增量 10，lifetime 30。
// TestAIGatewayNonCanonicalIPv6LegacyFingerprintReplayDedup 验收 R22-P1-09：
// a5c923f 时代以原始展开 IPv6 串哈希的 fmt=8 文档（单条精确观察 r1，序列键
// 规范化为 2001:db8::1），升级后重放同一观察：旧持久化指纹 H(展开 IP, r1, T, 200)
// 与新指纹 H(规范 IP, r1, T, 200) 不匹配，精确-only 序列无聚合对账边界时
// lifetime 2。修复后加载时非规范 IP 序列标记 GwLegacyAggregate + Approximate
// 并播种 count-only 对账边界（CreatedAt = LastSeen = T），r1@T 经边界对账
// （1 -> 0），lifetime 保持 1。
func TestAIGatewayNonCanonicalIPv6LegacyFingerprintReplayDedup(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 120
	dir := t.TempDir()
	expanded := "2001:0db8:0000:0000:0000:0000:0000:0001"
	fpRaw := aiGatewayFingerprintPreStatus("n1", "svc", expanded, "r1", float64(tSec)+0.25, 200)
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":8,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"%s","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d"]}`,
		expanded, tSec, fpRaw, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "2001:db8::1"}]
	st.mu.Unlock()
	if se == nil || !se.GwLegacyAggregate || !se.Approximate {
		_ = st.Close()
		t.Fatalf("noncanonical-IP series must be marked aggregate + approximate: %+v", se)
	}
	// 重放同一观察（压缩形态 IP，同 request ID/完成时间/状态）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "2001:db8::1", Status: 200, FinishedAtUnix: float64(tSec) + 0.25},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "2001:db8::1", Window: "all"}, 0)
	if res.TotalReqs != 1 {
		_ = st.Close()
		t.Fatalf("legacy raw-IP fingerprint replay must reconcile via seeded boundary (1, not 2): %+v", res.Rows)
	}
}

// TestAIGatewayLegacyClientIPsCanonicalAliasCoalesced 验收 R22-P1-11：同一旧版
// 快照中规范形态相同的 client_ips 别名（展开/压缩 IPv6）是不相交请求，先按规范
// IP 合并计数再做高水位增量：7 + 4 同快照增量 11、HW=11、lifetime 11（旧实现
// 逐条对同一高水位处理：第一条 delta 7 / HW 7，第二条 delta 0 / HW 7，lifetime
// 停在 7）。重复同一快照不得重计。
func TestAIGatewayLegacyClientIPsCanonicalAliasCoalesced(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	mon := &protocol.AIGatewayMonitor{ClientIPs: []protocol.AIGatewayClientIPStat{
		{IP: "2001:0db8:0000:0000:0000:0000:0000:0001", Requests: 7},
		{IP: "2001:db8::1", Requests: 4},
	}}
	st.ingestGatewayService("n1", "svc", mon, now)
	st.ingestGatewayService("n1", "svc", mon, now.Add(30*time.Second))
	st.mu.Lock()
	hw := st.gwHighWater["n1|svc|gw|2001:db8::1"]
	st.mu.Unlock()
	if hw.Counts.Requests != 11 {
		_ = st.Close()
		t.Fatalf("canonical alias snapshots must coalesce into one high-watermark delta (11, not 7): %+v", hw)
	}
	res := st.query(nil, aiIPQueryFilter{IP: "2001:db8::1", Window: "all"}, 0)
	if res.TotalReqs != 11 {
		_ = st.Close()
		t.Fatalf("coalesced aliases must yield lifetime 11 (not 7): %+v", res.Rows)
	}
}

// TestAIGatewayFingerprintStatusChangeStableRequestIDDedup 验收 R22-P1-12
// （spec §2.4 / README 去重契约）：有 request ID 时请求身份 = (节点, 服务,
// request ID, 完成时间)，状态码不计入指纹。同一 r1@T 先以缺省状态 0、再以
// 最终状态 200 连续摄取：lifetime 1（旧实现指纹仅因状态码不同，lifetime 2）。
// 另验收 fmt=8 旧格式指纹（状态码计入哈希）的兼容重放去重。
func TestAIGatewayPrePR177HardcodedV1FingerprintReplayDedup(t *testing.T) {
	// 1. Pin exact pre-PR-#177 FNV-64a hash literals against aiGatewayFingerprintV1.
	const fixedTSec int64 = 1760000000
	if got := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(fixedTSec)+0.25, 200); got != "ac6f9e07d88c3e03" {
		t.Fatalf("R23-P1-06: pre-PR-#177 rid V1 hash mismatch: got %q want %q", got, "ac6f9e07d88c3e03")
	}
	if got := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "", float64(fixedTSec)+0.25, 200); got != "e27e681def4e40cc" {
		t.Fatalf("R23-P1-06: pre-PR-#177 empty-rid V1 hash mismatch: got %q want %q", got, "e27e681def4e40cc")
	}

	// 2. End-to-end gw_seen_fmt=1 load + replay within live 24h retention window.
	now := time.Now()
	tSec := now.Unix() - 60
	histFNV := func(s string) string {
		h := fnv.New64a()
		_, _ = h.Write([]byte(s))
		return fmt.Sprintf("%016x", h.Sum64())
	}
	realV1RID := histFNV(fmt.Sprintf("obs|n1|svc|10.0.0.1|r1|%d|200", tSec))
	realV1NF := histFNV(fmt.Sprintf("obs|n1|svc|10.0.0.1|nf|%d|200|%d|200", tSec, tSec))

	dir := t.TempDir()
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":1,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":2,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d"]}`,
		tSec, realV1RID, tSec, realV1NF, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.25},
		{RequestID: "", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.25},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("R23-P1-06: real pre-PR-#177 V1 hashes must deduplicate on replay (2, not 4): %+v", res.Rows)
	}
}

func TestAIGatewayLegacyCanonicalIPv6HighWaterSummedOnLoad(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	m := now.Unix() - 120
	dir := t.TempDir()
	exp := "2001:0db8:0000:0000:0000:0000:0000:0001"
	comp := "2001:db8::1"
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":%q,"requests":7,"last_seen_unix":%d,"minute":{"%d":{"r":1},"%d":{"r":6}}},{"node_id":"n1","service_id":"svc","source":"gateway","ip":%q,"requests":4,"last_seen_unix":%d,"minute":{"%d":{"r":4}}}],"gw_high_water":[{"k":"n1|svc|gw|%s","r":7,"u":%d},{"k":"n1|svc|gw|%s","r":4,"u":%d}]}`,
		exp, m+10, m-60, m, comp, m+10, m, exp, m+10, comp, m+10)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: exp, Requests: 7},
			{IP: comp, Requests: 4},
		},
	}, now)
	res := st.query(nil, aiIPQueryFilter{IP: comp, Window: "all"}, 0)
	if res.TotalReqs != 11 {
		t.Fatalf("R23-P1-07: colliding canonical IPv6 HW entries must sum on load (11, not 15/18): %+v", res.Rows)
	}
}

func TestAIGatewayNonCanonicalIPv6WithExistingBoundarySeedsRemainder(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	dir := t.TempDir()
	exp := "2001:0db8:0000:0000:0000:0000:0000:0001"
	comp := "2001:db8::1"
	fpExp := aiGatewayFingerprint("n1", "svc", exp, "r1", float64(tSec+10), 200)
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":%q,"requests":2,"last_seen_unix":%d}],"gateway_seen":["%s|%d"],"gw_agg_boundary":[{"k":"n1|svc|gw|%s","c":1,"t":%d}]}`,
		exp, tSec+10, fpExp, tSec+10, exp, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: comp, Status: 200, FinishedAtUnix: float64(tSec + 10)},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: comp, Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("R23-P1-08: non-canonical IPv6 with existing agg boundary must still seed remainder for r1@T+10 (2, not 3): %+v", res.Rows)
	}
}

func TestAIGatewayDuplicateRawKeyHighWaterLatestWins(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	m := now.Unix() - 120
	dir := t.TempDir()
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":9,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":7,"last_seen_unix":%d,"minute":{"%d":{"r":7}}}],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.1","r":7,"u":%d},{"k":"n1|svc|gw|10.0.0.1","r":7,"u":%d}]}`,
		m+10, m, m+10, m+20)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 10}},
	}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 10 {
		t.Fatalf("R24-P2-02: exact duplicate raw gw_high_water key must use latest-wins (HW=7, next=10 -> 10, not 7): %+v", res.Rows)
	}
}
