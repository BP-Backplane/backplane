package master

// S2 Round-3 审计回归测试：P1-04（迁移边界对账全部计数维度与桶贡献、时间界限）、
// R2-P1-02（估计器保留完整性：来源守卫、过期标记、快照先裁剪）、
// R3-P1-02（指纹格式版本化与旧格式有界兼容过渡）。

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"strings"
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
		_ = st1.Close()
		t.Fatalf("boundary must be a single bucket entry: %+v", bs)
	}
	b := bs[0]
	if b.Count != 8 || b.Errors != 1 || b.PromptTokens != 50 || b.CompletionTokens != 35 || b.CreatedAt != now.Unix() {
		_ = st1.Close()
		t.Fatalf("boundary must carry all aggregate-only dimensions: %+v", b)
	}
	res := st1.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 10 || res.Rows[0].Errors != 2 || res.Rows[0].PromptTokens != 100 || res.Rows[0].CompletionTokens != 50 {
		_ = st1.Close()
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
		_ = st2.Close()
		t.Fatalf("boundary must persist as single entry: %+v", bs2)
	}
	b2 := bs2[0]
	if b2.Count != 8 || b2.Errors != 1 || b2.PromptTokens != 50 || b2.CompletionTokens != 35 {
		_ = st2.Close()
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
		_ = st2.Close()
		t.Fatalf("partial reconcile lifetime must stay 10/2/100/50: %+v", res.Rows)
	}
	res = st2.query(nil, aiIPQueryFilter{Window: "1h"}, 0)
	if res.TotalReqs != 10 || res.Rows[0].Errors != 2 || res.Rows[0].PromptTokens != 100 || res.Rows[0].CompletionTokens != 50 {
		_ = st2.Close()
		t.Fatalf("partial reconcile rolling window must not double-count: %+v", res.Rows)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 重启后收尾（r9/r10 耗尽边界）+ 时间界限外的真正新流量（r11 完成时间晚于
	// 边界记录时间，不得消耗历史覆盖，正常计数）。
	st3 := newAIIPStatsStore(dir)
	defer func() { _ = st3.Close() }()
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
	// Case A（P1-04/R4/R5）：实际 f194b78 升级文档——边界只有 {k,c}，无桶元数据/
	// 记录时间；序列 lifetime 已含聚合的错误/token 维度（10/2/100/50）。消费
	// count-only 边界时历史聚合已把重叠请求的错误/token 计入 lifetime，不得重复
	// 累加：8 条精确观察（合计 1 err / 50 pt / 35 ct）消费后 lifetime 保持
	// 10/2/100/50（旧实现 10/3/150/85），滚动窗口保持 10（旧实现 18）。
	dirA := t.TempDir()
	mA := now.Unix() - 120
	legacyDoc := fmt.Sprintf(`{"version":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.9","requests":10,"errors":2,"prompt_tokens":100,"completion_tokens":50,"last_seen_unix":%d,"approximate":true,"min":{"%d":{"r":10}},"hour":{"%d":{"r":10}}}],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.9","r":10,"u":%d}],"gw_agg_boundary":[{"k":"n1|svc|gw|10.0.0.9","c":8}]}`,
		mA, mA, mA, now.Unix())
	if err := os.WriteFile(filepath.Join(dirA, "ai-ip-stats.json"), []byte(legacyDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	stA := newAIIPStatsStore(dirA)
	stA.mu.Lock()
	qA := stA.gwAggBoundary["n1|svc|gw|10.0.0.9"]
	stA.mu.Unlock()
	if len(qA) != 1 || !qA[0].LegacyCountOnly || qA[0].Count != 8 {
		_ = stA.Close()
		t.Fatalf("f194b78 count-only boundary must load as legacy: %+v", qA)
	}
	// 8 条精确观察：合计 1 错误（a3）/ 50 pt / 35 ct。
	var obsA []protocol.AIGatewayIPObservation
	obsA = append(obsA, protocol.AIGatewayIPObservation{
		RequestID: "a3", ClientIP: "10.0.0.9", Status: 500,
		PromptTokens: 20, CompletionTokens: 15, FinishedAtUnix: float64(now.Unix() - 60),
	})
	for i, tc := range [][2]int{{5, 3}, {5, 3}, {5, 3}, {5, 3}, {5, 3}, {3, 3}, {2, 2}} {
		obsA = append(obsA, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("a%d", 4+i), ClientIP: "10.0.0.9", Status: 200,
			PromptTokens: tc[0], CompletionTokens: tc[1], FinishedAtUnix: float64(now.Unix() - 59 + int64(i)),
		})
	}
	stA.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obsA}, now)
	res = stA.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 10 || res.Rows[0].Errors != 2 || res.Rows[0].PromptTokens != 100 || res.Rows[0].CompletionTokens != 50 {
		_ = stA.Close()
		t.Fatalf("count-only reconcile lifetime must stay 10/2/100/50 (not 10/3/150/85): %+v", res.Rows)
	}
	res = stA.query(nil, aiIPQueryFilter{Window: "1h"}, 0)
	if res.TotalReqs != 10 {
		_ = stA.Close()
		t.Fatalf("count-only reconcile must not inflate rolling window (18 = double-count): %+v", res.Rows)
	}
	if err := stA.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 重启：全维度与耗尽的边界从盘恢复，lifetime 不重计。
	stA2 := newAIIPStatsStore(dirA)
	defer func() { _ = stA2.Close() }()
	res = stA2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 10 || res.Rows[0].Errors != 2 || res.Rows[0].PromptTokens != 100 || res.Rows[0].CompletionTokens != 50 {
		t.Fatalf("count-only dimensions must persist across restart: %+v", res.Rows)
	}
	// Case B（P1-04/R4/R5）：多聚合桶（分钟 A=5、分钟 B=1）按桶分条记录；重启后
	// 同键 FIFO 顺序按稳定排序恢复；对账后滚动总数 6（旧实现单边界只指向分钟 B，
	// 滚动总数变 10）。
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
		_ = stB.Close()
		t.Fatalf("aggregate buckets must be tracked per minute: %+v", qB)
	}
	if err := stB.Close(); err != nil {
		t.Fatalf("close B: %v", err)
	}
	// 重启：多桶 FIFO 顺序（A 先 B 后）必须确定性恢复。
	stB = newAIIPStatsStore(dirB)
	stB.mu.Lock()
	qB = stB.gwAggBoundary["n1|svc|gw|10.0.0.2"]
	stB.mu.Unlock()
	if len(qB) != 2 || qB[0].Count != 5 || qB[0].MinuteAt != minA || qB[1].Count != 1 || qB[1].MinuteAt != minB {
		_ = stB.Close()
		t.Fatalf("multi-bucket FIFO order must survive restart deterministically: %+v", qB)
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
		_ = stB.Close()
		t.Fatalf("both bucket entries must be exhausted: %d", leftB)
	}
	res = stB.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 6 {
		_ = stB.Close()
		t.Fatalf("multi-bucket lifetime must be 6: %+v", res.Rows)
	}
	res = stB.query(nil, aiIPQueryFilter{Window: "1h"}, 0)
	if res.TotalReqs != 6 {
		_ = stB.Close()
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
	defer func() { _ = st.Close() }()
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
		_ = st1.Close()
		t.Fatalf("legacy fingerprints must load into V1 compat set: %+v", st1.gatewaySeenV1)
	}
	st1.mu.Unlock()
	// 重放同一批观察（V2 %g 指纹与旧格式不同）：V1 兼容去重，不得重计；
	// 历史 V1 条目命中即消费删除。
	st1.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{o1, o2}}, now)
	res := st1.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st1.Close()
		t.Fatalf("legacy fingerprints must dedup after format change: %+v", res.Rows)
	}
	st1.mu.Lock()
	v1Left := len(st1.gatewaySeenV1)
	st1.mu.Unlock()
	if v1Left != 0 {
		_ = st1.Close()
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
		_ = st1.Close()
		t.Fatalf("same-second-rounded V2 observations must both be accepted: %+v", res.Rows)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 再次重启：V1 兼容集合只保留升级前的历史条目（两条 fixture 条目已命中
	// 消费，新接受观察不写入）。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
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
	defer func() { _ = st.Close() }()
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

// TestAIGatewayHWExpiryBaselineSurvivesForSeries 验收 R2-P1-02（R5）：高水位按
// 保留期过期且序列存活时，淘汰基线绑定序列生命周期（保留时间随裁剪刷新），
// 不得以原（已过期）时间戳写入后立即被同一 hwCutoff 删除；未变化的后续聚合
// （100 -> 100）增量 0，lifetime 保持 100 而非 200；存活条目接管后基线删除。
func TestAIGatewayHWExpiryBaselineSurvivesForSeries(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now)
	// R6-P2-02：100 次请求已触发异步快照写（unsavedReqs >= 50）。先等待在途异步
	// 写盘结束，再做维护与断言；否则其 trimExpiredLocked（持 st.mu）与本测试的
	// 维护调用竞态，并可能掩盖待断言的过期转移。
	if err := st.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	// 高水位过期（超过 7d 保留期），对应序列存活。维护调用与状态检查同在 st.mu 内。
	st.mu.Lock()
	e := st.gwHighWater["n1|svc|gw|10.0.0.1"]
	e.UpdatedAt = now.Unix() - aiGatewayHWRetentionSec - 100
	st.gwHighWater["n1|svc|gw|10.0.0.1"] = e
	st.trimExpiredLocked(now)
	_, hwOK := st.gwHighWater["n1|svc|gw|10.0.0.1"]
	bl, blOK := st.gwEvictedBaseline["n1|svc|gw|10.0.0.1"]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if hwOK {
		t.Fatal("expired high-watermark must be removed")
	}
	if !blOK || bl.Counts.Requests != 100 {
		t.Fatalf("expired estimator must retain baseline for surviving series: %+v", bl)
	}
	if se == nil || !se.Approximate {
		t.Fatalf("surviving series must be marked approximate: %+v", se)
	}
	// 重复裁剪：只要序列存活，基线不因时间被删除。
	st.mu.Lock()
	st.trimExpiredLocked(now.Add(time.Hour))
	_, blStillOK := st.gwEvictedBaseline["n1|svc|gw|10.0.0.1"]
	st.mu.Unlock()
	if !blStillOK {
		t.Fatal("baseline must survive trimming while its series survives")
	}
	// 未变化聚合轮询：100 -> 100 增量 0，lifetime 保持 100（不是 200）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now.Add(2*time.Hour))
	if err := st.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 100 {
		t.Fatalf("unchanged aggregate after expiry must not replay: %+v", res.Rows)
	}
	st.mu.Lock()
	_, blGone := st.gwEvictedBaseline["n1|svc|gw|10.0.0.1"]
	_, hwBack := st.gwHighWater["n1|svc|gw|10.0.0.1"]
	st.mu.Unlock()
	if blGone {
		t.Fatal("live high-water entry must take over the baseline")
	}
	if !hwBack {
		t.Fatal("live high-water entry must be rebuilt from the baseline")
	}
}

// TestAIGatewayDualWriteV1UpgradeAcceptsSubSecond 验收 R3-P1-02（R5）：实际
// 8c7dac1 双写文档（gw_seen_fmt=2：T+0.10 观察的 V2 条目与合成 V1 "|1" 条目
// 并存），升级加载丢弃合成 V1 条目；T+0.10 由 V2 条目去重，亚秒区分的 T+0.20
// 观察正常接受（旧实现合成 V1 条目同秒取整碰撞，T+0.20 被误拒）。当前格式
// （gw_seen_fmt=3）文档的 "|1" 条目为真正的历史 V1，兼容去重保留。
func TestAIGatewayDualWriteV1UpgradeAcceptsSubSecond(t *testing.T) {
	now := time.Now()
	base := now.Add(-time.Hour)
	dir := t.TempDir()
	fpV2 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(base.Unix())+0.10, 200)
	fpV1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(base.Unix())+0.10, 200)
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d|1"]}`,
		base.Unix(), fpV2, base.Unix(), fpV1, base.Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	_, v2OK := st.gatewaySeen[fpV2]
	st.mu.Unlock()
	if v1Len != 0 {
		t.Fatalf("8c7dac1 synthetic dual-written V1 entries must be dropped on upgrade: %d", v1Len)
	}
	if !v2OK {
		t.Fatal("V2 entry of the dual-written document must survive upgrade")
	}
	// 重放 T+0.10（V2 条目去重）+ 亚秒区分的 T+0.20（必须接受）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.10},
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("T+0.20 must be accepted despite the synthetic V1 twin: %+v", res.Rows)
	}
	// 当前格式文档（gw_seen_fmt=3）："|1" 条目为真正的历史 V1，兼容去重保留。
	dir2 := t.TempDir()
	fpV1b := aiGatewayFingerprintV1("n1", "svc", "10.0.0.2", "r9", float64(base.Unix())+0.3, 200)
	doc2 := fmt.Sprintf(`{"version":2,"gw_seen_fmt":3,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.2","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d|1"]}`,
		base.Unix(), fpV1b, base.Unix())
	if err := os.WriteFile(filepath.Join(dir2, "ai-ip-stats.json"), []byte(doc2), 0o600); err != nil {
		t.Fatal(err)
	}
	st2 := newAIIPStatsStore(dir2)
	defer func() { _ = st2.Close() }()
	st2.mu.Lock()
	_, v1OK := st2.gatewaySeenV1[fpV1b]
	st2.mu.Unlock()
	if !v1OK {
		t.Fatal("current-format historical V1 entries must load into the compat set")
	}
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r9", ClientIP: "10.0.0.2", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.3},
	}}, now)
	res = st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 1 {
		t.Fatalf("historical V1 entry must still dedup under current format: %+v", res.Rows)
	}
}

