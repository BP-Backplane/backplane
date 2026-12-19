package master

// S2 Round-3 审计回归测试：P1-04（迁移边界对账全部计数维度与桶贡献、时间界限）、
// R2-P1-02（估计器保留完整性：来源守卫、过期标记、快照先裁剪）、
// R3-P1-02（指纹格式版本化与旧格式有界兼容过渡）。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// TestAIGatewayBoundaryReconcilesAllDimensions 验收 P1-04（R3）：聚合-only 迁移
// 边界对账全部计数维度（请求/错误/token）与桶贡献，含时间界限（晚于边界记录时间
// 完成的新流量正常计数）、重启与部分重叠批次。审计场景（10 条聚合 + 2 条 recent）
// 升级后 lifetime 与滚动窗口均收敛到 10/2/100/50，不出现 18 的窗口重计。
func TestAIGatewayBoundaryReconcilesAllDimensions(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	// 旧版轮询：聚合 10 条（含错误与 token），recent 仅带 2 条指纹 → 8 条聚合-only。
	gw := &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, PromptTokens: 30, CompletionTokens: 10, FinishedAtUnix: float64(now.Unix() - 9)},
			{RequestID: "r2", ClientIP: "10.0.0.1", Status: 500, PromptTokens: 20, CompletionTokens: 5, FinishedAtUnix: float64(now.Unix() - 8)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.1", Requests: 10, Errors: 2, PromptTokens: 100, CompletionTokens: 50},
		},
	}
	st1 := newAIIPStatsStore(dir)
	st1.ingestGatewayService("n1", "svc", gw, now)
	st1.mu.Lock()
	bs := st1.gwAggBoundary["n1|svc|gw|10.0.0.1"]
	st1.mu.Unlock()
	if len(bs) != 1 {
		st1.Close()
		t.Fatalf("boundary must be a single bucket entry: %+v", bs)
	}
	b := bs[0]
	if b.Count != 8 || b.Errors != 1 || b.PromptTokens != 50 || b.CompletionTokens != 35 || b.CreatedAt != now.Unix() {
		st1.Close()
		t.Fatalf("boundary must carry all aggregate-only dimensions: %+v", b)
	}
	res := st1.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 10 || res.Rows[0].Errors != 2 || res.Rows[0].PromptTokens != 100 || res.Rows[0].CompletionTokens != 50 {
		st1.Close()
		t.Fatalf("legacy aggregate lifetime: %+v", res.Rows)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 升级重启：边界全维度从盘恢复。
	st2 := newAIIPStatsStore(dir)
	st2.mu.Lock()
	bs2 := st2.gwAggBoundary["n1|svc|gw|10.0.0.1"]
	st2.mu.Unlock()
	if len(bs2) != 1 {
		st2.Close()
		t.Fatalf("boundary must persist as single entry: %+v", bs2)
	}
	b2 := bs2[0]
	if b2.Count != 8 || b2.Errors != 1 || b2.PromptTokens != 50 || b2.CompletionTokens != 35 {
		st2.Close()
		t.Fatalf("boundary must persist all dimensions across restart: %+v", b2)
	}
	// 精确批次第一部分（r3..r8，部分重叠后重启）：r1/r2 指纹去重，r3..r8 对账边界。
	mkObs := func(rid string, status, pt, ct int, finished int64) protocol.AIGatewayIPObservation {
		return protocol.AIGatewayIPObservation{RequestID: rid, ClientIP: "10.0.0.1", Status: status, PromptTokens: pt, CompletionTokens: ct, FinishedAtUnix: float64(finished)}
	}
	batch1 := []protocol.AIGatewayIPObservation{
		mkObs("r3", 200, 10, 5, now.Unix()-7),
		mkObs("r4", 200, 10, 5, now.Unix()-6),
		mkObs("r5", 500, 10, 5, now.Unix()-5),
		mkObs("r6", 200, 5, 5, now.Unix()-4),
		mkObs("r7", 200, 5, 5, now.Unix()-3),
		mkObs("r8", 200, 5, 5, now.Unix()-2),
	}
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: batch1}, now.Add(time.Minute))
	res = st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 10 || res.Rows[0].Errors != 2 || res.Rows[0].PromptTokens != 100 || res.Rows[0].CompletionTokens != 50 {
		st2.Close()
		t.Fatalf("partial reconcile lifetime must stay 10/2/100/50: %+v", res.Rows)
	}
	res = st2.query(nil, aiIPQueryFilter{Window: "1h"}, 0)
	if res.TotalReqs != 10 || res.Rows[0].Errors != 2 || res.Rows[0].PromptTokens != 100 || res.Rows[0].CompletionTokens != 50 {
		st2.Close()
		t.Fatalf("partial reconcile rolling window must not double-count: %+v", res.Rows)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 重启后收尾（r9/r10 耗尽边界）+ 时间界限外的真正新流量（r11 完成时间晚于
	// 边界记录时间，不得消耗历史覆盖，正常计数）。
	st3 := newAIIPStatsStore(dir)
	defer st3.Close()
	st3.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		mkObs("r9", 200, 5, 5, now.Unix()-1),
		mkObs("r10", 200, 0, 0, now.Unix()),
		mkObs("n1x", 200, 0, 0, now.Unix()+30),
	}}, now.Add(2*time.Minute))
	st3.mu.Lock()
	leftQ := st3.gwAggBoundary["n1|svc|gw|10.0.0.1"]
	st3.mu.Unlock()
	if len(leftQ) != 0 {
		t.Fatal("boundary must be exhausted after full reconcile")
	}
	res = st3.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 11 || res.Rows[0].Errors != 2 || res.Rows[0].PromptTokens != 100 || res.Rows[0].CompletionTokens != 50 {
		t.Fatalf("final lifetime must be 11/2/100/50: %+v", res.Rows)
	}
	if !res.Rows[0].Approximate {
		t.Fatalf("reconciled series must stay approximate: %+v", res.Rows[0])
	}
	res = st3.query(nil, aiIPQueryFilter{Window: "1h"}, 0)
	if res.TotalReqs != 11 {
		t.Fatalf("final rolling window must equal lifetime here: %+v", res.Rows)
	}
	// Case A（P1-04/R4）：实际 f194b78 升级文档——边界只有 {k,c}，无桶元数据/
	// 记录时间。count-only 边界消费时聚合贡献已覆盖滚动窗口，观察自身桶贡献
	// 不得重复计入：lifetime 与滚动窗口均保持 10（旧实现滚动窗口变 18）。
	dirA := t.TempDir()
	mA := now.Unix() - 120
	legacyDoc := fmt.Sprintf(`{"version":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.9","requests":10,"last_seen_unix":%d,"approximate":true,"min":{"%d":{"r":10}},"hour":{"%d":{"r":10}}}],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.9","r":10,"u":%d}],"gw_agg_boundary":[{"k":"n1|svc|gw|10.0.0.9","c":8}]}`,
		mA, mA, mA, now.Unix())
	if err := os.WriteFile(filepath.Join(dirA, "ai-ip-stats.json"), []byte(legacyDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	stA := newAIIPStatsStore(dirA)
	stA.mu.Lock()
	qA := stA.gwAggBoundary["n1|svc|gw|10.0.0.9"]
	stA.mu.Unlock()
	if len(qA) != 1 || !qA[0].LegacyCountOnly || qA[0].Count != 8 {
		stA.Close()
		t.Fatalf("f194b78 count-only boundary must load as legacy: %+v", qA)
	}
	var obsA []protocol.AIGatewayIPObservation
	for i := 3; i <= 10; i++ {
		obsA = append(obsA, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("a%d", i), ClientIP: "10.0.0.9", Status: 200,
			PromptTokens: 10, CompletionTokens: 5, FinishedAtUnix: float64(now.Unix() - 60 + int64(i-3)),
		})
	}
	stA.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obsA}, now)
	res = stA.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 10 {
		stA.Close()
		t.Fatalf("count-only reconcile lifetime must stay 10: %+v", res.Rows)
	}
	res = stA.query(nil, aiIPQueryFilter{Window: "1h"}, 0)
	if res.TotalReqs != 10 {
		stA.Close()
		t.Fatalf("count-only reconcile must not inflate rolling window (18 = double-count): %+v", res.Rows)
	}
	if err := stA.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// Case B（P1-04/R4）：多聚合桶（分钟 A=5、分钟 B=1）按桶分条记录；对账后
	// 滚动总数 6（旧实现单边界只指向分钟 B，滚动总数变 10）。
	dirB := t.TempDir()
	minA := minuteKey(now.Unix()) - 180
	minB := minuteKey(now.Unix()) - 60
	stB := newAIIPStatsStore(dirB)
	stB.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.2", Requests: 5}},
	}, time.Unix(minA+59, 0))
	stB.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.2", Requests: 6}},
	}, time.Unix(minB+59, 0))
	stB.mu.Lock()
	qB := stB.gwAggBoundary["n1|svc|gw|10.0.0.2"]
	stB.mu.Unlock()
	if len(qB) != 2 || qB[0].Count != 5 || qB[0].MinuteAt != minA || qB[1].Count != 1 || qB[1].MinuteAt != minB {
		stB.Close()
		t.Fatalf("aggregate buckets must be tracked per minute: %+v", qB)
	}
	var obsB []protocol.AIGatewayIPObservation
	for i := 0; i < 5; i++ {
		obsB = append(obsB, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("b%d", i), ClientIP: "10.0.0.2", Status: 200,
			FinishedAtUnix: float64(minA + 10 + int64(i)),
		})
	}
	obsB = append(obsB, protocol.AIGatewayIPObservation{
		RequestID: "b5", ClientIP: "10.0.0.2", Status: 200, FinishedAtUnix: float64(minB + 10),
	})
	stB.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obsB}, now)
	stB.mu.Lock()
	leftB := len(stB.gwAggBoundary["n1|svc|gw|10.0.0.2"])
	stB.mu.Unlock()
	if leftB != 0 {
		stB.Close()
		t.Fatalf("both bucket entries must be exhausted: %d", leftB)
	}
	res = stB.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 6 {
		stB.Close()
		t.Fatalf("multi-bucket lifetime must be 6: %+v", res.Rows)
	}
	res = stB.query(nil, aiIPQueryFilter{Window: "1h"}, 0)
	if res.TotalReqs != 6 {
		stB.Close()
		t.Fatalf("multi-bucket rolling total must be 6 (not 10): %+v", res.Rows)
	}
}

