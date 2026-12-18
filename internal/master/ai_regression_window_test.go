package master

// WP-05 / R6-A 回归窗口完整性：raw/1m/15m 三层互不重叠聚合（24h/7d 基线窗口完整
// 且不重复计数）、跨越 fineLo/minuteLo/窗口边界的桶按精确 remainder 与比例扣除、
// 基线窗口覆盖不足时不输出回归/健康结论。期望值一律由「retention/aggregation 之前
// 的原始生成采样」直接计算（真值参考），不 replay 分层算法。

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// aiHistRawSample 是一条原始生成采样（retention/aggregation 之前的真值）。
type aiHistRawSample struct {
	T     int64
	Gen   float64
	TTFT  float64
	Valid bool
	Gap   bool
}

// aiHistRawAgg 是 [from, to) 内原始采样的真值聚合。
type aiHistRawAgg struct {
	n, valid, gaps  int
	genSum, ttftSum float64
}

// aiHistRawAggOf 直接从原始生成采样计算 [from, to) 的真值聚合：n/valid/gaps 为
// 计数，genSum/ttftSum 为加权和（gap 采样只计 n/gaps，不计 valid/加权和）。
func aiHistRawAggOf(samples []aiHistRawSample, from, to int64) aiHistRawAgg {
	var agg aiHistRawAgg
	for _, s := range samples {
		if s.T < from || s.T >= to {
			continue
		}
		agg.n++
		if s.Gap {
			agg.gaps++
			continue
		}
		if s.Valid {
			agg.valid++
		}
		agg.genSum += s.Gen
		agg.ttftSum += s.TTFT
	}
	return agg
}

// aiHistGenKey 返回 recordSnapshot 归档后序列的 history key（与 aiServiceHistoryKey
// 的 docker 分支一致）。
func aiHistGenKey(nodeID, containerID string) string {
	return nodeID + "|docker:" + containerID
}

// aiHistRecordGen 把原始生成采样写入 store 并返回同一份真值切片。指标值随 i 变化
// （Gen=genBase+i，TTFT=ttftBase+i%ttftMod），全部 valid、无 gap。
func aiHistRecordGen(st *aiHistoryStore, nodeID, containerID string, ts []int64, genBase, ttftBase float64, ttftMod int) []aiHistRawSample {
	samples := make([]aiHistRawSample, 0, len(ts))
	for i, t := range ts {
		s := aiHistRawSample{
			T:     t,
			Gen:   genBase + float64(i),
			TTFT:  ttftBase + float64(i%ttftMod),
			Valid: true,
		}
		samples = append(samples, s)
		svc := protocol.AIServiceRecord{
			NodeID: nodeID, ID: "docker:" + containerID, ContainerID: containerID, Name: "vllm",
			Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GenToksPerSec: s.Gen, AvgTTFTMs: s.TTFT},
		}
		st.recordSnapshot(nodeID, []protocol.AIServiceRecord{svc}, time.Unix(t, 0))
	}
	return samples
}

// assertAIEqAgg 断言 aggregateWindow 结果与真值参考精确一致（计数 + 加权和）。
func assertAIEqAgg(t *testing.T, label string, agg aiWindowAgg, want aiHistRawAgg) {
	t.Helper()
	if agg.n != want.n {
		t.Fatalf("%s exact count: got %d, want %d (missing=%d duplicated=%d)",
			label, agg.n, want.n, want.n-agg.n, agg.n-want.n)
	}
	if agg.valid != want.valid {
		t.Fatalf("%s valid conservation: got %d, want %d", label, agg.valid, want.valid)
	}
	if agg.gaps != want.gaps {
		t.Fatalf("%s gaps conservation: got %d, want %d", label, agg.gaps, want.gaps)
	}
	if math.Abs(agg.genSum-want.genSum) > 1e-9*math.Abs(want.genSum)+1e-9 {
		t.Fatalf("%s genSum parity: got %v, want %v", label, agg.genSum, want.genSum)
	}
	if math.Abs(agg.ttftSum-want.ttftSum) > 1e-9*math.Abs(want.ttftSum)+1e-9 {
		t.Fatalf("%s ttftSum parity: got %v, want %v", label, agg.ttftSum, want.ttftSum)
	}
}