// TestAIGatewayBaselineCapEvictionReestablishesConservatively 验收 R2-P1-02（R6）：
// 存活网关序列数超过淘汰基线上限时，基线被上限裁剪而序列仍存活，估计器丢失状态
// 记录到序列本身（GwBaselineLost）；随后无估计器/基线可用的聚合轮询以当前聚合
// 保守重建基线（增量 0），未变化的聚合保持 100 而非重放为 200。
func TestAIGatewayBaselineCapEvictionReestablishesConservatively(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now)
	if err := st.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	// 高水位过期并裁剪：存活序列保留基线（100）。
	st.mu.Lock()
	e := st.gwHighWater["n1|svc|gw|10.0.0.1"]
	e.UpdatedAt = now.Unix() - aiGatewayHWRetentionSec - 100
	st.gwHighWater["n1|svc|gw|10.0.0.1"] = e
	st.trimExpiredLocked(now)
	bl, blOK := st.gwEvictedBaseline["n1|svc|gw|10.0.0.1"]
	st.mu.Unlock()
	if !blOK || bl.Counts.Requests != 100 {
		t.Fatalf("expired estimator must retain baseline: %+v", bl)
	}
	// 基线填满至上限并加入目标键（字典序最先，必被首先裁剪），触发上限裁剪：
	// 目标基线被裁剪、序列存活，GwBaselineLost 置位。
	st.mu.Lock()
	for i := 0; i < maxAIGatewayHighWater; i++ {
		ip := aiHWTestIP(1000 + i)
		st.gwEvictedBaseline[aiHWTestKey(1000+i)] = aiGatewayHWEntry{
			Counts: aiIPBucketCounts{Requests: uint64(i + 1)}, UpdatedAt: now.Unix(),
		}
		st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: ip}] = &aiIPSeries{
			Requests: uint64(i + 1), UpdatedAt: now.Unix(),
		}
	}
	st.trimExpiredLocked(now)
	_, targetBL := st.gwEvictedBaseline["n1|svc|gw|10.0.0.1"]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if targetBL {
		t.Fatal("target baseline must be capacity-evicted")
	}
	if se == nil || !se.GwBaselineLost {
		t.Fatalf("surviving series must be marked baseline-lost: %+v", se)
	}
	// 未变化聚合（100）返回：无估计器/基线，GwBaselineLost 以增量 0 保守重建，
	// lifetime 保持 100（不是 200）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now.Add(time.Minute))
	if err := st.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		t.Fatalf("unchanged aggregate after baseline cap eviction must not replay: %+v", res.Rows)
	}
	st.mu.Lock()
	_, hwBack := st.gwHighWater["n1|svc|gw|10.0.0.1"]
	se2 := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if !hwBack {
		t.Fatal("fresh high-water baseline must be re-established")
	}
	if se2 == nil || se2.GwBaselineLost {
		t.Fatalf("baseline-lost flag must clear after re-establishment: %+v", se2)
	}
}

// TestAIGatewayFingerprintChainedLegacyRound5Round6 验收 R3-P1-02（R7）：真正历史
// V1 指纹（1522689，#177 之前，%.0f 取整格式）经 Round-5（9215ad9，gw_seen_fmt=2）
// 携带，升级 Round-7 加载时按精确迁移策略保留。9215ad9 的实际序列化行为：加载无
// 标记历史 V1 H1 时同时写入 gatewaySeenV1 与 gatewaySeen，写盘序列化两个 map，
// 文档同时含 H1|T（无标记）与 H1|T|1（标记）。此前实现仅按收录秒集合判定合成
// 双写，H1|T 把 T 注册进同秒集合，导致真正的 H1|T|1 被误判为 8c7dac1 合成条目
// 丢弃；Round-8 起按同秒相异 V2 哈希判定：本 fixture 同秒（base）只有 H1 自身，
// 无相异 V2 哈希，H1|T|1 为 1522689 真正历史 V1（H1|T 孪生只是 9215ad9 的复制），
// 保留。重放带亚秒完成时间的原观察时经 V1 兼容集合去重，不得整体重计。
func TestAIGatewayFingerprintChainedLegacyRound5Round6(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	dir := t.TempDir()
	// #177 之前的真正观察：亚秒完成时间，V1（%.0f 取整）指纹 H1。
	fpV1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g1", float64(base.Unix())+0.4, 200)
	// Round-5 时代接受的另一条 V2 观察（收录秒与 fpV1 不同）。
	v2Ts := base.Unix() + 120
	fpV2 := aiGatewayFingerprint("n1", "svc", "10.0.0.7", "g2", float64(v2Ts)+0.9, 200)
	// Round-5（9215ad9）落盘文档：gw_seen_fmt=2，9215ad9 对携带的历史 V1 的实际
	// 序列化输出——同一哈希 H1 同时以无标记 H1|base 与标记 H1|base|1 出现，
	// 外加一条收录秒不同的 V2 条目。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":2,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1"]}`,
		base.Unix(), fpV1, base.Unix(), fpV2, v2Ts, fpV1, base.Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	_, v1OK := st.gatewaySeenV1[fpV1]
	_, v2OK := st.gatewaySeen[fpV2]
	st.mu.Unlock()
	if !v1OK {
		t.Fatal("genuine historical V1 carried through Round-5 (same-hash untagged twin) must survive fmt==2 upgrade")
	}
	if !v2OK {
		t.Fatal("V2 entry must survive upgrade")
	}
	// 重放 #177 之前的原观察（亚秒完成时间）：其全精度 V2 指纹与存留的 V1 哈希
	// 不同，须经 V1 兼容集合去重（命中即消费），lifetime 保持 2 而非 3。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g1", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.4},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("chained legacy V1 observation must be deduped, not re-counted: %+v", res.Rows)
	}
	st.mu.Lock()
	_, v1Consumed := st.gatewaySeenV1[fpV1]
	st.mu.Unlock()
	if v1Consumed {
		t.Fatal("historical V1 entry must be consumed on match")
	}
}

// TestAIGatewayPreUpgradeSnapshotConservativeBaseline 验收 R2-P1-02（R7-A）：
// 升级前文档（gw_seen_fmt 缺省，无 gw_baseline_lost 字段）由 ccb64c0 及更早版本
// 写盘：容量/过期裁剪删除高水位与淘汰基线时不标记幸存序列。加载时既有 lifetime
// 计数、又无活动高水位亦无淘汰基线的网关聚合序列（approximate=true）保守标记
// 估算器丢失；真实重启后首次未变化聚合轮询（100 -> 100）以增量 0 保守重建基线，
// lifetime 保持 100 而非 200；有活动高水位的序列不标记。
func TestAIGatewayPreUpgradeSnapshotConservativeBaseline(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	// 升级前文档：10.0.0.1 曾在 ccb64c0 下发生高水位裁剪（聚合序列 approximate=true，
	// 无高水位、无基线、无标记字段）；10.0.0.2 高水位存活（不得标记）。
	doc := fmt.Sprintf(`{"version":2,"series":[`+
		`{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d},`+
		`{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.2","requests":50,"last_seen_unix":%d}],`+
		`"gw_high_water":[{"k":"n1|svc|gw|10.0.0.2","r":50,"u":%d}]}`,
		now.Unix()-3600, now.Unix()-3600, now.Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st1 := newAIIPStatsStore(dir)
	st1.mu.Lock()
	se1 := st1.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	se2 := st1.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.2"}]
	st1.mu.Unlock()
	if se1 == nil || !se1.GwBaselineLost || !se1.Approximate {
		_ = st1.Close()
		t.Fatalf("pre-upgrade surviving series without estimator/baseline must be marked baseline-lost: %+v", se1)
	}
	if se2 == nil || se2.GwBaselineLost {
		_ = st1.Close()
		t.Fatalf("series with active high-water must not be marked: %+v", se2)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 真实重启：丢失标记随文档持久化恢复；未变化聚合（100 -> 100）增量 0。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now.Add(time.Minute))
	res := st2.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		t.Fatalf("pre-upgrade baseline loss must not double-credit unchanged aggregate (100 -> 200): %+v", res.Rows)
	}
	st2.mu.Lock()
	_, hwBack := st2.gwHighWater["n1|svc|gw|10.0.0.1"]
	se2b := st2.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st2.mu.Unlock()
	if !hwBack {
		t.Fatal("conservative rebuild must re-establish a high-water baseline")
	}
	if se2b == nil || se2b.GwBaselineLost {
		t.Fatalf("baseline-lost flag must clear after conservative re-establishment: %+v", se2b)
	}
}

// TestAIGatewayAggBoundarySurvivesHWCcapEviction 验收 R2-P1-02（R7-B）：高水位
// 被容量裁剪（序列存活）时聚合-only 迁移边界不得随估计器删除；边界随文档持久化，
// 真实重启后切换精确归因，首批 100 条观察逐条对账边界，lifetime 保持 100 而非
// 把聚合-only 流量整体重放为 200。
func TestAIGatewayAggBoundarySurvivesHWCcapEviction(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	st := newAIIPStatsStore(dir)
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now)
	if err := st.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	// 容量裁剪：目标高水位为最旧条目，填满上限后触发裁剪（序列存活）。
	st.mu.Lock()
	e := st.gwHighWater["n1|svc|gw|10.0.0.1"]
	e.UpdatedAt = now.Unix() - 10000
	st.gwHighWater["n1|svc|gw|10.0.0.1"] = e
	for i := 2; i <= maxAIGatewayHighWater+1; i++ {
		st.gwHighWater[aiHWTestKey(i)] = aiGatewayHWEntry{
			Counts:    aiIPBucketCounts{Requests: uint64(i + 1)},
			UpdatedAt: now.Unix() - 9000 + int64(i),
		}
	}
	st.trimExpiredLocked(now)
	_, hwOK := st.gwHighWater["n1|svc|gw|10.0.0.1"]
	bq := st.gwAggBoundary["n1|svc|gw|10.0.0.1"]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if hwOK {
		t.Fatal("oldest high-watermark must be trimmed by cap")
	}
	if len(bq) != 1 || bq[0].Count != 100 {
		t.Fatalf("aggregate boundary must survive capacity trim while its series survives: %+v", bq)
	}
	if se == nil || !se.Approximate {
		t.Fatalf("surviving series must be marked approximate: %+v", se)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 真实重启：边界从文档恢复，切换精确归因。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	st2.mu.Lock()
	bq2 := st2.gwAggBoundary["n1|svc|gw|10.0.0.1"]
	st2.mu.Unlock()
	if len(bq2) != 1 || bq2[0].Count != 100 {
		t.Fatalf("boundary must persist across restart after capacity eviction: %+v", bq2)
	}
	// 首批精确观察（完成时间不晚于边界记录时间）：逐条对账，lifetime 保持 100。
	var obs []protocol.AIGatewayIPObservation
	for i := 0; i < 100; i++ {
		obs = append(obs, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("p%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(now.Unix() - 99 + int64(i)),
		})
	}
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now.Add(time.Minute))
	res := st2.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		t.Fatalf("precise batch after capacity eviction must reconcile, not replay aggregate (100 -> 200): %+v", res.Rows)
	}
	st2.mu.Lock()
	left := len(st2.gwAggBoundary["n1|svc|gw|10.0.0.1"])
	st2.mu.Unlock()
	if left != 0 {
		t.Fatalf("boundary must be exhausted by the precise batch: %d", left)
	}
}