// TestAIGatewayEstimatorRetentionR3 验收 R2-P1-02（R3）：代理序列淘汰不得误删
// 同 IP 网关估计器；过期估计器删除时幸存序列标记估算不完整且窗口查询 partial；
// 落盘快照在保留期裁剪之后生成（被裁剪状态不随本次写盘存活）。
func TestAIGatewayEstimatorRetentionR3(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	st := newAIIPStatsStore(dir)
	defer st.Close()
	st.mu.Lock()
	for i := 0; i < maxAIIPStatsPerService; i++ {
		st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceProxy, IP: aiHWTestIP(i)}] =
			&aiIPSeries{Requests: uint64(i + 1), UpdatedAt: now.Unix()}
	}
	st.gwHighWater["n1|svc|gw|10.0.0.0"] = aiGatewayHWEntry{Counts: aiIPBucketCounts{Requests: 5}, UpdatedAt: now.Unix()}
	st.gwAggBoundary["n1|svc|gw|10.0.0.0"] = []aiGatewayAggBoundaryEntry{{Count: 3, CreatedAt: now.Unix(), MinuteAt: minuteKey(now.Unix()), HourAt: hourKey(now.Unix())}}
	// 过期高水位：对应存活网关序列须标记估算不完整。
	st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.5"}] = &aiIPSeries{
		Requests: 3, UpdatedAt: now.Unix(),
		Minute: map[int64]aiIPBucketCounts{minuteKey(now.Unix()): {Requests: 3}},
		Hour:   map[int64]aiIPBucketCounts{hourKey(now.Unix()): {Requests: 3}},
	}
	st.gwHighWater["n1|svc|gw|10.0.0.5"] = aiGatewayHWEntry{
		Counts: aiIPBucketCounts{Requests: 3}, UpdatedAt: now.Unix() - aiGatewayHWRetentionSec - 10,
	}
	st.mu.Unlock()
	// 代理序列上限淘汰（量最小者 i=0 = 10.0.0.0）：同 IP 的网关估计器不得被误删。
	st.record("n1|svc", "10.8.8.8", now)
	st.mu.Lock()
	st.trimExpiredLocked(now)
	_, hwOK := st.gwHighWater["n1|svc|gw|10.0.0.0"]
	_, bOK := st.gwAggBoundary["n1|svc|gw|10.0.0.0"]
	se5 := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.5"}]
	st.mu.Unlock()
	if !hwOK || !bOK {
		t.Fatalf("proxy-series eviction must not drop gateway estimator: hw=%v boundary=%v", hwOK, bOK)
	}
	if se5 == nil || !se5.Approximate {
		t.Fatalf("expired high-watermark must mark surviving series approximate: %+v", se5)
	}
	res := st.query(nil, aiIPQueryFilter{Window: "1h"}, 0)
	if !res.Partial {
		t.Fatalf("window query must reflect estimator loss as partial: %+v", res)
	}
	// 快照先裁剪：过期高水位不得出现在本次落盘文档中。
	st.persist()
	raw, err := os.ReadFile(filepath.Join(dir, "ai-ip-stats.json"))
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	var doc aiIPStatsFileDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	for _, hw := range doc.GatewayHighWater {
		if hw.Key == "n1|svc|gw|10.0.0.5" {
			t.Fatal("snapshot must be built after retention trimming")
		}
	}
}