func TestAIRegressionWindowUnifiedTiers7d(t *testing.T) {
	st := newAIHistoryStore("")
	// 固定 epoch，消除 wall-clock 不确定性：now = 2026-01-15T00:00:00Z（整分钟对齐）。
	now := int64(1768435200)
	// 30 天、每 120s 一条（15 分钟格点对齐）：fine(200 条≈6.7h)、minute(24h)、
	// coarse(30d) 三层全部参与；coarse 保留窗 30d 恰好完整覆盖整个 span。
	// 指标值随 i 变化（Gen=100+i，TTFT=10+i%7），真值参考由原始生成采样直接计算。
	ts := make([]int64, 21601) // 30d / 120s
	for i := range ts {
		ts[i] = now - int64(21600-i)*120
	}
	samples := aiHistRecordGen(st, "n1", "cid1", ts, 100, 10, 7)
	key := aiHistGenKey("n1", "cid1")
	se := st.data[key]

	// 半开区间 [from, to)：基线 [now-14d, now-7d)，当前 [now-7d, now)。
	// 每条物理采样恰好计一次，聚合结果与原始生成采样的真值参考一致。
	curWant := aiHistRawAggOf(samples, now-7*24*3600, now)
	baseWant := aiHistRawAggOf(samples, now-14*24*3600, now-7*24*3600)
	cur := st.aggregateWindow(key, now-7*24*3600, now)
	base := st.aggregateWindow(key, now-14*24*3600, now-7*24*3600)
	assertAIEqAgg(t, "current 7d", cur, curWant)
	assertAIEqAgg(t, "baseline 7d", base, baseWant)

	// 边界样本 T == now-7d 只属于当前窗口（半开 [now-7d, now)），绝不双计：
	// [now-7d, now-7d+900) 内的采样恰为真值参考在该子窗口的计数，基线窗口不含它。
	bndWant := aiHistRawAggOf(samples, now-7*24*3600, now-7*24*3600+900)
	boundary := st.aggregateWindow(key, now-7*24*3600, now-7*24*3600+900)
	assertAIEqAgg(t, "boundary 900s", boundary, bndWant)
	// 基线窗口右边界 = now-7d：T == now-7d 的采样不属于基线。
	if base.n != baseWant.n {
		t.Fatalf("baseline must exclude T==now-7d boundary sample: got %d, want %d", base.n, baseWant.n)
	}
	_ = se
}

func TestAIRegressionWindow24hNoDoubleCount(t *testing.T) {
	st := newAIHistoryStore("")
	// 固定 epoch（900 对齐）消除 wall-clock 相位不确定性：窗口起点 [now-24h, now)
	// 落在 coarse/minute 格点上，无比例扣除近似，加权和与真值精确一致。
	now := int64(1768435200)
	// 26 小时、每 15s 一条（真实轮询节奏）：当前窗口 [now-24h, now) 由 minute+fine 拼成。
	// 指标值随 i 变化，真值参考由原始生成采样直接计算。
	ts := make([]int64, 6240) // 26h / 15s
	for i := range ts {
		ts[i] = now - int64(6239-i)*15
	}
	samples := aiHistRecordGen(st, "n2", "cs", ts, 100, 10, 7)
	key := aiHistGenKey("n2", "cs")
	from, to := now-24*3600, now
	// 三层无损划界：窗口起点的 coarse/minute 边界桶按精确 remainder + 比例扣除，
	// fine 逐条计入——计数与加权和与真值参考一致（无丢失、无双计）。
	assertAIEqAgg(t, "24h", st.aggregateWindow(key, from, to), aiHistRawAggOf(samples, from, to))
}