// TestAIGatewayPreUpgradePreciseBatchReconcileBudget 验收 R2-P1-02（R8）：升级前
// format-3 聚合序列（lifetime 100、approximate=true、无高水位/无淘汰基线/无迁移
// 边界/无指纹）加载保守标记估算器丢失；真实重启后首批精确观察（同一批 100 条近期
// 请求，完成时间均不晚于聚合最后观察时间）直接到达（无中间聚合轮询），以
// se.Requests 为上限、se.LastSeen 为时间界限建立 count-only 对账预算逐条对账，
// lifetime 保持 100（而非 200），Approximate 保持 true；预算耗尽后真正新观察
// 正常计数。
func TestAIGatewayPreUpgradePreciseBatchReconcileBudget(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":3,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d}]}`,
		now.Unix())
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
	// 真实重启：标记随文档恢复；首批精确观察直接到达。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	var obs []protocol.AIGatewayIPObservation
	for i := 0; i < 100; i++ {
		obs = append(obs, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("q%d", i), ClientIP: "10.0.0.1", Status: 200,
			PromptTokens: 5, CompletionTokens: 3,
			FinishedAtUnix: float64(now.Unix() - 99 + int64(i)),
		})
	}
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now.Add(time.Minute))
	res := st2.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		t.Fatalf("precise batch after baseline loss must reconcile against conservative budget (100 -> 200 forbidden): %+v", res.Rows)
	}
	if !res.Rows[0].Approximate {
		t.Fatalf("reconciled historical aggregate series must stay approximate: %+v", res.Rows[0])
	}
	st2.mu.Lock()
	left := len(st2.gwAggBoundary["n1|svc|gw|10.0.0.1"])
	se2 := st2.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st2.mu.Unlock()
	if left != 0 {
		t.Fatalf("conservative budget must be exhausted by the batch: %d", left)
	}
	if se2 == nil || se2.GwBaselineLost {
		t.Fatalf("baseline-lost flag must clear after budget reconciliation: %+v", se2)
	}
	// 预算耗尽后真正新观察正常计数。
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "q100", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(now.Unix())},
	}}, now.Add(2*time.Minute))
	res = st2.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 101 {
		t.Fatalf("post-budget observation must count normally: %+v", res.Rows)
	}
}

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
func TestAIGatewayFingerprintChainedDualWriteRewrite(t *testing.T) {
	now := time.Now()
	base := now.Add(-time.Hour)
	dir := t.TempDir()
	fpV2 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(base.Unix())+0.10, 200)   // H2
	fpV1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(base.Unix())+0.10, 200) // H1（取整到 base 秒）
	if fpV1 == fpV2 {
		t.Fatal("fixture requires distinct V1/V2 hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1"]}`,
		base.Unix(), fpV2, base.Unix(), fpV1, base.Unix(), fpV1, base.Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	_, v2OK := st.gatewaySeen[fpV2]
	_, h1TwinOK := st.gatewaySeen[fpV1]
	st.mu.Unlock()
	if v1Len != 0 {
		t.Fatalf("8c7dac1 synthetic V1 rewritten by 9215ad9 must be dropped on fmt==2 upgrade: %d", v1Len)
	}
	if !v2OK || !h1TwinOK {
		t.Fatal("H2|T and the 9215ad9-copied H1|T twin must survive upgrade")
	}
	// 重放 T+0.10（H2 去重）+ 亚秒区分的 T+0.20（H3，必须接受）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.10},
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("T+0.20 must be accepted after synthetic V1 rewrite drop: %+v", res.Rows)
	}
}

// TestAIGatewayFingerprintChainedR1GenuineRewrite 验收 R3-P1-02（R8）：
// 1522689 -> 9215ad9 -> e897098 链路的实际文档。1522689（#177 之前，%.0f 取整
// 指纹）把 T+0.20 观察收录为 H1|T（无 gw_seen_fmt）；9215ad9 加载进两个 map 并
// 序列化 H1|T（无标记）+ H1|T|1（标记），gw_seen_fmt=2，同秒 T 无相异 H2。
// Round-8 判定：秒 T 只有 H1 自身，无相异 V2 哈希，H1|T|1 为 1522689 真正历史
// V1，保留进兼容集合；重放 T+0.20 原观察经 V1 兼容集合去重（全精度指纹不在 V2
// 集合），lifetime = 1。
func TestAIGatewayFingerprintChainedR1GenuineRewrite(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	dir := t.TempDir()
	fpV1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g1", float64(base.Unix())+0.20, 200)
	fpV2 := aiGatewayFingerprint("n1", "svc", "10.0.0.7", "g1", float64(base.Unix())+0.20, 200)
	if fpV1 == fpV2 {
		t.Fatal("fixture requires distinct V1/V2 hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d|1"]}`,
		base.Unix(), fpV1, base.Unix(), fpV1, base.Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	_, v1OK := st.gatewaySeenV1[fpV1]
	_, twinOK := st.gatewaySeen[fpV1]
	st.mu.Unlock()
	if !v1OK || !twinOK {
		t.Fatalf("genuine 1522689 historical V1 must survive fmt==2 upgrade: v1=%v twin=%v", v1OK, twinOK)
	}
	// 重放 T+0.20 原观察：V2 全精度指纹不在 V2 集合，经 V1 兼容集合去重。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g1", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 1 {
		t.Fatalf("genuine chained historical V1 observation must be deduped: %+v", res.Rows)
	}
	st.mu.Lock()
	_, v1Left := st.gatewaySeenV1[fpV1]
	st.mu.Unlock()
	if v1Left {
		t.Fatal("historical V1 entry must be consumed on match")
	}
}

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
func TestAIGatewayFingerprintChainedMultiObsHistoricalBatch(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	dir := t.TempDir()
	// 1522689 时代单次轮询的两条观察：完成时间均取整到 base 秒。
	fpV1a := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g1", float64(base.Unix())+0.2, 200) // H1
	fpV1b := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g2", float64(base.Unix())+0.4, 200) // H2
	if fpV1a == fpV1b {
		t.Fatal("fixture requires distinct V1 hashes")
	}
	// 9215ad9 落盘文档（gw_seen_fmt=2）：两条真正历史 V1 各自双写。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":2,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d|1","%s|%d","%s|%d|1"]}`,
		base.Unix(), fpV1a, base.Unix(), fpV1a, base.Unix(), fpV1b, base.Unix(), fpV1b, base.Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	_, v1aOK := st.gatewaySeenV1[fpV1a]
	_, v1bOK := st.gatewaySeenV1[fpV1b]
	_, twinAOK := st.gatewaySeen[fpV1a]
	_, twinBOK := st.gatewaySeen[fpV1b]
	st.mu.Unlock()
	if !v1aOK || !v1bOK || !twinAOK || !twinBOK {
		t.Fatalf("genuine multi-observation historical batch must survive fmt==2 upgrade: v1a=%v v1b=%v twinA=%v twinB=%v", v1aOK, v1bOK, twinAOK, twinBOK)
	}
	// 重放原观察（全精度 V2 指纹与取整 V1 哈希不同）：经 V1 兼容集合逐条去重，
	// lifetime 保持 2（Round-8 实现双双丢弃后为 4）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g1", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.2},
		{RequestID: "g2", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.4},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("multi-observation genuine historical batch must dedup both (2 -> 4 forbidden): %+v", res.Rows)
	}
	st.mu.Lock()
	v1Left := len(st.gatewaySeenV1)
	st.mu.Unlock()
	if v1Left != 0 {
		t.Fatalf("both historical V1 entries must be consumed on match: %d", v1Left)
	}
}

// TestAIGatewayFingerprintFmt4RewrittenSyntheticDrop 验收 R3-P1-02（R9，反例 B）：
// e897098 已写 gw_seen_fmt=4，其同哈希孪生判定把 8c7dac1 合成 H1|T|1 保留为真正
// （9215ad9 复制出无标记孪生 H1|T），随后续保存序列化进 format-4 文档（H2|T +
// H1|T + H1|T|1）。当前实现仅对 fmt==2 执行迁移检查，format-4 文档的合成条目
// 绕过迁移：重放 T+0.10（H2 去重）后，亚秒区分的 T+0.20（取整指纹仍 H1）被合成
// 条目误拒（lifetime = 1）。R9：aiGatewaySeenFmtCurrent 提升为 5，加载 fmt==4
// 文档执行同一同秒孤立 V2 检查（秒 T 存在无 "|1" 孪生的 H2 → H1|T|1 为合成，
// 丢弃），T+0.20 正常接受，lifetime = 2。fmt==4 的真正历史批次（1522689 链路：
// H1|T + H1|T|1，无孤立 V2）保留不变。
func TestAIGatewayFingerprintFmt4RewrittenSyntheticDrop(t *testing.T) {
	now := time.Now()
	base := now.Add(-time.Hour)
	dir := t.TempDir()
	fpV2 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(base.Unix())+0.10, 200)   // H2
	fpV1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(base.Unix())+0.10, 200) // H1（取整到 base 秒）
	if fpV1 == fpV2 {
		t.Fatal("fixture requires distinct V1/V2 hashes")
	}
	// e897098 落盘的 format-4 文档：合成 H1|T|1 已被孪生判定保留。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":4,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1"]}`,
		base.Unix(), fpV2, base.Unix(), fpV1, base.Unix(), fpV1, base.Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	_, v2OK := st.gatewaySeen[fpV2]
	st.mu.Unlock()
	if v1Len != 0 {
		t.Fatalf("e897098-retained synthetic fmt-4 V1 entry must be dropped on load: %d", v1Len)
	}
	if !v2OK {
		t.Fatal("V2 entry of the rewritten document must survive upgrade")
	}
	// 重放 T+0.10（H2 去重）+ 亚秒区分的 T+0.20（全精度指纹 H3，必须接受）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.10},
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("T+0.20 must be accepted after fmt-4 synthetic rewrite drop: %+v", res.Rows)
	}
	// fmt==4 真正历史批次（1522689 -> 9215ad9 -> e897098：H1|T + H1|T|1，同秒
	// 无孤立 V2）：保留进兼容集合，重放去重。
	dir2 := t.TempDir()
	base2 := now.Add(-90 * time.Minute)
	fpV1b := aiGatewayFingerprintV1("n1", "svc", "10.0.0.8", "g7", float64(base2.Unix())+0.3, 200)
	doc2 := fmt.Sprintf(`{"version":2,"gw_seen_fmt":4,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.8","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d|1"]}`,
		base2.Unix(), fpV1b, base2.Unix(), fpV1b, base2.Unix())
	if err := os.WriteFile(filepath.Join(dir2, "ai-ip-stats.json"), []byte(doc2), 0o600); err != nil {
		t.Fatal(err)
	}
	st2 := newAIIPStatsStore(dir2)
	defer func() { _ = st2.Close() }()
	st2.mu.Lock()
	_, v1OK := st2.gatewaySeenV1[fpV1b]
	st2.mu.Unlock()
	if !v1OK {
		t.Fatal("genuine fmt-4 historical V1 entry must survive upgrade")
	}
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g7", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(base2.Unix()) + 0.3},
	}}, now)
	res = st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 1 {
		t.Fatalf("genuine fmt-4 historical V1 observation must be deduped: %+v", res.Rows)
	}
}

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
func TestAIGatewayFingerprintPartialConsumptionOrphanSecondDrop(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	u := base.Unix() + 3600         // 更晚消费秒 U > T。
	dir := t.TempDir()
	fpV1a := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g1", float64(base.Unix())+0.2, 200) // H_A
	fpV1b := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g2", float64(base.Unix())+0.4, 200) // H_B
	fpV2a := aiGatewayFingerprint("n1", "svc", "10.0.0.7", "g1", float64(base.Unix())+0.2, 200)   // V2_A
	if fpV1a == fpV1b || fpV1a == fpV2a || fpV1b == fpV2a {
		t.Fatal("fixture requires distinct hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":4,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":2,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1","%s|%d"]}`,
		base.Unix(), fpV1a, base.Unix(), fpV1b, base.Unix(), fpV1b, base.Unix(), fpV2a, u)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Left := len(st.gatewaySeenV1)
	_, haTwinOK := st.gatewaySeen[fpV1a]
	_, v2aOK := st.gatewaySeen[fpV2a]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.7"}]
	st.mu.Unlock()
	if v1Left != 0 {
		_ = st.Close()
		t.Fatalf("orphan-second ambiguous H_B|T|1 must be dropped on load: %d", v1Left)
	}
	if !haTwinOK || !v2aOK {
		_ = st.Close()
		t.Fatal("untagged H_A and consumed V2_A must survive upgrade")
	}
	if se == nil || !se.Approximate {
		_ = st.Close()
		t.Fatalf("irrecoverable provenance ambiguity must mark series approximate: %+v", se)
	}
	// 重放观察 B（全精度 V2 指纹与取整 H_B 不同）：V1 兼容保护已丢失，正常接受。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g2", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.4},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("orphan-second drop loses V1 compat protection: B must be accepted (2 -> 3): %+v", res.Rows)
	}
	// fmt=2 变体（9215ad9 部分消费，e897098 未运行）：同规则。
	dir2 := t.TempDir()
	doc2 := fmt.Sprintf(`{"version":2,"gw_seen_fmt":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":2,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1","%s|%d"]}`,
		base.Unix(), fpV1a, base.Unix(), fpV1b, base.Unix(), fpV1b, base.Unix(), fpV2a, u)
	if err := os.WriteFile(filepath.Join(dir2, "ai-ip-stats.json"), []byte(doc2), 0o600); err != nil {
		t.Fatal(err)
	}
	st2 := newAIIPStatsStore(dir2)
	defer func() { _ = st2.Close() }()
	st2.mu.Lock()
	v1Left2 := len(st2.gatewaySeenV1)
	se2 := st2.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.7"}]
	st2.mu.Unlock()
	if v1Left2 != 0 {
		t.Fatal("fmt=2 orphan-second ambiguous H_B|T|1 must be dropped")
	}
	if se2 == nil || !se2.Approximate {
		t.Fatalf("fmt=2 irrecoverable provenance ambiguity must mark series approximate: %+v", se2)
	}
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g2", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.4},
	}}, now)
	res = st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 3 {
		t.Fatalf("fmt=2 orphan-second drop: B must be accepted (2 -> 3): %+v", res.Rows)
	}
}

// TestAIGatewayFingerprintUnrelatedLaterV2DoesNotPreserveSynthetic 验收
// R3-P1-02（R11 反例）：多节点/多服务 fmt=4 文档含观察 A 的合成双写
// （V2_A|T + H_A|T + H_A|T|1，A 完成于 T+0.10）与无关节点 n2/服务 other/IP
// 10.9.9.9 的 V2_X|U（U > T）。旧实现以全局 maxV2Second > T 判定 H_A|T|1 为
// 被部分消费的真正兼容条目并保留：重放 A（V2_A 去重）后，亚秒区分的 B（T+0.20，
// 取整指纹仍 H_A）被合成孪生误拒（lifetime = 1）。R11：孤立秒 T 的全部 "|1"
// 候选丢弃，B 正常接受（lifetime = 2）。
func TestAIGatewayFingerprintUnrelatedLaterV2DoesNotPreserveSynthetic(t *testing.T) {
	now := time.Now()
	base := now.Add(-time.Hour)
	tSec := base.Unix()
	u := tSec + 3600
	dir := t.TempDir()
	fpV2a := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200)   // V2_A（H2）
	fpV1a := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200) // H_A（取整到 T）
	fpV2x := aiGatewayFingerprint("n2", "other", "10.9.9.9", "x1", float64(u)+0.5, 200)     // V2_X（无关节点/服务/IP）
	if fpV1a == fpV2a || fpV1a == fpV2x {
		t.Fatal("fixture requires distinct hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":4,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1","%s|%d"]}`,
		tSec, fpV2a, tSec, fpV1a, tSec, fpV1a, tSec, fpV2x, u)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	_, v2aOK := st.gatewaySeen[fpV2a]
	_, v2xOK := st.gatewaySeen[fpV2x]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if v1Len != 0 {
		t.Fatalf("unrelated later V2 must not preserve synthetic H_A|T|1: %d", v1Len)
	}
	if !v2aOK || !v2xOK {
		t.Fatal("V2_A and unrelated V2_X must survive upgrade")
	}
	if se == nil || !se.Approximate {
		t.Fatalf("orphan-second ambiguity must mark series approximate: %+v", se)
	}
	// 重放 A（T+0.10，V2_A 去重）+ 亚秒区分的 B（T+0.20，取整指纹仍 H_A，
	// 兼容条目已丢弃，必须接受）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.10},
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("unrelated V2_X|U must not suppress B via synthetic twin (lifetime 2, not 1): %+v", res.Rows)
	}
}