// TestAIGatewayFingerprintV1UpgradeCompat 验收 R3-P1-02：升级前以旧格式（%.0f
// 取整）收录的去重指纹在兼容期内继续对同观察去重（不因格式变化重计），旧格式
// 条目以 "|1" 标记随文档持久化并有界过期；V2 全精度指纹的亚秒区分不丢失。
func TestAIGatewayFingerprintV1UpgradeCompat(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	base := now.Add(-time.Hour)
	o1 := protocol.AIGatewayIPObservation{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.25}
	o2 := protocol.AIGatewayIPObservation{RequestID: "r2", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.75}
	// 以升级前实现生成旧格式指纹 fixture（纯哈希条目 = 无格式标记的旧文档）。
	fp1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", o1.FinishedAtUnix, 200)
	fp2 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r2", o2.FinishedAtUnix, 200)
	doc := fmt.Sprintf(`{"version":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":2,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d"]}`,
		base.Unix(), fp1, base.Unix(), fp2, base.Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st1 := newAIIPStatsStore(dir)
	st1.mu.Lock()
	if len(st1.gatewaySeenV1) != 2 {
		st1.mu.Unlock()
		st1.Close()
		t.Fatalf("legacy fingerprints must load into V1 compat set: %+v", st1.gatewaySeenV1)
	}
	st1.mu.Unlock()
	// 重放同一批观察（V2 %g 指纹与旧格式不同）：V1 兼容去重，不得重计；
	// 历史 V1 条目命中即消费删除。
	st1.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{o1, o2}}, now)
	res := st1.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		st1.Close()
		t.Fatalf("legacy fingerprints must dedup after format change: %+v", res.Rows)
	}
	st1.mu.Lock()
	v1Left := len(st1.gatewaySeenV1)
	st1.mu.Unlock()
	if v1Left != 0 {
		st1.Close()
		t.Fatalf("historical V1 entries must be consumed on match: %d", v1Left)
	}
	// 亚秒区分不丢失：同 request ID 不同亚秒完成时间是两条观察。
	st1.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r3", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 2.25},
		{RequestID: "r3", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 2.75},
	}}, now)
	// R3-P1-02/R4：两条 V2 完成时间不同（T+0.10 / T+0.20，%.0f 同取整为 T）
	// 的观察必须都作为独立 V2 观察接受：新观察不写入 V1 集合，同秒取整不得
	// 误判重复。
	st1.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r4", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.10},
		{RequestID: "r4", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.20},
	}}, now)
	res = st1.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 6 {
		st1.Close()
		t.Fatalf("same-second-rounded V2 observations must both be accepted: %+v", res.Rows)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 再次重启：V1 兼容集合只保留升级前的历史条目（两条 fixture 条目已命中
	// 消费，新接受观察不写入）。
	st2 := newAIIPStatsStore(dir)
	defer st2.Close()
	st2.mu.Lock()
	if len(st2.gatewaySeenV1) != 0 {
		st2.mu.Unlock()
		t.Fatalf("V1 compat set must only retain unconsumed historical entries: %+v", st2.gatewaySeenV1)
	}
	st2.mu.Unlock()
	// 兼容期内重放全部观察：全部经 V2 集合去重。
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{o1, o2,
		{RequestID: "r3", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 2.25},
		{RequestID: "r3", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 2.75},
		{RequestID: "r4", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.10},
		{RequestID: "r4", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.20},
	}}, now.Add(time.Minute))
	res = st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 6 {
		t.Fatalf("V1/V2 fingerprints must dedup across restart: %+v", res.Rows)
	}
	// V1 兼容集合有界：过期条目随保留期淘汰（过渡期结束后旧观察可重新接受）。
	st2.mu.Lock()
	st2.gatewaySeenV1["deadbeefdeadbeef"] = now.Unix() - aiGatewaySeenRetentionSec - 10
	st2.trimExpiredLocked(now)
	v1Len := len(st2.gatewaySeenV1)
	st2.mu.Unlock()
	if v1Len != 0 {
		t.Fatalf("V1 compat set must expire within retention: %d", v1Len)
	}
}

