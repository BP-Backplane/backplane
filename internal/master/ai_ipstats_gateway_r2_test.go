package master

// S2 Round-2 审计回归测试：P1-04（聚合-only 迁移边界对账）、P1-06（旧版轮询
// 单事务、指纹亚秒精度、归零重置代际）、R2-P1-02（高水位估计器有界化）。

import (
	"fmt"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// TestAIGatewayAggBoundaryUpgradeReconcile 验收 P1-04：聚合覆盖超出 recent 覆盖
// 时，升级首批精确观察逐条对账迁移边界，总量不重计；边界随文档持久化（重启
//
//	between versions），耗尽后新观察正常计数。
func TestAIGatewayAggBoundaryUpgradeReconcile(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	// 旧版轮询：聚合 10 条，recent 仅带 2 条指纹 → 8 条聚合-only。
	gw := &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(now.Unix() - 9)},
			{RequestID: "r2", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(now.Unix() - 8)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.1", Requests: 10, LastSeenUnix: now.Unix()},
		},
	}
	st1 := newAIIPStatsStore(dir)
	st1.ingestGatewayService("n1", "svc", gw, now)
	if got := aiAggBoundaryTotal(st1, "n1|svc|gw|10.0.0.1"); got != 8 {
		_ = st1.Close()
		t.Fatalf("aggregate-only boundary must be 8, got %d", got)
	}
	res := st1.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 10 {
		_ = st1.Close()
		t.Fatalf("legacy aggregate count: %+v", res.Rows)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 版本升级（重启）：边界从盘恢复。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	if got := aiAggBoundaryTotal(st2, "n1|svc|gw|10.0.0.1"); got != 8 {
		t.Fatalf("boundary must persist across restart, got %d", got)
	}
	// 精确批次包含同样 10 条请求（r1/r2 指纹去重，r3..r10 对账边界）。
	var obs []protocol.AIGatewayIPObservation
	for i := 1; i <= 10; i++ {
		obs = append(obs, protocol.AIGatewayIPObservation{
			RequestID:      fmt.Sprintf("r%d", i),
			ClientIP:       "10.0.0.1",
			FinishedAtUnix: float64(now.Unix() - int64(10-i)),
			Status:         200,
		})
	}
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now.Add(time.Minute))
	res = st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 10 {
		t.Fatalf("upgrade batch must reconcile to 10, got %+v", res.Rows)
	}
	if got := aiAggBoundaryTotal(st2, "n1|svc|gw|10.0.0.1"); got != 0 {
		t.Fatalf("boundary must be exhausted, got %d", got)
	}
	// 边界耗尽后的新精确观察正常计数。
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r11", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix()), Status: 200},
	}}, now.Add(2*time.Minute))
	res = st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 11 {
		t.Fatalf("post-boundary observation must count: %+v", res.Rows)
	}
}

// TestAIGatewayLegacyPollSingleTransaction 验收 P1-06：旧版轮询的去重、高水位、
// 计数、代际在同一事务提交。轮询后立即 Close（最终落盘）再重启重放同一快照：
// 高水位与指纹都已在盘上，不产生中间态重计。
func TestAIGatewayLegacyPollSingleTransaction(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	gw := &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "rr1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(now.Unix() - 5)},
			{RequestID: "rr2", ClientIP: "10.0.0.1", Status: 500, FinishedAtUnix: float64(now.Unix() - 4)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.1", Requests: 10, Errors: 2, LastSeenUnix: now.Unix()},
			{IP: "10.0.0.2", Requests: 3, LastSeenUnix: now.Unix()},
		},
	}
	st1 := newAIIPStatsStore(dir)
	st1.ingestGatewayService("n1", "svc", gw, now)
	if err := st1.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	// 重启后重放同一快照：recent 去重 + 高水位从盘恢复 → 无重计。
	st2.ingestGatewayService("n1", "svc", gw, now.Add(time.Minute))
	res := st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 13 {
		t.Fatalf("replayed legacy poll must not double-count: %+v", res.Rows)
	}
	st2.mu.Lock()
	hw1, ok1 := st2.gwHighWater["n1|svc|gw|10.0.0.1"]
	hw2, ok2 := st2.gwHighWater["n1|svc|gw|10.0.0.2"]
	st2.mu.Unlock()
	if !ok1 || hw1.Counts.Requests != 10 || !ok2 || hw2.Counts.Requests != 3 {
		t.Fatalf("high-watermarks must commit with the poll: %+v %+v", hw1, hw2)
	}
	if aiAggBoundaryTotal(st2, "n1|svc|gw|10.0.0.1") == 0 {
		// covered 扣减后 8 条聚合-only；重启重放 covered 为空但高水位已推进，
		// 边界保持 8。
		t.Fatal("aggregate-only boundary must survive restart replay")
	}
}