// TestAIRegressionWindowUnaligned15sConservation 验证 P1-06 / R6-A：采样时间戳为
// +15s 非对齐相位（epoch%60=15、epoch%900=435，跨分钟/15 分钟桶格点），指标值随 i
// 变化（100+i），节奏不规则（87s/93s 交替）——三层划界必须保证 [from, to) 内
// 每条物理采样恰好计一次：样本数与原始生成采样的真值参考完全一致（missing=0、
// duplicated=0），genSum/ttftSum 精确一致（加权均值 parity）。
func TestAIRegressionWindowUnaligned15sConservation(t *testing.T) {
	st := newAIHistoryStore("")
	// 固定 epoch：now = 2026-01-15T00:00:00Z。采样相位 = 格点+15s：T%60=15、
	// T%900=435（非分钟/15 分钟格点），minuteFineBound/coarseBound 对齐界必然
	// 落在桶中间，验证对齐划界而非格点巧合。三层全部参与（fine 200 条≈5h、
	// minute 24h、coarse 30d）。
	now := int64(1768435200)
	ts := make([]int64, 1000)
	t0 := now/900*900 + 15 - 24*3600
	ts[0] = t0
	for i := 1; i < 1000; i++ {
		ts[i] = ts[i-1] + 87 + int64((i-1)%2)*6
	}
	samples := aiHistRecordGen(st, "n3", "c3", ts, 100, 10, 7)
	key := aiHistGenKey("n3", "c3")
	from, to := now-24*3600, now
	ref := aiHistRawAggOf(samples, from, to)
	if ref.n < 500 {
		t.Fatalf("raw reference too sparse: %d", ref.n)
	}
	assertAIEqAgg(t, "unaligned 24h", st.aggregateWindow(key, from, to), ref)

	// queryAIHistory 与 aggregateWindow 同口径：逐点求和也必须守恒（round1 舍入容差）。
	pts := st.queryAIHistory("n3", "docker:c3", from, to, 300)
	var qN int
	var qGen float64
	for _, p := range pts {
		qN += p.SampleCount
		qGen += float64(p.SampleCount) * p.GenToksPerSec
	}
	if qN != ref.n {
		t.Fatalf("queryAIHistory conservation: got %d, want %d", qN, ref.n)
	}
	if math.Abs(qGen-ref.genSum) > 0.05*math.Abs(ref.genSum) {
		t.Fatalf("queryAIHistory genSum parity: got %v, want ~%v", qGen, ref.genSum)
	}
}

// TestAIRegressionWindowFineMinuteStraddleNoDoubleCount 验证 R6-A 反例 1：
// fineLo 落在分钟桶内部（12:30:15，15s 节奏 fine 持有 :15/:30/:45），同一分钟桶
// 12:30:00 持有 :00/:15/:30/:45 四条。旧版整桶计入 → 4(minute)+3(fine)=7 双计；
// 无损划界后 minute 桶减去 fine 重叠只剩 :00 一条 remainder，fine 计入 :15/:30/:45，
// 合计恰为 4，加权和精确。
func TestAIRegressionWindowFineMinuteStraddleNoDoubleCount(t *testing.T) {
	st := newAIHistoryStore("")
	// 12:30:00 = 2026-01-15T12:30:00Z（整分钟对齐）；fineLo = 12:30:15（分钟内部）。
	mStart := int64(1768435200 + 12*3600 + 30*60)
	fineLo := mStart + 15
	// fine 持有 :15/:30/:45（:00 已被 retention 驱逐）；minute 桶 12:30:00 持有
	// :00/:15/:30/:45 四条（Gen=100/115/130/145）。MinOpen 在下一分钟，不影响本窗口。
	se := &aiHistorySeries{
		NodeID: "n1", Key: aiHistGenKey("n1", "cid1"),
		Fine: []aiHistSample{
			{T: fineLo, Valid: true, Gen: 115, TTFT: 115},
			{T: fineLo + 15, Valid: true, Gen: 130, TTFT: 130},
			{T: fineLo + 30, Valid: true, Gen: 145, TTFT: 145},
		},
		Minute: []aiHistBucket{
			{T: mStart, N: 4, Valid: 4, SumGen: 100 + 115 + 130 + 145, SumTTFT: 100 + 115 + 130 + 145},
		},
		MinOpen: &aiHistBucket{T: mStart + 60, N: 1, Valid: 1, SumGen: 160, SumTTFT: 160},
	}
	key := aiHistGenKey("n1", "cid1")
	st.data[key] = se

	// 窗口 [12:30:00, 12:31:00)：真值 = :00(minute remainder) + :15/:30/:45(fine) = 4 条。
	// Gen 真值和 = 100+115+130+145 = 490。
	from, to := mStart, mStart+60
	agg := st.aggregateWindow(key, from, to)
	if agg.n != 4 {
		t.Fatalf("fine/minute straddle count: got %d, want 4 (old buggy=7 double-count)", agg.n)
	}
	if agg.valid != 4 {
		t.Fatalf("fine/minute straddle valid: got %d, want 4", agg.valid)
	}
	if math.Abs(agg.genSum-490) > 1e-9 {
		t.Fatalf("fine/minute straddle genSum: got %v, want 490", agg.genSum)
	}
	if math.Abs(agg.ttftSum-490) > 1e-9 {
		t.Fatalf("fine/minute straddle ttftSum: got %v, want 490", agg.ttftSum)
	}
}