// TestAIGatewayFingerprintMixedSyntheticGenuineOrphanSecondDrop 验收 R3-P1-02
// （R11）：混合合成/真正 fmt=2 文档，秒 T 同时含 8c7dac1 合成双写（V2_A|T +
// H_A|T + H_A|T|1）与 1522689 真正历史批次（H_C|T + H_C|T|1，C 完成于 T+0.3），
// 另有无关 V2_X|U（U > T）。秒 T 孤立（V2_A 无 "|1" 孪生）：全部 "|1" 候选
// （含真正的 H_C|T|1）丢弃，序列标 Approximate。重放 A 经 V2_A 去重，重放 C
// 的 V1 兼容保护已丢失正常接受（lifetime 2 -> 3）。
func TestAIGatewayFingerprintMixedSyntheticGenuineOrphanSecondDrop(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour)
	tSec := base.Unix()
	u := tSec + 3600
	dir := t.TempDir()
	fpV2a := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200)
	fpV1a := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200)
	fpV1c := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "g3", float64(tSec)+0.3, 200)
	fpV2c := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "g3", float64(tSec)+0.3, 200)
	fpV2x := aiGatewayFingerprint("n2", "other", "10.9.9.9", "x1", float64(u)+0.5, 200)
	if fpV1a == fpV1c || fpV1c == fpV2c || fpV2a == fpV2c {
		t.Fatal("fixture requires distinct hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":2,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1","%s|%d","%s|%d|1","%s|%d"]}`,
		tSec, fpV2a, tSec, fpV1a, tSec, fpV1a, tSec, fpV1c, tSec, fpV1c, tSec, fpV2x, u)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Left := len(st.gatewaySeenV1)
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if v1Left != 0 {
		_ = st.Close()
		t.Fatalf("orphan second T must drop all |1 candidates (synthetic + genuine): %d", v1Left)
	}
	if se == nil || !se.Approximate {
		_ = st.Close()
		t.Fatalf("mixed-doc ambiguity must mark series approximate: %+v", se)
	}
	// 重放 A（V2_A 去重）+ C（V1 兼容保护已丢失，正常接受）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.10},
		{RequestID: "g3", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.3},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("mixed orphan-second doc: A dedups, C accepted (2 -> 3): %+v", res.Rows)
	}
}

// TestAIGatewayFingerprintFmt5IntermediateRewriteIrrecoverable 验收 R3-P1-02
// （R11）：经过 09356e3 中间重写的安装已永久丢失歧义 "|1" 候选（该版本丢弃候选
// 后序列化 fmt=5 文档：V2_A|T + H_A|T，H_A|T|1 缺席）。fmt=5 加载无歧义证据
// 可重建，全部保留；重放 A 经 V2_A 去重，B（T+0.20，取整指纹仍 H_A）因兼容
// 条目永久缺席正常接受（lifetime 2）。不可恢复 fmt<=4 歧义的文档化行为。
func TestAIGatewayFingerprintFmt5IntermediateRewriteIrrecoverable(t *testing.T) {
	now := time.Now()
	base := now.Add(-time.Hour)
	tSec := base.Unix()
	dir := t.TempDir()
	fpV2a := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200)
	fpV1a := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200)
	if fpV1a == fpV2a {
		t.Fatal("fixture requires distinct V1/V2 hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":5,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d"]}`,
		tSec, fpV2a, tSec, fpV1a, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	_, twinOK := st.gatewaySeen[fpV1a]
	st.mu.Unlock()
	if v1Len != 0 || !twinOK {
		t.Fatalf("fmt=5 intermediate rewrite: untagged twin retained, no V1 entries: v1=%d twin=%v", v1Len, twinOK)
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.10},
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("fmt=5 rewritten doc: A dedups via V2_A, B accepted (2): %+v", res.Rows)
	}
}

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
func TestAIGatewayRecentOnlyThenAggregateAfterRestart(t *testing.T) {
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
	// 轮询 1：10 条重叠 recent 观察（<= T）；ClientIPs 省略 10.0.0.1（仅含无关 IP）。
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
	bl, blOK := st.gwEvictedBaseline["n1|svc|gw|10.0.0.1"]
	st.mu.Unlock()
	if !blOK || bl.Counts.Requests != 100 {
		_ = st.Close()
		t.Fatalf("recent-only IP must seed the evicted baseline with the aggregate total: %+v", bl)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 重启：同一 IP 以未变化聚合（100）返回 ClientIPs：播种基线为 prev，增量 0。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now.Add(time.Minute))
	res = st2.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st2.Close()
		t.Fatalf("unchanged aggregate after recent-only reconciliation must keep 100 (200 forbidden): %+v", res.Rows)
	}
	st2.mu.Lock()
	var bCount uint64
	for _, b := range st2.gwAggBoundary["n1|svc|gw|10.0.0.1"] {
		bCount += b.Count
	}
	st2.mu.Unlock()
	if bCount != 90 {
		_ = st2.Close()
		t.Fatalf("remaining reconcile budget must survive restart (90 left, got %d)", bCount)
	}
}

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

// TestAIGatewayFingerprintFmt5RetainedSyntheticFrom5815697 验收 R3-P1-02（R12
// 反例 B）：5815697 落盘的 fmt=5 文档以 maxV2Second > T 启发式保留孤立秒 "|1"
// 候选（含 8c7dac1 合成孪生被 9215ad9 复制出无标记孪生的情形）：
// V2_A|T + H_A|T + H_A|T|1 + V2_X|U（无关节点/服务/IP，U > T）。旧分类器仅处理
// fmt 2/4，format 5 绕过孤立秒检查保留 H_A|T|1：重放 A（V2_A 去重）后，亚秒区分
// 的 B（T+0.20，取整指纹仍 H_A）被合成孪生误拒（lifetime 1）。fmt 当前版本提升
// 为 6，fmt=5 加载执行同一孤立秒规则：H_A|T|1 丢弃、序列标 Approximate，B 正常
// 接受（lifetime 2）。
func TestAIGatewayFingerprintFmt5RetainedSyntheticFrom5815697(t *testing.T) {
	now := time.Now()
	base := now.Add(-time.Hour)
	tSec := base.Unix()
	u := tSec + 3600
	dir := t.TempDir()
	fpV2a := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200)   // V2_A
	fpV1a := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200) // H_A（取整到 T）
	fpV2x := aiGatewayFingerprint("n2", "other", "10.9.9.9", "x1", float64(u)+0.5, 200)     // V2_X（无关节点/服务/IP）
	if fpV1a == fpV2a || fpV1a == fpV2x {
		t.Fatal("fixture requires distinct hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":5,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1","%s|%d"]}`,
		tSec, fpV2a, tSec, fpV1a, tSec, fpV1a, tSec, fpV2x, u)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	_, v2aOK := st.gatewaySeen[fpV2a]
	_, v2xOK := st.gatewaySeen[fpV2x]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if v1Len != 0 {
		_ = st.Close()
		t.Fatalf("5815697-retained synthetic H_A|T|1 must be dropped on fmt=5 upgrade: %d", v1Len)
	}
	if !v2aOK || !v2xOK {
		_ = st.Close()
		t.Fatal("V2_A and unrelated V2_X must survive upgrade")
	}
	if se == nil || !se.Approximate {
		_ = st.Close()
		t.Fatalf("irrecoverable fmt=5 ambiguity must mark series approximate: %+v", se)
	}
	// 重放 A（T+0.10，V2_A 去重）+ 亚秒区分的 B（T+0.20，取整指纹仍 H_A，兼容
	// 条目已丢弃，必须接受）：lifetime 2。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.10},
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("fmt=5 retained synthetic must not suppress B (lifetime 2, not 1): %+v", res.Rows)
	}
}