// TestAIGatewayEvictedBaselinePreventsReplay 验收 R2-P1-02（R4）：存活高水位
// 条目被全局上限裁剪（序列存活）后，未变化的后续聚合（100 -> 100）以最后观测
// 总量为基线，增量 0，lifetime 保持 100 而非 200；基线随文档持久化并由存活
// 条目接管；真正的计数器归零重置基线，其后聚合整体计为新流量。
func TestAIGatewayEvictedBaselinePreventsReplay(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	st := newAIIPStatsStore(dir)
	defer st.Close()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now)
	// 上限裁剪：10.0.0.1 为最旧条目，填满上限后触发裁剪。
	st.mu.Lock()
	e1 := st.gwHighWater["n1|svc|gw|10.0.0.1"]
	e1.UpdatedAt = now.Unix() - 10000
	st.gwHighWater["n1|svc|gw|10.0.0.1"] = e1
	for i := 2; i <= maxAIGatewayHighWater+1; i++ {
		st.gwHighWater[aiHWTestKey(i)] = aiGatewayHWEntry{
			Counts:    aiIPBucketCounts{Requests: uint64(i + 1)},
			UpdatedAt: now.Unix() - 9000 + int64(i),
		}
	}
	st.trimExpiredLocked(now)
	_, hwOK := st.gwHighWater["n1|svc|gw|10.0.0.1"]
	bl, blOK := st.gwEvictedBaseline["n1|svc|gw|10.0.0.1"]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if hwOK {
		t.Fatal("oldest high-watermark must be trimmed by cap")
	}
	if !blOK || bl.Counts.Requests != 100 {
		t.Fatalf("evicted estimator must retain baseline: %+v", bl)
	}
	if se == nil || !se.Approximate {
		t.Fatalf("surviving series must be marked approximate: %+v", se)
	}
	// 未变化聚合轮询：100 -> 100 增量 0，lifetime 保持 100（不是 200）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 100 {
		t.Fatalf("unchanged aggregate after eviction must not replay: %+v", res.Rows)
	}
	st.mu.Lock()
	_, blGone := st.gwEvictedBaseline["n1|svc|gw|10.0.0.1"]
	st.mu.Unlock()
	if blGone {
		t.Fatal("live high-water entry must take over the baseline")
	}
	// 真正的计数器归零：基线与高水位归零，其后聚合整体计为新流量。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 0}},
	}, now.Add(2*time.Minute))
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 5}},
	}, now.Add(3*time.Minute))
	res = st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 105 {
		t.Fatalf("counter reset must recount: %+v", res.Rows)
	}
}