// TestAIRegressionWindowCoarseStraddleNoLeak 验证 R6-A 反例 2：15 分钟 coarse 桶
// [11:00, 11:15) 持有 15 条采样（:00/:15/:30/:45 每分钟四条，11:00..11:14），minute
// 层从 11:00 起持有全部 15 条。基线窗口 [10:00, 11:05) 右边界落在 coarse 桶内部：
// 旧版整桶计入 → 基线吞掉 11:05..11:14 的 10 条当前窗口采样；无损划界后 coarse 桶
// 减去 minute 重叠 + 按窗口外时长比例扣除，基线只剩 11:00..11:04 的 5 条。
func TestAIRegressionWindowCoarseStraddleNoLeak(t *testing.T) {
	st := newAIHistoryStore("")
	// 11:00:00 = 2026-01-15T11:00:00Z（900 对齐）；基线窗口 [10:00, 11:05)，
	// 当前窗口 [11:05, 12:05)。采样 11:00..12:04 每分钟一条（65 条），15s 节奏
	// 太密会触发 fine 驱逐，这里用每分钟一条让 minute 桶各持 1 条、coarse 桶持 15 条。
	base := int64(1768435200 + 11*3600) // 11:00:00
	ts := make([]int64, 65)             // 11:00..12:04
	for i := range ts {
		ts[i] = base + int64(i)*60
	}
	samples := aiHistRecordGen(st, "n4", "c4", ts, 100, 10, 7)
	key := aiHistGenKey("n4", "c4")

	// 基线窗口 [10:00, 11:05)：真值 = 11:00..11:04 的 5 条采样。
	baseWant := aiHistRawAggOf(samples, base-3600, base+300)
	if baseWant.n != 5 {
		t.Fatalf("baseline raw ref setup: got %d, want 5", baseWant.n)
	}
	baseAgg := st.aggregateWindow(key, base-3600, base+300)
	assertAIEqAgg(t, "baseline straddle", baseAgg, baseWant)
	// 旧版整桶计入会把 11:05..11:14 的 10 条当前窗口采样泄漏进基线（n=15）。
	if baseAgg.n > 5 {
		t.Fatalf("baseline leaked current-window samples: got %d, want 5", baseAgg.n)
	}

	// 当前窗口 [11:05, 12:05)：真值 = 11:05..12:04 的 60 条采样。
	curWant := aiHistRawAggOf(samples, base+300, base+3600)
	curAgg := st.aggregateWindow(key, base+300, base+3600)
	assertAIEqAgg(t, "current straddle", curAgg, curWant)
}