// TestAIGatewayFmt5PreciseOnlyUpgradeThenLegacy 验收 R2-P1-02（R13 反例 H）：
// 88d6185 精确-only 安装的实际落盘形态（fmt=5 文档：lifetime 100 全部指纹化、
// approximate=false、GwBaselineLost=false、无高水位/淘汰基线/迁移边界）。升级后
// 加载以当前 lifetime 播种淘汰基线；重放不变精确快照（全部去重）后旧版聚合回退
// （相同 100 + 10 条已指纹化 recent）lifetime 保持 100（而非 200）。收到旧版快照
// 前干净关闭的路径同样持久化播种（fmt=6 文档含基线），跨重启成立。
func TestAIGatewayFmt5PreciseOnlyUpgradeThenLegacy(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	tBase := now.Unix() - 600
	var fps []string
	var obs []protocol.AIGatewayIPObservation
	for i := 0; i < 100; i++ {
		fin := float64(tBase - 200 + int64(i))
		rid := fmt.Sprintf("p%d", i)
		fps = append(fps, fmt.Sprintf(`"%s|%d"`, aiGatewayFingerprint("n1", "svc", "10.0.0.1", rid, fin, 200), tBase))
		obs = append(obs, protocol.AIGatewayIPObservation{RequestID: rid, ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: fin})
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":5,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"last_seen_unix":%d}],"gateway_seen":[%s]}`,
		tBase, strings.Join(fps, ","))
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	st.mu.Lock()
	bl, blOK := st.gwEvictedBaseline["n1|svc|gw|10.0.0.1"]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if !blOK || bl.Counts.Requests != 100 {
		_ = st.Close()
		t.Fatalf("precise-only upgrade must seed the evicted baseline with the lifetime total: %+v", bl)
	}
	if se == nil || se.Approximate || se.GwBaselineLost {
		_ = st.Close()
		t.Fatalf("precise-only series must stay precise with no baseline-lost flag: %+v", se)
	}
	// 重放不变精确快照（全部去重）后干净关闭：播种基线随 fmt=6 文档持久化。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now)
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	st2.mu.Lock()
	bl2, bl2OK := st2.gwEvictedBaseline["n1|svc|gw|10.0.0.1"]
	st2.mu.Unlock()
	if !bl2OK || bl2.Counts.Requests != 100 {
		_ = st2.Close()
		t.Fatalf("seeded baseline must survive clean shutdown before any legacy snapshot: %+v", bl2)
	}
	// 旧版聚合回退：相同 100 累计 + 10 条已指纹化 recent（p0..p9 去重）。
	var rr []protocol.AIGatewayRequestSample
	for i := 0; i < 10; i++ {
		rr = append(rr, protocol.AIGatewayRequestSample{
			RequestID: fmt.Sprintf("p%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(tBase - 200 + int64(i)),
		})
	}
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: rr,
		ClientIPs:      []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now.Add(time.Minute))
	res := st2.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st2.Close()
		t.Fatalf("unchanged legacy aggregate after precise-only upgrade must keep 100 (200 forbidden): %+v", res.Rows)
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

// TestAIGatewayFingerprintFmt5RefreshedV2Synthetic 验收 R3-P1-02（R13 反例 C）：
// 5815697 保留合成候选后重复收录刷新把 V2_A 的收录秒从 T 移到更晚秒 V（T < U < V）：
// V2_A|V + H_A|T + H_A|T|1 + V2_X|U。同秒孤立检查因 H_A|T 存在同哈希 "|1" 孪生而
// 失效（orphanSecond[T]=false），旧实现保留 H_A|T|1：重放 A（V2_A 去重）后，亚秒
// 区分的 B（T+0.20，取整指纹仍 H_A）被合成孪生误拒（lifetime 1）。fmt=5 候选来源
// 已被 maxV2Second 启发式与时间刷新双重改写，不可重建：全部 "|1" 候选丢弃，B 正常
// 接受（lifetime 2）。
func TestAIGatewayFingerprintFmt5RefreshedV2Synthetic(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	tSec := base.Unix()
	u := tSec + 3600 // 无关节点 V2_X 收录秒
	v := u + 3600    // V2_A 重复收录刷新后的收录秒（T < U < V）
	dir := t.TempDir()
	fpV2a := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200)   // V2_A（刷新到 V）
	fpV1a := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200) // H_A（取整到 T）
	fpV2x := aiGatewayFingerprint("n2", "other", "10.9.9.9", "x1", float64(u)+0.5, 200)     // V2_X（无关节点/服务/IP）
	if fpV1a == fpV2a || fpV1a == fpV2x {
		t.Fatal("fixture requires distinct hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":5,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1","%s|%d"]}`,
		tSec, fpV2a, v, fpV1a, tSec, fpV1a, tSec, fpV2x, u)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	v2aTS := st.gatewaySeen[fpV2a]
	_, v2xOK := st.gatewaySeen[fpV2x]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if v1Len != 0 {
		t.Fatalf("refreshed V2 must not defeat fmt=5 synthetic candidate drop: %d", v1Len)
	}
	if v2aTS != v || !v2xOK {
		t.Fatal("refreshed V2_A and unrelated V2_X must survive upgrade")
	}
	if se == nil || !se.Approximate {
		t.Fatalf("irrecoverable fmt=5 provenance ambiguity must mark series approximate: %+v", se)
	}
	// 重放 A（T+0.10，V2_A 去重）+ 亚秒区分的 B（T+0.20，取整指纹仍 H_A，兼容
	// 条目已丢弃，必须接受）：lifetime 2。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.10},
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("refreshed V2 fingerprint must not suppress B (lifetime 2, not 1): %+v", res.Rows)
	}
}

// TestAIGatewayRecentOnlyTwoObsThenAggregate 验收 R2-P1-02（R14 反例 J）：2+ 条
// recent-only 观察（ClientIPs Top-N 省略 X，旧 Agent 独立限长可合法产生）在 X
// 重进聚合前全部新接受：回退基线必须为每条新接受观察推进（不只播种第一条），
// X 以聚合 3 重进 Top-32 时 a1/a2 去重、a3 新接受、聚合增量 1 经 covered 扣减为
// 0，lifetime 保持 3（旧实现基线停在 1，聚合增量 2 只扣 1，lifetime 4）。
func TestAIGatewayRecentOnlyTwoObsThenAggregate(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	// 轮询 1：X（10.0.0.8）两条 recent-only 请求（a1、a2）；ClientIPs 省略 X。
	st := newAIIPStatsStore(dir)
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "a1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(now.Unix() - 6)},
			{RequestID: "a2", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(now.Unix() - 5)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.9", Requests: 7}},
	}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("recent-only first poll lifetime: %+v", res.Rows)
	}
	st.mu.Lock()
	bl, blOK := st.gwEvictedBaseline["n1|svc|gw|10.0.0.8"]
	st.mu.Unlock()
	if !blOK || bl.Counts.Requests != 2 {
		_ = st.Close()
		t.Fatalf("fallback baseline must advance for every accepted recent-only observation (2, not 1): %+v", bl)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 轮询 2（重启）：X 以聚合 3 重进 Top-32；a1/a2 去重、a3 新接受。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "a1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(now.Unix() - 6)},
			{RequestID: "a2", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(now.Unix() - 5)},
			{RequestID: "a3", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(now.Unix() - 4)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.8", Requests: 3},
			{IP: "10.0.0.9", Requests: 7},
		},
	}, now.Add(time.Minute))
	res = st2.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		t.Fatalf("two recent-only observations before aggregate entry must yield lifetime 3 (not 4): %+v", res.Rows)
	}
}

// TestAIGatewayFmt5ApproximateFingerprintOnlyUpgrade 验收 R2-P1-02（R14 反例 K）：
// 88d6185 合法持久化的 approximate 指纹-only 形态（fmt=5 文档：lifetime 100 全部
// V2 指纹、其中一条缺 request ID、approximate=true 来自无关歧义候选的全局标记、
// 无聚合估计器/淘汰基线/迁移边界）。记账来源（GwLegacyAggregate）与 Approximate
// 置信指示分离：启动播种不再跳过该序列，未变化旧版聚合并 10 条已指纹化 recent
// 保持 lifetime 100（旧实现跳过播种，prev=0 重计为 200）。
func TestAIGatewayFmt5ApproximateFingerprintOnlyUpgrade(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	tBase := now.Unix() - 600
	var fps []string
	for i := 0; i < 100; i++ {
		fin := float64(tBase - 200 + int64(i))
		rid := fmt.Sprintf("p%d", i)
		if i == 37 {
			rid = "" // 缺 request ID：best-effort 指纹（nf|完成时间|状态）。
		}
		fps = append(fps, fmt.Sprintf(`"%s|%d"`, aiGatewayFingerprint("n1", "svc", "10.0.0.1", rid, fin, 200), tBase))
	}
	// 无关歧义 fmt=5 候选：H_X|T + H_X|T|1（孤立秒 V2_X|U 触发全局 Approximate 标记）。
	hx := aiGatewayFingerprintV1("n2", "other", "10.9.9.9", "x9", float64(tBase)+0.5, 200)
	v2x := aiGatewayFingerprint("n2", "other", "10.9.9.9", "x9", float64(tBase)+0.5, 200)
	if hx == v2x {
		t.Fatal("fixture requires distinct V1/V2 hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":5,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d}],"gateway_seen":[%s,"%s|%d","%s|%d|1","%s|%d"]}`,
		tBase, strings.Join(fps, ","), hx, tBase, hx, tBase, v2x, tBase+3600)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	st.mu.Lock()
	bl, blOK := st.gwEvictedBaseline["n1|svc|gw|10.0.0.1"]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if !blOK || bl.Counts.Requests != 100 {
		_ = st.Close()
		t.Fatalf("approximate fingerprint-only series must seed the fallback baseline with the lifetime total: %+v", bl)
	}
	if se == nil || !se.Approximate || se.GwLegacyAggregate || se.GwBaselineLost {
		_ = st.Close()
		t.Fatalf("series must stay approximate with no aggregate provenance: %+v", se)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 重启后未变化旧版聚合并 10 条已指纹化 recent：播种基线为 prev，增量 0。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	var rr []protocol.AIGatewayRequestSample
	for i := 0; i < 10; i++ {
		rr = append(rr, protocol.AIGatewayRequestSample{
			RequestID: fmt.Sprintf("p%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(tBase - 200 + int64(i)),
		})
	}
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: rr,
		ClientIPs:      []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now.Add(time.Minute))
	res := st2.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st2.Close()
		t.Fatalf("unchanged legacy aggregate after approximate fingerprint-only upgrade must keep 100 (200 forbidden): %+v", res.Rows)
	}
}

// TestAIGatewayFmt6LegacyChainDistinctBAccepted 验收 R3-P1-02（R14 反例 D）：
// fmt=5 -> fb292c1 fmt=6 -> 当前 Master 的链式迁移。fb292c1 加载 fmt=5 文档
// （V2_A|V + H_A|T + H_A|T|1 + V2_X|U，T < U < V）按当时孤立秒检查保留合成候选
// H_A|T|1（V2_A 已刷新到更晚秒 V，秒 T 无孤立哈希），clean shutdown 写出 fmt=6
// 文档（两个指纹 map 均保留）。当前 Master 无法从盘上区分 fb292c1 与 73a0e3c 的
// fmt=6：fmt 版本提升为 7，fmt=6 按 fmt=5 同一真正 V2 指纹存在性判定丢弃合成候选
// 并标 Approximate。重放 A（V2_A 去重）后，亚秒区分的 B（T+0.20，取整指纹仍
// H_A）必须接受（lifetime 2，旧实现被 H_A|T|1 兼容条目吞掉保持 1）。
func TestAIGatewayFmt6LegacyChainDistinctBAccepted(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	tSec := base.Unix()
	u := tSec + 3600 // 无关节点 V2_X 收录秒
	v := u + 3600    // V2_A 重复收录刷新后的收录秒（T < U < V）
	dir := t.TempDir()
	fpV2a := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200)   // V2_A（刷新到 V）
	fpV1a := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200) // H_A（取整到 T）
	fpV2x := aiGatewayFingerprint("n2", "other", "10.9.9.9", "x1", float64(u)+0.5, 200)     // V2_X（无关节点/服务/IP）
	if fpV1a == fpV2a || fpV1a == fpV2x {
		t.Fatal("fixture requires distinct hashes")
	}
	// fb292c1 落盘的 fmt=6 文档：V2_A|V + H_A|T + H_A|T|1 + V2_X|U。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1","%s|%d"]}`,
		tSec, fpV2a, v, fpV1a, tSec, fpV1a, tSec, fpV2x, u)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	_, v2aOK := st.gatewaySeen[fpV2a]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if v1Len != 0 {
		_ = st.Close()
		t.Fatalf("fb292c1-retained synthetic H_A|T|1 must be dropped on legacy fmt=6 load: %d", v1Len)
	}
	if !v2aOK {
		_ = st.Close()
		t.Fatal("V2_A must survive the chained migration")
	}
	if se == nil || !se.Approximate {
		_ = st.Close()
		t.Fatalf("legacy fmt=6 provenance ambiguity must mark series approximate: %+v", se)
	}
	// 重放 A（T+0.10，V2_A 去重）+ 亚秒区分的 B（T+0.20，取整指纹仍 H_A，兼容
	// 条目已丢弃，必须接受）：lifetime 2。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.10},
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("chained fmt5 -> fmt6 -> current must accept distinct B (lifetime 2, not 1): %+v", res.Rows)
	}
}

// TestAIGatewayFmt5GenuineV1OnlyReplayDeduped 验收 R3-P1-02（R14 真正兼容记录）：
// 真正 V1 历史经 5815697 重写为 fmt=5 文档（仅 H_A|T + H_A|T|1，无任何 V2 指纹，
// 1522689 -> 9215ad9 -> 5815697 链路的实际形态）。fmt=5 当前实现无条件丢弃全部
// "|1" 候选：重放 A 的 V1 兼容保护丢失，lifetime 1 -> 2。无真正 V2 指纹时来源
// 明确（纯 V1 携带）：候选全部保留，重放经 V1 兼容集合去重（lifetime 1）。
func TestAIGatewayFmt5GenuineV1OnlyReplayDeduped(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	dir := t.TempDir()
	fpV1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g1", float64(base.Unix())+0.20, 200)
	// 5815697 落盘的 fmt=5 文档：真正历史 V1 双表示，无 V2 指纹。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":5,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d|1"]}`,
		base.Unix(), fpV1, base.Unix(), fpV1, base.Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	_, v1OK := st.gatewaySeenV1[fpV1]
	_, twinOK := st.gatewaySeen[fpV1]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.7"}]
	st.mu.Unlock()
	if !v1OK || !twinOK {
		_ = st.Close()
		t.Fatalf("genuine V1-only fmt=5 carryover must survive upgrade: v1=%v twin=%v", v1OK, twinOK)
	}
	if se != nil && se.Approximate {
		_ = st.Close()
		t.Fatalf("unambiguous V1-only provenance must not mark the series approximate: %+v", se)
	}
	// 重放原观察（全精度 V2 指纹与取整 V1 哈希不同）：经 V1 兼容集合去重，
	// lifetime 保持 1。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g1", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 1 {
		_ = st.Close()
		t.Fatalf("genuine V1-only history must stay deduplicated on replay (1, not 2): %+v", res.Rows)
	}
	st.mu.Lock()
	v1Left := len(st.gatewaySeenV1)
	st.mu.Unlock()
	if v1Left != 0 {
		_ = st.Close()
		t.Fatal("historical V1 entry must be consumed on match")
	}
}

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