// TestAIGatewayFingerprintSubSecondDistinct 验收 P1-06：同 request ID 亚秒级
// 不同完成时间是不同观察，不得坍缩。
func TestAIGatewayFingerprintSubSecondDistinct(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer func() { _ = st.Close() }()
	now := time.Now()
	base := float64(now.Unix())
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "x1", ClientIP: "10.0.0.1", FinishedAtUnix: base + 0.25, Status: 200},
		{RequestID: "x1", ClientIP: "10.0.0.1", FinishedAtUnix: base + 0.75, Status: 200},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("sub-second distinct observations must not collapse: %+v", res.Rows)
	}
}

// TestAIGatewayLegacyZeroResetBumpsGeneration 验收 P1-06：全字段归零的高水位
// 重置即使增量全零也递增代际并标脏（重置不静默丢失）。
func TestAIGatewayLegacyZeroResetBumpsGeneration(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer func() { _ = st.Close() }()
	now := time.Now()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 10, Errors: 2}},
	}, now)
	st.mu.Lock()
	genBefore := st.gen
	st.mu.Unlock()
	// 全字段归零：无增量、无 recent 变化。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 0, Errors: 0}},
	}, now.Add(time.Minute))
	st.mu.Lock()
	genAfter := st.gen
	dirty := st.dirty
	hw := st.gwHighWater["n1|svc|gw|10.0.0.1"]
	boundTotal := uint64(0)
	for _, b := range st.gwAggBoundary["n1|svc|gw|10.0.0.1"] {
		boundTotal += b.Count
	}
	seriesReq := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}].Requests
	st.mu.Unlock()
	if genAfter <= genBefore {
		t.Fatalf("zero reset must bump generation: %d -> %d", genBefore, genAfter)
	}
	if !dirty {
		t.Fatal("zero reset must mark store dirty")
	}
	if hw.Counts.Requests != 0 || hw.Counts.Errors != 0 {
		t.Fatalf("zero reset must zero high-water: %+v", hw)
	}
	if boundTotal != 0 {
		t.Fatalf("zero reset must clear boundary: %d", boundTotal)
	}
	if seriesReq != 10 {
		t.Fatalf("lifetime counts must survive reset: %d", seriesReq)
	}
}

func aiHWTestKey(i int) string {
	return fmt.Sprintf("n1|svc|gw|10.%d.%d.%d", i/65536, (i/256)%256, i%256)
}

func aiHWTestIP(i int) string {
	return fmt.Sprintf("10.%d.%d.%d", i/65536, (i/256)%256, i%256)
}

// aiAggBoundaryTotal 返回键的聚合迁移边界队列请求数合计（调用方无需持锁）。
func aiAggBoundaryTotal(st *aiIPStatsStore, key string) uint64 {
	st.mu.Lock()
	defer st.mu.Unlock()
	var total uint64
	for _, b := range st.gwAggBoundary[key] {
		total += b.Count
	}
	return total
}