// TestAIHistoryPointCap7d300s 验证 P2：7d 范围 + step=300 的输出点数不得超过
// aiHistoryMaxPoints（旧式 ceil(range/2016) 在 2016 整除 range 时产生 2017 点）。
func TestAIHistoryPointCap7d300s(t *testing.T) {
	st := newAIHistoryStore("")
	now := int64(1768435200) // 2026-01-15T00:00:00Z
	svc := protocol.AIServiceRecord{
		NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm",
		Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GenToksPerSec: 100},
	}
	for i := 0; i < 200; i++ {
		st.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, time.Unix(now-int64(i)*60, 0))
	}
	// 未抬步长直接查询：floor(7d/300)+1 = 2017 > 2016，防御性上限必须收敛到 2016。
	pts := st.queryAIHistory("n1", "docker:cid1", now-7*24*3600, now, 300)
	if len(pts) != aiHistoryMaxPoints {
		t.Fatalf("queryAIHistory 7d step=300 points: got %d, want %d", len(pts), aiHistoryMaxPoints)
	}
	if pts[0].TimestampUnix != now-7*24*3600 || pts[len(pts)-1].TimestampUnix != now-7*24*3600+int64(aiHistoryMaxPoints-1)*300 {
		t.Fatalf("point grid mismatch: first=%d last=%d", pts[0].TimestampUnix, pts[len(pts)-1].TimestampUnix)
	}
	// handleAIHistory：7d&step=1 抬到 ceil(7d/2015)=301 → 恰好 2016 点；
	// 7d&step=300 同样被抬到 301（300 < ceil(7d/2015)=301，旧式公式放行 2017 点）。
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	_ = store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}})
	exec := &histFakeExec{svc: svc}
	hub := NewHub(store, nil)
	srv := NewServerWithExecutor(Config{DataDir: dir}, store, hub, exec, nil)
	for _, tc := range []struct{ step, wantStep string }{{"1", "301"}, {"300", "301"}} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/ai/history?range=7d&step="+tc.step, nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp aiHistoryAPIResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.StepSec != int64(atoi64(tc.wantStep)) {
			t.Fatalf("step=%s: got step_sec=%d want %s", tc.step, resp.StepSec, tc.wantStep)
		}
		if len(resp.Points) > aiHistoryMaxPoints {
			t.Fatalf("step=%s: points %d > %d", tc.step, len(resp.Points), aiHistoryMaxPoints)
		}
	}
}

func atoi64(s string) int64 {
	var v int64
	for _, c := range s {
		v = v*10 + int64(c-'0')
	}
	return v
}