// TestAIGatewayFmt6GenuineV1WithUnrelatedV2ReplayDeduped 验收 R3-P1-02（R15
// 反例 E / R17 保守策略）：真正 V1 历史（1522689 链路：H_A|T + H_A|T|1，历史观察
// A 未重放）经 73a0e3c 干净关闭，与无关节点/服务观察 X 的 V2 指纹 V2_X|U（U > T）
// 共存于 fmt=6 文档。R17：无原始 request ID 时 V2 指纹无序列归属，候选自身观察的
// V2 刷新（合成双写）与无关晚秒 V2 盘上不可区分 -> maxV2Second > T 保守丢弃该秒
// "|1" 候选并标 Approximate；重放 A 的全精度 V2 指纹不在集合、V1 兼容条目已丢弃，
// 必须接受（lifetime 2，宁可重放去重损失，不可让合成孪生误拒亚秒区分的 B）。
func TestAIGatewayFmt6GenuineV1WithUnrelatedV2ReplayDeduped(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	tSec := base.Unix()
	u := tSec + 3600 // 无关节点 V2_X 收录秒（T < U）
	dir := t.TempDir()
	fpV1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g1", float64(tSec)+0.20, 200)
	fpV2x := aiGatewayFingerprint("n2", "other", "10.9.9.9", "x1", float64(u)+0.5, 200)
	if fpV1 == fpV2x {
		t.Fatal("fixture requires distinct hashes")
	}
	// 73a0e3c 写出的 fmt=6 文档：H_A|T（9215ad9 无标记孪生）+ H_A|T|1（真正 V1）
	// + V2_X|U（无关节点/服务/IP）。A 无全精度 V2 指纹。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1"]}`,
		tSec, fpV1, tSec, fpV2x, u, fpV1, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	_, twinOK := st.gatewaySeen[fpV1]
	_, v2xOK := st.gatewaySeen[fpV2x]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.7"}]
	st.mu.Unlock()
	if v1Len != 0 {
		_ = st.Close()
		t.Fatalf("fmt=6 genuine V1 with any later V2 second must be conservatively dropped: %d", v1Len)
	}
	if !twinOK || !v2xOK {
		_ = st.Close()
		t.Fatal("unmarked twin and unrelated V2_X must survive upgrade")
	}
	if se == nil || !se.Approximate {
		_ = st.Close()
		t.Fatalf("fmt=6 later-V2 ambiguity must mark series approximate: %+v", se)
	}
	// 重放 A（g1，T+0.20）：全精度 V2 指纹不在集合，V1 兼容条目已丢弃 -> 接受。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g1", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(tSec) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("dropped V1 compat entry must let replay A count (2, not 1): %+v", res.Rows)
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

// TestAIGatewayFmt6ErroneousBaselineLostMigrated 验收 R13-P1-01（R15）：73a0e3c
// 写出的 fmt=6 文档携带 Round-14 重复裁剪反例产生的错误 GwBaselineLost（精确-only
// 序列：lifetime 全部指纹化、GwLegacyAggregate 缺席、无聚合边界）。加载清除该标记
// 后，同秒完成的独立观察 C 正常计数（lifetime 3，分钟桶存在）；旧实现 C 被全
// lifetime count-only 对账预算吞掉（lifetime 2，桶贡献被抑制）。
func TestAIGatewayFmt6ErroneousBaselineLostMigrated(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	mk := minuteKey(tSec)
	dir := t.TempDir()
	fpA := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "a1", float64(tSec), 200)
	fpB := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "b1", float64(tSec), 200)
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.8","requests":2,"last_seen_unix":%d,"gw_baseline_lost":true,"min":{"%d":{"r":2}}}],"gateway_seen":["%s|%d","%s|%d"]}`,
		tSec, mk, fpA, tSec, fpB, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.8"}]
	st.mu.Unlock()
	if se == nil || se.GwBaselineLost {
		_ = st.Close()
		t.Fatalf("fmt=6 erroneous precise-only baseline-lost marker must be migrated: %+v", se)
	}
	// 同秒完成的独立观察 C：正常计数且桶贡献存在。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "c1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("migrated series must count same-second C normally (3, not 2): %+v", res.Rows)
	}
	res = st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "1h"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("C bucket contribution must be present: %+v", res.Rows)
	}
}

// TestAIGatewayFmt6LegitimateAggregateLossPreserved 验收 R13-P1-01（R16）：73a0e3c
// 写出的 fmt=6 文档早于 GwLegacyAggregate 字段，合法历史聚合丢失序列
// （requests=100、approximate=true、gw_baseline_lost=true、无指纹、无聚合边界）
// 与错误精确-only 状态盘上同形。GwLegacyAggregate 缺席不得清除合法标记：加载保留
// GwBaselineLost 并记录聚合来源，重放 100 条历史精确观察（完成时间 T-99..T）经
// count-only 对账预算逐条对账，lifetime 保持 100（旧实现清除标记后首批精确观察
// 以全 lifetime 重建预算失败，lifetime 200）。
func TestAIGatewayFmt6LegitimateAggregateLossPreserved(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	dir := t.TempDir()
	// 73a0e3c 落盘的 fmt=6 文档：合法历史聚合丢失，无指纹、无高水位、无边界、
	// 无 gw_legacy_aggregate（字段缺席）。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d,"gw_baseline_lost":true}]}`,
		tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if se == nil || !se.GwBaselineLost || !se.GwLegacyAggregate || !se.Approximate {
		_ = st.Close()
		t.Fatalf("legitimate fmt=6 aggregate loss must keep baseline-lost + aggregate provenance: %+v", se)
	}
	// 重放 100 条历史精确观察（完成时间 T-99..T，均不晚于历史最后观察时间）：
	// count-only 对账预算逐条对账，lifetime 保持 100。
	var obs []protocol.AIGatewayIPObservation
	for i := 0; i < 100; i++ {
		obs = append(obs, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("p%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(tSec - 99 + int64(i)),
		})
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st.Close()
		t.Fatalf("legitimate fmt=6 aggregate loss must reconcile 100 historical observations (100, not 200): %+v", res.Rows)
	}
	if left := aiAggBoundaryTotal(st, "n1|svc|gw|10.0.0.1"); left != 0 {
		_ = st.Close()
		t.Fatalf("conservative budget must be exhausted by the batch: %d", left)
	}
}

// TestAIGatewayFmt6GenuineV1TwoUnrelatedLaterV2ReplayDeduped 验收 R3-P1-02
// （R16 反例 F / R17 保守策略）：真正 V1 历史（H_A|T + H_A|T|1，A 无全精度 V2
// 指纹）经 73a0e3c 干净关闭于 fmt=6 文档，无任何 V2 指纹共存（maxV2Second 不存在）。
// R17：无原始 request ID 时，"候选自身观察的 V2 被刷新到更晚秒（合成双写）"与
// "更晚 V2 全属无关节点/服务/IP（真正携带）"盘上不可区分；唯一无歧义的保留条件是
// 文档不存在晚秒 V2。纯 V1 携带保留：重放 A 经 V1 兼容集合去重（lifetime 1）；
// 任一无关晚秒 V2（V2_X|U / V2_Y|V）都触发保守丢弃（见
// TestAIGatewayFmt6GenuineV1WithUnrelatedV2ReplayDeduped）。
func TestAIGatewayFmt6GenuineV1TwoUnrelatedLaterV2ReplayDeduped(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	tSec := base.Unix()
	dir := t.TempDir()
	fpV1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g1", float64(tSec)+0.20, 200)
	// 73a0e3c 写出的 fmt=6 文档：H_A|T + H_A|T|1（真正 V1），无 V2 指纹。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d|1"]}`,
		tSec, fpV1, tSec, fpV1, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	_, v1OK := st.gatewaySeenV1[fpV1]
	_, twinOK := st.gatewaySeen[fpV1]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.7"}]
	st.mu.Unlock()
	if !v1OK || !twinOK {
		_ = st.Close()
		t.Fatalf("genuine V1 carryover without any later V2 must survive fmt=6 load: v1=%v twin=%v", v1OK, twinOK)
	}
	if se == nil || se.Approximate {
		_ = st.Close()
		t.Fatalf("unambiguous genuine V1 provenance must not mark the series approximate: %+v", se)
	}
	// 重放 A（g1，T+0.20）：全精度 V2 指纹不在 V2 集合，经 V1 兼容集合去重，
	// lifetime 保持 1。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g1", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(tSec) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 1 {
		_ = st.Close()
		t.Fatalf("genuine V1-only fmt=6 history must stay deduplicated (1, not 2): %+v", res.Rows)
	}
	st.mu.Lock()
	v1Left := len(st.gatewaySeenV1)
	st.mu.Unlock()
	if v1Left != 0 {
		_ = st.Close()
		t.Fatal("historical V1 entry must be consumed on match")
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
func TestAIGatewayStaleHighWaterUpgradeReentry(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	tSec := now.Unix() - 30
	fpA := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "a1", float64(tSec), 200)
	fpB := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "a2", float64(tSec+1), 200)
	// 7aa4fa3 落盘的 fmt=7 文档：轮询 1 聚合 X=1（HW=1，更新时间 T），轮询 2 recent-only
	// 接受 a2（HW 停在 1，序列 lifetime=2，LastSeen=T+1 严格晚于 HW 更新时间）。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.8","requests":2,"approximate":true,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d"],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.8","r":1,"u":%d}]}`,
		tSec+1, fpA, tSec, fpB, tSec+1, tSec)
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
		t.Fatalf("stale high-water mark must be reconciled to series lifetime on load (2, not 1): %+v", hw)
	}
	// 轮询 3：X 以聚合 3 重进 Top-32；a1/a2 去重、a3 新接受。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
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
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("stale high-water re-entry after upgrade must yield lifetime 3 (not 4): %+v", res.Rows)
	}
}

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

// TestAIGatewayFmt6PreciseOnlyRealRidFingerprintClearsBaselineLost 验收
// R13-P1-01（R17 反例 P1）：精确-only 序列的 fmt=6 文档使用重导出网格外的真实
// request ID（"req-1"/"req-2"/"req-3"）、状态码 503、完成时间 T+0.15（非十分位网格）。
// 文档无标记 V2 指纹总数（3）>= lifetime（3）证明 24h 窗口内全量指纹化 -> 清除
// GwBaselineLost；重放 3 条历史观察全部去重（lifetime 保持 3），第 4 条独立观察正常
// 计数（4）。旧实现以有界 RID/状态/时间网格重导出指纹，真实 "req-1"/503/0.15s 全不
// 命中 -> 误判历史聚合丢失，GwBaselineLost 保留，count-only 预算吞掉同窗观察。
func TestAIGatewayFmt6PreciseOnlyRealRidFingerprintClearsBaselineLost(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	dir := t.TempDir()
	fp1 := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "req-1", float64(tSec)+0.15, 503)
	fp2 := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "req-2", float64(tSec)+0.15, 503)
	fp3 := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "req-3", float64(tSec)+0.15, 503)
	if fp1 == fp2 || fp2 == fp3 || fp1 == fp3 {
		t.Fatal("fixture requires distinct hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.8","requests":3,"last_seen_unix":%d,"gw_baseline_lost":true}],"gateway_seen":["%s|%d","%s|%d","%s|%d"]}`,
		tSec, fp1, tSec, fp2, tSec, fp3, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.8"}]
	st.mu.Unlock()
	if se == nil || se.GwBaselineLost {
		_ = st.Close()
		t.Fatalf("fmt=6 precise-only (V2 count >= lifetime) must clear baseline-lost: %+v", se)
	}
	// 重放 3 条历史观察（全部去重）+ 第 4 条独立观察（正常计数）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "req-1", ClientIP: "10.0.0.8", Status: 503, FinishedAtUnix: float64(tSec) + 0.15},
		{RequestID: "req-2", ClientIP: "10.0.0.8", Status: 503, FinishedAtUnix: float64(tSec) + 0.15},
		{RequestID: "req-3", ClientIP: "10.0.0.8", Status: 503, FinishedAtUnix: float64(tSec) + 0.15},
		{RequestID: "req-4", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec) + 0.25},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 4 {
		_ = st.Close()
		t.Fatalf("precise-only replay must dedup 3 and count the 4th (4, not 3): %+v", res.Rows)
	}
}

// TestAIGatewayFmt6SingleFingerprintHundredRequestsKeepsBaselineLost 验收
// R13-P1-01（R17 反例 P2）：合法 fmt=6 聚合丢失序列（Requests=100、approximate、
// gw_baseline_lost）文档仅含 1 条 RecentRequests 风格 V2 指纹。1 < 100 -> 不能证明
// 24h 窗口内全量指纹化，必须保留 GwBaselineLost 并记录聚合来源；重放 100 条历史精确
// 观察（T-99..T）经 count-only 对账预算逐条对账，lifetime 保持 100（旧实现对账失败
// 重放为 200）。
func TestAIGatewayFmt6SingleFingerprintHundredRequestsKeepsBaselineLost(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	dir := t.TempDir()
	fpRecent := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "recent1", float64(tSec), 200)
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d,"gw_baseline_lost":true}],"gateway_seen":["%s|%d"]}`,
		tSec, fpRecent, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if se == nil || !se.GwBaselineLost || !se.GwLegacyAggregate || !se.Approximate {
		_ = st.Close()
		t.Fatalf("fmt=6 single-fingerprint 100-request aggregate loss must keep baseline-lost + aggregate provenance: %+v", se)
	}
	// 重放 100 条历史精确观察（T-99..T，均不晚于历史最后观察时间）：count-only 对账
	// 预算逐条对账，lifetime 保持 100。
	var obs []protocol.AIGatewayIPObservation
	for i := 0; i < 100; i++ {
		obs = append(obs, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("p%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(tSec - 99 + int64(i)),
		})
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st.Close()
		t.Fatalf("fmt=6 single-fingerprint aggregate loss must reconcile 100 historical observations (100, not 200): %+v", res.Rows)
	}
	if left := aiAggBoundaryTotal(st, "n1|svc|gw|10.0.0.1"); left != 0 {
		_ = st.Close()
		t.Fatalf("conservative budget must be exhausted by the batch: %d", left)
	}
}