// TestAIGatewayHighWaterBoundedExpiryAndApproximate 验收 R2-P1-02：高水位估计器
// 受过期策略与全局上限约束；被裁剪高水位对应的存活序列标记估算不完整。
func TestAIGatewayHighWaterBoundedExpiryAndApproximate(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer func() { _ = st.Close() }()
	now := time.Now()
	st.mu.Lock()
	total := maxAIGatewayHighWater + 50
	for i := 0; i < total; i++ {
		st.gwHighWater[aiHWTestKey(i)] = aiGatewayHWEntry{
			Counts:    aiIPBucketCounts{Requests: uint64(i + 1)},
			UpdatedAt: now.Unix() - int64(i),
		}
	}
	// 过期条目（超过保留期）。
	st.gwHighWater["n1|svc|gw|192.0.2.1"] = aiGatewayHWEntry{
		Counts: aiIPBucketCounts{Requests: 7}, UpdatedAt: now.Unix() - aiGatewayHWRetentionSec - 100,
	}
	// 被上限裁剪键（i=total-25）对应的存活序列：裁剪后须标 approximate。
	trimmedKey := aiHWTestKey(total - 25)
	seriesKey := aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: aiHWTestIP(total - 25)}
	st.data[seriesKey] = &aiIPSeries{Requests: 3, UpdatedAt: now.Unix()}
	st.gwAggBoundary[trimmedKey] = []aiGatewayAggBoundaryEntry{{Count: 2, CreatedAt: now.Unix(), MinuteAt: minuteKey(now.Unix()), HourAt: hourKey(now.Unix())}}
	st.trimExpiredLocked(now)
	hwLen := len(st.gwHighWater)
	bLen := len(st.gwAggBoundary)
	_, expiredOK := st.gwHighWater["n1|svc|gw|192.0.2.1"]
	_, trimmedOK := st.gwHighWater[trimmedKey]
	_, boundaryOK := st.gwAggBoundary[trimmedKey]
	se := st.data[seriesKey]
	st.mu.Unlock()
	if hwLen > maxAIGatewayHighWater {
		t.Fatalf("high-watermarks must respect global bound: %d", hwLen)
	}
	if expiredOK {
		t.Fatal("expired high-watermark must be removed")
	}
	if trimmedOK {
		t.Fatal("oldest high-watermark beyond bound must be trimmed")
	}
	if boundaryOK {
		t.Fatal("boundary of trimmed high-watermark must be removed")
	}
	if bLen > maxAIGatewayHighWater {
		t.Fatalf("boundaries must stay within bound: %d", bLen)
	}
	if se == nil || !se.Approximate {
		t.Fatalf("surviving series of trimmed estimator must be marked approximate: %+v", se)
	}
}

// TestAIGatewaySeriesEvictionDropsEstimator 验收 R2-P1-02：序列淘汰同步删除
// 对应高水位与迁移边界（估计器生命周期绑定序列生命周期）。
func TestAIGatewaySeriesEvictionDropsEstimator(t *testing.T) {
	st := newAIIPStatsStore(t.TempDir())
	defer func() { _ = st.Close() }()
	now := time.Now()
	st.mu.Lock()
	for i := 0; i < maxAIIPStatsPerService; i++ {
		st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: aiHWTestIP(i)}] =
			&aiIPSeries{Requests: uint64(i + 1), UpdatedAt: now.Unix()}
	}
	st.gwHighWater["n1|svc|gw|10.0.0.0"] = aiGatewayHWEntry{Counts: aiIPBucketCounts{Requests: 5}, UpdatedAt: now.Unix()}
	st.gwAggBoundary["n1|svc|gw|10.0.0.0"] = []aiGatewayAggBoundaryEntry{{Count: 3, CreatedAt: now.Unix(), MinuteAt: minuteKey(now.Unix()), HourAt: hourKey(now.Unix())}}
	st.mu.Unlock()
	// 同服务新 IP 观察触发每服务上限淘汰（量最小者 = 10.0.0.0）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "z1", ClientIP: "10.2.0.1", FinishedAtUnix: float64(now.Unix()), Status: 200},
	}}, now)
	st.mu.Lock()
	_, hwOK := st.gwHighWater["n1|svc|gw|10.0.0.0"]
	_, bOK := st.gwAggBoundary["n1|svc|gw|10.0.0.0"]
	_, seriesOK := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.0"}]
	st.mu.Unlock()
	if hwOK {
		t.Fatal("series eviction must drop its high-watermark")
	}
	if bOK {
		t.Fatal("series eviction must drop its aggregate boundary")
	}
	if seriesOK {
		t.Fatal("smallest series must be evicted")
	}
}