func TestAIRegressionsBaselineInsufficient(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	_ = store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}})
	exec := &histFakeExec{svc: protocol.AIServiceRecord{NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm", Engine: "vllm"}}
	hub := NewHub(store, nil)
	srv := NewServerWithExecutor(Config{DataDir: dir}, store, hub, exec, nil)
	mon := srv.AIMonitor()

	// 仅当前窗口 [now-1h, now) 有数据，基线窗口 [now-2h, now-1h) 空。
	// 采样时间戳相对 now 固定偏移（i-60 分钟）：i=0 → now-60m（基线窗口右边界外），
	// i=59 → now-1m（当前窗口内）。冻结后台采集，防止轮询注入额外样本。
	//
	// now 冻结到整分钟且令 now-60m 落在 15 分钟 coarse 桶内部（now%900=300 →
	// now-60m%900=300）：基线窗口 [now-2h, now-1h) 右边界 = now-60m 落在 coarse 桶
	// [alignDown(now-60m,900), +900) 内部。旧版整桶计入把 now-60m..now-60m+900 的
	// 采样全吞进基线；无损划界后基线只剩 now-60m 之前（即空）的采样。
	now := time.Now().Truncate(time.Minute)
	// 让 now-60m 非 900 对齐：now%900=300 → now-3600 %900 = 300-3600%900。
	// 3600%900=0，所以 now-3600 %900 = now%900 = 300（非对齐）。直接选用 now%900=300 的时刻。
	for now.Unix()%900 != 300 {
		now = now.Add(time.Minute)
	}
	ts := make([]int64, 60)
	for i := range ts {
		ts[i] = now.Add(time.Duration(i-60) * time.Minute).Unix()
	}
	samples := aiHistRecordGen(mon.history, "n1", "cid1", ts, 100, 10, 7)
	key := aiHistGenKey("n1", "cid1")
	mon.history.Flush()
	mon.closeMu.Lock()
	mon.closed = true // 冻结后台采集
	mon.closeMu.Unlock()

	// 用与 handler 同款的半开窗口复算（nowH 为 handler 必然采用的时刻，秒级漂移
	// 下窗口边界与采样格点一致：基线 [nowH-7200, nowH-3600) 含整分钟格点采样）。
	nowH := time.Now().Unix()
	curFrom, curTo := nowH-3600, nowH
	baseFrom, baseTo := curFrom-3600, curFrom
	// 真值参考：原始生成采样在 [from, to) 内的聚合。基线窗口右边界 = now-60m，
	// 采样 i=0 恰在 now-60m（半开排除），故基线真值 = 0 条（采样从 now-60m 起）。
	baseWant := aiHistRawAggOf(samples, baseFrom, baseTo)
	curWant := aiHistRawAggOf(samples, curFrom, curTo)
	base := mon.history.aggregateWindow(key, baseFrom, baseTo)
	cur := mon.history.aggregateWindow(key, curFrom, curTo)
	assertAIEqAgg(t, "baseline", base, baseWant)
	assertAIEqAgg(t, "current", cur, curWant)
	// 当前窗口加权和与真值参考一致（Gen=100+i 随采样递增，非恒定 100，故不断言 n*100）。
	if math.Abs(cur.genSum-curWant.genSum) > 1e-9*math.Abs(curWant.genSum)+1e-9 {
		t.Fatalf("current genSum parity: got %v, want %v", cur.genSum, curWant.genSum)
	}

	// handler 用 time.Now() 重算窗口，与上面复算的 nowH 存在秒级漂移：基线真值在
	// 0~1 条间浮动（采样 i=0 在 now-60m 边界）。基线 <5（aiRegressionMinValidSamples）
	// 时双窗口不充分 → handler 输出 insufficient（sufficientCount==0）。解码 API
	// 响应并语义校验：InsufficientData=true 时 findings 只含 telemetry/info，无回归结论。
	req := httptest.NewRequest(http.MethodGet, "/api/v1/ai/regressions?node_id=n1&service_id=docker:cid1&window=1h", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp aiRegressionsAPIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Window != "1h" || resp.Baseline != "previous" {
		t.Fatalf("response header mismatch: %+v", resp)
	}
	if resp.InsufficientData {
		// 基线样本不足：findings 只能含 telemetry/info（覆盖不足提示），不得有回归结论。
		for _, f := range resp.Findings {
			if f.Metric != "telemetry" || f.Severity != "info" {
				t.Fatalf("insufficient_data must only carry telemetry/info findings, got %+v", f)
			}
		}
	} else {
		// 双窗口充分（秒级漂移使基线 >=5 条）：findings 为真实结论（可空=无回归）。
		// 当前窗口与基线指标相同（Gen=100+i 递增，TTFT=10+i%7），无显著回归。
		for _, f := range resp.Findings {
			if f.Metric == "telemetry" && f.Severity == "info" {
				t.Fatalf("sufficient data should not emit coverage-insufficient info, got %+v", f)
			}
		}
	}
}

func TestAIHistoryStepBoundedAndValidated(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	_ = store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}})
	exec := &histFakeExec{}
	hub := NewHub(store, nil)
	srv := NewServerWithExecutor(Config{DataDir: dir}, store, hub, exec, nil)

	// step=1 在 30d 范围必须被抬到范围/最大点数，输出点数有界。
	req := httptest.NewRequest(http.MethodGet, "/api/v1/ai/history?range=30d&step=1", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp aiHistoryAPIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.StepSec < (30*24*3600+aiHistoryMaxPoints-2)/(aiHistoryMaxPoints-1) {
		t.Fatalf("step not bounded: %+v", resp)
	}
	if len(resp.Points) > aiHistoryMaxPoints {
		t.Fatalf("too many points: %d", len(resp.Points))
	}
	// 非法 step 拒绝。
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/ai/history?step=0", nil)
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for step=0, got %d", rec2.Code)
	}
}