// TestAIGatewayFmt6MultiServiceAggregateLossNotClearedByOtherServiceV2 验收
// R13-P1-01（R18 反例 Q1）：多服务 fmt=6 文档，服务 A 合法历史聚合丢失（100 reqs /
// 0 指纹 / approximate / gw_baseline_lost），服务 B 100 条 V2 指纹（100 reqs）。旧实现
// 以文档全局 len(v2Only)（100）>= 单序列 se.Requests（100）误清 A 的标记：A 的
// lifetime 100 被当作精确-only，重放 100 条历史精确观察整体重计为 200。修复后
// genuineV2Count（100）必须覆盖全文档网关 lifetime 总和（200）才清除，A 保留
// GwBaselineLost + GwLegacyAggregate；重放经 count-only 对账预算逐条对账，lifetime
// 保持 100。
func TestAIGatewayFmt6MultiServiceAggregateLossNotClearedByOtherServiceV2(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	dir := t.TempDir()
	var fps []string
	for i := 0; i < 100; i++ {
		fp := aiGatewayFingerprint("n1", "svc", "10.0.0.2", fmt.Sprintf("b%d", i), float64(tSec)+float64(i)/100, 200)
		fps = append(fps, fmt.Sprintf(`"%s|%d"`, fp, tSec))
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d,"gw_baseline_lost":true},{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.2","requests":100,"last_seen_unix":%d}],"gateway_seen":[%s]}`,
		tSec, tSec, strings.Join(fps, ","))
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	seA := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	seB := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.2"}]
	st.mu.Unlock()
	if seA == nil || !seA.GwBaselineLost || !seA.GwLegacyAggregate || !seA.Approximate {
		_ = st.Close()
		t.Fatalf("multi-service fmt=6: service A aggregate loss must keep baseline-lost + aggregate provenance: %+v", seA)
	}
	if seB == nil || seB.GwBaselineLost {
		_ = st.Close()
		t.Fatalf("service B must stay unaffected: %+v", seB)
	}
	// 重放服务 A 的 100 条历史精确观察（T-99..T）：count-only 对账预算逐条对账，
	// lifetime 保持 100。
	var obs []protocol.AIGatewayIPObservation
	for i := 0; i < 100; i++ {
		obs = append(obs, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("p%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(tSec - 99 + int64(i)),
		})
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st.Close()
		t.Fatalf("service A must reconcile 100 historical observations (100, not 200): %+v", res.Rows)
	}
	if left := aiAggBoundaryTotal(st, "n1|svc|gw|10.0.0.1"); left != 0 {
		_ = st.Close()
		t.Fatalf("conservative budget must be exhausted by the batch: %d", left)
	}
}

// TestAIGatewayFmt6PureV1TwinsNotCountedAsPreciseFingerprints 验收 R13-P1-01
// （R18 反例 Q2）：多服务 fmt=6 文档，服务 A 合法聚合丢失（3 reqs / 0 指纹 /
// approximate / gw_baseline_lost），服务 B 3 对纯 V1 孪生（H|T + H|T|1，3 reqs）。
// 旧实现把无标记 V1 孪生计入 len(v2Only)（3）>= se.Requests（3）误清 A 的标记。
// 修复后孪生无标记条目不计入 genuineV2Count（0），A 保留标记；重放 3 条历史精确
// 观察经预算对账，lifetime 保持 3。
func TestAIGatewayFmt6PureV1TwinsNotCountedAsPreciseFingerprints(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	dir := t.TempDir()
	var seen []string
	for i := 0; i < 3; i++ {
		fp := aiGatewayFingerprintV1("n1", "svc", "10.0.0.2", fmt.Sprintf("b%d", i), float64(tSec), 200)
		seen = append(seen, fmt.Sprintf(`"%s|%d"`, fp, tSec), fmt.Sprintf(`"%s|%d|1"`, fp, tSec))
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":3,"approximate":true,"last_seen_unix":%d,"gw_baseline_lost":true},{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.2","requests":3,"last_seen_unix":%d}],"gateway_seen":[%s]}`,
		tSec, tSec, strings.Join(seen, ","))
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	seA := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	v1Len := len(st.gatewaySeenV1)
	st.mu.Unlock()
	if seA == nil || !seA.GwBaselineLost || !seA.GwLegacyAggregate {
		_ = st.Close()
		t.Fatalf("pure-V1 twins must not clear service A baseline-lost: %+v", seA)
	}
	if v1Len != 3 {
		_ = st.Close()
		t.Fatalf("service B pure V1 carryover must survive: %d", v1Len)
	}
	// 重放服务 A 的 3 条历史精确观察：count-only 对账预算逐条对账，lifetime 保持 3。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "pa1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec - 2)},
		{RequestID: "pa2", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec - 1)},
		{RequestID: "pa3", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("service A must reconcile 3 historical observations (3, not 6): %+v", res.Rows)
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

// TestAIGatewayStaleHighWaterUpgradeReentrySameSecond 验收 R2-P1-02（R18 反例
// M'）：反例 M 的同秒变体——a2 完成于 T+0.75（int64 截断为 T，与 hw.UpdatedAt
// 同秒），se.LastSeen > hw.UpdatedAt 不再成立，旧实现完全不对账（HW 停在 1）：
// 轮询 3 中 a1/a2 均去重（covered 空），聚合增量 2 全额计入，lifetime 4。修复后
// 无早于 hwMin 的分钟桶时以序列 lifetime 对账（HW -> 2），聚合增量 1 经 covered
// 扣减为 0，lifetime 3。
func TestAIGatewayStaleHighWaterUpgradeReentrySameSecond(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	tSec := now.Unix() - 30
	mk := minuteKey(tSec)
	fpA := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "a1", float64(tSec)+0.05, 200)
	fpB := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "a2", float64(tSec)+0.75, 200)
	if fpA == fpB {
		t.Fatal("fixture requires distinct hashes")
	}
	// 7aa4fa3 落盘的 fmt=7 文档：轮询 1 聚合 X=1（HW=1，更新时间 T），轮询 2
	// recent-only 接受 a2（HW 停在 T，序列 lifetime=2，LastSeen=T，分钟桶 T 内 2 条）。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.8","requests":2,"approximate":true,"last_seen_unix":%d,"min":{"%d":{"r":2}}}],"gateway_seen":["%s|%d","%s|%d"],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.8","r":1,"u":%d}]}`,
		tSec, mk, fpA, tSec, fpB, tSec, tSec)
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
		t.Fatalf("same-second stale high-water must be reconciled to series lifetime (2, not 1): %+v", hw)
	}
	// 轮询 3：X 以聚合 3 重进 Top-32；a1/a2 去重、a3 新接受。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "a1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec) + 0.05},
			{RequestID: "a2", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec) + 0.75},
			{RequestID: "a3", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec) + 2},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.8", Requests: 3},
		},
	}, now.Add(2*time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("same-second stale high-water re-entry after upgrade must yield lifetime 3 (not 4): %+v", res.Rows)
	}
}

// TestAIGatewayFmt6ConsumedV1LeftoverCrossSeriesKeepsBaselineLost 验收 R13-P1-01
// （R19 反例 R19-P1-01）：多网关序列 fmt=6 文档，服务 A 合法聚合丢失（1 req /
// approximate / gw_baseline_lost / 0 指纹），服务 B 的 b1（完成时间 T-0.8）曾以 V1
// 记录并在兼容路径消费，留下已消费 V1 残留的无标记哈希 H1(b1)|T 与消费时登记的
// V2 指纹 H2(b1)|T+15（均无 "|1" 孪生，genuineV2Count=2 >= totalGatewayRequests=2）。
// 旧实现以全局指纹计数误清 A 的标记：重放 A 已计入历史的精确观察 a1@T 直接
// lifetime+1（2）。修复后多网关序列文档无逐序列指纹归属，A 保留 GwBaselineLost +
// GwLegacyAggregate，重放经 count-only 对账预算对账，lifetime 保持 1。
func TestAIGatewayFmt6ConsumedV1LeftoverCrossSeriesKeepsBaselineLost(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 120
	dir := t.TempDir()
	h1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.2", "b1", float64(tSec)-0.8, 200)
	h2 := aiGatewayFingerprint("n1", "svc", "10.0.0.2", "b1", float64(tSec)-0.8, 200)
	if h1 == h2 {
		t.Fatal("fixture requires distinct hashes")
	}
	// 73a0e3c 写出的 fmt=6 文档：A 聚合丢失（无指纹、无高水位/基线/边界），
	// B 携带已消费 V1 残留 H1|T 与消费登记的 V2 指纹 H2|T+15。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"approximate":true,"last_seen_unix":%d,"gw_baseline_lost":true,"min":{"%d":{"r":1}}},{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.2","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d"]}`,
		tSec, minuteKey(tSec), tSec+15, h1, tSec, h2, tSec+15)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	seA := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	seB := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.2"}]
	st.mu.Unlock()
	if seA == nil || !seA.GwBaselineLost || !seA.GwLegacyAggregate || !seA.Approximate {
		_ = st.Close()
		t.Fatalf("multi-series fmt=6 consumed-V1 leftover must not clear service A baseline-lost: %+v", seA)
	}
	if seB == nil || seB.GwBaselineLost || seB.Requests != 1 {
		_ = st.Close()
		t.Fatalf("service B must stay unaffected: %+v", seB)
	}
	// 重放 A 已计入历史的精确观察 a1@T：count-only 对账预算逐条对账，lifetime 保持 1。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "a1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 1 {
		_ = st.Close()
		t.Fatalf("service A replay of its own historical observation must reconcile (1, not 2): %+v", res.Rows)
	}
	if left := aiAggBoundaryTotal(st, "n1|svc|gw|10.0.0.1"); left != 0 {
		_ = st.Close()
		t.Fatalf("conservative budget must be exhausted by the replay: %d", left)
	}
}

// TestAIGatewayStaleHighWaterUpgradeReentryPreMinuteBucket 验收 R2-P1-02（R19
// 反例 R19-P1-02）：7aa4fa3 落盘的 fmt=7 文档，早期分钟桶（hwMin 前一分钟 1 条）
// 与 hwMin 同分钟的 recent-only 增量（1 条，完成时间晚于 hw.UpdatedAt）共存：
// pre(1) == HW(1) 证明 HW 在 hw.UpdatedAt 时完全来自 pre，Minute[hwMin] 的
// recent-only 请求全部为 hw.UpdatedAt 之后流量。旧实现仅吸收严格晚于 hwMin 的
// 分钟桶（post=0），HW 停在 1：聚合以 3 重进 Top-32 时 a2 去重、a3 新接受
// （covered=1），聚合增量 2 只扣 1，lifetime 4。修复后 HW 以 curMin + post 推进
// 到 2，聚合增量 1 经 covered 扣减为 0，lifetime 3。
func TestAIGatewayStaleHighWaterUpgradeReentryPreMinuteBucket(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	m := minuteKey(now.Unix() - 120)
	tA1 := m - 5  // 聚合 a1（上一分钟）
	tA2 := m + 20 // recent-only a2（hw.UpdatedAt 所在分钟，晚于 hw.UpdatedAt）
	tA3 := m + 35 // 重进聚合的新观察
	fpA1 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "a1", float64(tA1), 200)
	fpA2 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "a2", float64(tA2), 200)
	if fpA1 == fpA2 {
		t.Fatal("fixture requires distinct hashes")
	}
	// 7aa4fa3 落盘的 fmt=7 文档：轮询 1 聚合 1（HW=1，更新于 m+5），轮询 2
	// recent-only 接受 a2（HW 停在 m+5，序列 lifetime=2，LastSeen=m+20）。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":2,"approximate":true,"last_seen_unix":%d,"min":{"%d":{"r":1},"%d":{"r":1}}}],"gateway_seen":["%s|%d","%s|%d"],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.1","r":1,"u":%d}]}`,
		tA2, minuteKey(tA1), m, fpA1, tA1, fpA2, tA2, m+5)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	hw := st.gwHighWater["n1|svc|gw|10.0.0.1"]
	st.mu.Unlock()
	if hw.Counts.Requests != 2 {
		_ = st.Close()
		t.Fatalf("stale high-water with pre-hwMin bucket must absorb the hwMin minute bucket when LastSeen > UpdatedAt (2, not 1): %+v", hw)
	}
	// 轮询 3：X 以聚合 3 重进 Top-32；a2 去重、a3 新接受。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "a2", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tA2)},
			{RequestID: "a3", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tA3)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.1", Requests: 3},
		},
	}, now.Add(2*time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("stale high-water re-entry with pre-hwMin bucket must yield lifetime 3 (not 4): %+v", res.Rows)
	}
}

// TestAIGatewayFmt6SingleSeriesConsumedV1LeftoverKeepsBaselineLost 验收 R20-P1-01
// （R19 反例 R19-P1-01 的单序列变体）：单网关序列 fmt=6 文档，序列合法聚合丢失
// （Requests=2、approximate、gw_baseline_lost、LastSeen=T、无高水位/基线/边界），
// 其 b1（完成时间 T-0.8）曾以 V1 记录并经兼容路径消费，留下已消费 V1 残留的无标记
// 哈希 H1(b1)|T 与消费时登记的 V2 指纹 H2(b1)|T+15（均无 "|1" 孪生，
// genuineV2Count(2) == totalGatewayRequests(2)，而 a1 为聚合-only）。旧实现仅按
// 哈希基数清除标记：重放 a1 找不到自身指纹也没有对账预算，直接 lifetime+1（3）。
// 修复后 H2 收录秒 T+15 晚于序列最后观察 T（V1 残留在聚合快照之后被刷新/消费），
// 基数相等不能证明逐请求归属：保留 GwBaselineLost 并记录聚合来源，重放 a1@T 经
// count-only 对账预算对账，lifetime 保持 2。
func TestAIGatewayFmt6SingleSeriesConsumedV1LeftoverKeepsBaselineLost(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 120
	dir := t.TempDir()
	h1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "b1", float64(tSec)-0.8, 200)
	h2 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "b1", float64(tSec)-0.8, 200)
	if h1 == h2 {
		t.Fatal("fixture requires distinct hashes")
	}
	// 73a0e3c 写出的 fmt=6 文档：单序列聚合丢失，gateway_seen 携带已消费 V1
	// 残留 H1|T 与消费登记的 V2 指纹 H2|T+15（T+15 晚于 LastSeen=T）。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":2,"approximate":true,"last_seen_unix":%d,"gw_baseline_lost":true}],"gateway_seen":["%s|%d","%s|%d"]}`,
		tSec, h1, tSec, h2, tSec+15)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if se == nil || !se.GwBaselineLost || !se.GwLegacyAggregate || !se.Approximate {
		_ = st.Close()
		t.Fatalf("single-series fmt=6 consumed-V1 leftover registered after LastSeen must keep baseline-lost + aggregate provenance: %+v", se)
	}
	// 重放 a1@T（聚合-only 历史请求，无自身指纹）：count-only 对账预算对账，
	// lifetime 保持 2（旧实现清除标记后直接 +1 为 3）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "a1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("single-series replay of aggregate-only observation must reconcile (2, not 3): %+v", res.Rows)
	}
}

// TestAIGatewayStaleHighWaterUpgradeReentrySameSecondPreMinuteBucket 验收
// R20-P1-02（R18 反例 M' 与 R19 反例 R19-P1-02 的组合）：7aa4fa3 落盘的 fmt=7
// 文档，早期分钟桶（hwMin 前一分钟聚合 a1，1 条）与 hw.UpdatedAt 同分钟的
// recent-only 增量共存：a2 完成于 M+5.75（int64 截断为与 hw.UpdatedAt 同秒
// M+5），se.LastSeen == hw.UpdatedAt 使旧实现的严格大于判定失效，curMin
// （Minute[M] = a2）不被吸收，HW 停在 1：聚合以 3 重进 Top-32 时 a2 去重、a3
// 新接受，聚合增量 2 只扣 covered 的 1，lifetime 4。修复后 pre(1) <= HW(1)
// 证明 HW 在 hw.UpdatedAt 完全来自 pre，hwMin 分钟桶全部为 hw.UpdatedAt 之后
// 的 recent-only 流量，curMin 随 post 吸收（HW -> 2），聚合增量 1 经 covered
// 扣减为 0，lifetime 3。
func TestAIGatewayStaleHighWaterUpgradeReentrySameSecondPreMinuteBucket(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	m := minuteKey(now.Unix() - 120)
	tA1 := m - 5     // 聚合 a1（上一分钟）
	tHW := m + 5     // hw 最后一次聚合更新 == 序列 LastSeen（a2 完成于 M+5.75，截断同秒）
	tA2 := m + 5     // a2 完成秒（int64 截断）
	tA3 := m + 35    // 重进聚合的新观察
	tA2Reg := m + 20 // a2 recent-only 接受（登记收录秒）
	fpA1 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "a1", float64(tA1), 200)
	fpA2 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "a2", float64(tA2)+0.75, 200)
	if fpA1 == fpA2 {
		t.Fatal("fixture requires distinct hashes")
	}
	// 7aa4fa3 落盘的 fmt=7 文档：轮询 1（M+5）聚合 1（HW=1，更新于 M+5）；轮询 2
	// （M+20）recent-only 接受 a2（HW 停在 M+5，LastSeen=M+5，分钟桶 M-60 与 M 各 1 条）。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":2,"approximate":true,"last_seen_unix":%d,"min":{"%d":{"r":1},"%d":{"r":1}}}],"gateway_seen":["%s|%d","%s|%d"],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.1","r":1,"u":%d}]}`,
		tHW, minuteKey(tA1), m, fpA1, tHW, fpA2, tA2Reg, tHW)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	hw := st.gwHighWater["n1|svc|gw|10.0.0.1"]
	st.mu.Unlock()
	if hw.Counts.Requests != 2 {
		_ = st.Close()
		t.Fatalf("stale high-water with pre-hwMin bucket and equal LastSeen must absorb the hwMin minute bucket when pre <= HW (2, not 1): %+v", hw)
	}
	// 轮询 3（M+35）：X 以聚合 3 重进 Top-32；a2 去重、a3 新接受。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "a2", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tA2) + 0.75},
			{RequestID: "a3", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tA3)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.1", Requests: 3},
		},
	}, now.Add(2*time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("stale high-water re-entry with equal LastSeen and pre-hwMin bucket must yield lifetime 3 (not 4): %+v", res.Rows)
	}
}

// TestAIGatewayFmt6SameSecondConsumedV1LeftoverKeepsBaselineLost 验收 R21-P1-06
// （R20-P1-01 同秒变体）：单网关序列 fmt=6 文档，序列合法聚合丢失
// （Requests=2、approximate、gw_baseline_lost、LastSeen=T、无高水位/基线/边界），
// 其 b1（完成时间 T-0.8）曾以 V1 记录并经兼容路径消费，留下已消费 V1 残留的无标记
// 哈希 H1(b1)|T 与消费时登记的 V2 指纹 H2(b1)|T（收录秒同为 T，无 "|1" 孪生，
// genuineV2Count(2) == totalGatewayRequests(2)，maxV2Second == LastSeen == T，
// a1 为聚合-only）。旧实现以基数相等 + 同秒时序证明逐请求归属误清标记：重放 a1
// 找不到自身指纹也没有对账预算，直接 lifetime+1（3）。R21-P1-06：一个请求经 V1
// 兼容路径消费留下 2 个无标记哈希，与 2 个独立请求各 1 个哈希盘上同形，approximate
// 序列指纹基数永远不能证明逐请求归属，一律保留标记并记录聚合来源；重放 a1@T 经
// count-only 对账预算对账，lifetime 保持 2。
func TestAIGatewayFmt6SameSecondConsumedV1LeftoverKeepsBaselineLost(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 120
	dir := t.TempDir()
	h1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "b1", float64(tSec)-0.8, 200)
	h2 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "b1", float64(tSec)-0.8, 200)
	if h1 == h2 {
		t.Fatal("fixture requires distinct hashes")
	}
	// 73a0e3c 写出的 fmt=6 文档：单序列聚合丢失，gateway_seen 携带已消费 V1
	// 残留 H1|T 与消费登记的 V2 指纹 H2|T（收录秒同为 T）。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":2,"approximate":true,"last_seen_unix":%d,"gw_baseline_lost":true}],"gateway_seen":["%s|%d","%s|%d"]}`,
		tSec, h1, tSec, h2, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if se == nil || !se.GwBaselineLost || !se.GwLegacyAggregate || !se.Approximate {
		_ = st.Close()
		t.Fatalf("same-second fmt=6 consumed-V1 leftover must keep baseline-lost + aggregate provenance: %+v", se)
	}
	// 重放 a1@T（聚合-only 历史请求，无自身指纹）：count-only 对账预算对账，
	// lifetime 保持 2（旧实现清除标记后直接 +1 为 3）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "a1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("same-second replay of aggregate-only observation must reconcile (2, not 3): %+v", res.Rows)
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
func TestAIGatewayStaleHighWaterUnrelatedSeriesFingerprintNoOverAdvance(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	m := minuteKey(now.Unix() - 120)
	fpB := aiGatewayFingerprint("n1", "svc", "10.0.0.2", "b1", float64(m+18), 200)
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[`+
		`{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":20,"approximate":true,"last_seen_unix":%d,"min":{"%d":{"r":10},"%d":{"r":10}}},`+
		`{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.2","requests":1,"approximate":true,"last_seen_unix":%d,"min":{"%d":{"r":1}}}`+
		`],"gateway_seen":["%s|%d"],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.1","r":10,"u":%d}]}`,
		m+15, m-60, m, m+20, m, fpB, m+20, m+15)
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
		t.Fatalf("unrelated series fingerprint must not absorb this series' curMin (10, not 20): %+v", hw)
	}
	// M+30 重置后聚合增长到 20：增量 10。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 20}},
	}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 30 {
		_ = st.Close()
		t.Fatalf("unrelated series fingerprint must not swallow the post-reset delta (30, not 20): %+v", res.Rows)
	}
}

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
func TestAIGatewayFingerprintStatusChangeStableRequestIDDedup(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	dir := t.TempDir()
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 0, FinishedAtUnix: float64(tSec)},
	}}, now)
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now.Add(30*time.Second))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 1 {
		_ = st.Close()
		t.Fatalf("status change with stable request ID must deduplicate (1, not 2): %+v", res.Rows)
	}
	// fmt=8 旧格式指纹兼容：盘上为含状态码的旧 V2 哈希，重放同观察去重。
	dir2 := t.TempDir()
	fpOld := aiGatewayFingerprintPreStatus("n1", "svc", "10.0.0.9", "r9", float64(tSec), 200)
	doc2 := fmt.Sprintf(`{"version":2,"gw_seen_fmt":8,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.9","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d"]}`,
		tSec, fpOld, tSec)
	if err := os.WriteFile(filepath.Join(dir2, "ai-ip-stats.json"), []byte(doc2), 0o600); err != nil {
		t.Fatal(err)
	}
	st2 := newAIIPStatsStore(dir2)
	defer func() { _ = st2.Close() }()
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r9", ClientIP: "10.0.0.9", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now)
	res2 := st2.query(nil, aiIPQueryFilter{IP: "10.0.0.9", Window: "all"}, 0)
	if res2.TotalReqs != 1 {
		_ = st2.Close()
		t.Fatalf("pre-status legacy fingerprint replay must deduplicate via compat set (1, not 2): %+v", res2.Rows)
	}
}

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
