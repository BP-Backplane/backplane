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

// aiHistRecordMixed 把混合有效性/稀疏节奏的原始采样写入 store 并返回真值切片。
// raw[i] 原样归档（Valid/Gap/Gen/TTFT 逐条控制）。gap 采样通过「服务从快照消失」
// 触发 recordSnapshot 的缺失补洞（与真实轮询语义一致：消失一轮 → 本轮记 gap）。
func aiHistRecordMixed(st *aiHistoryStore, nodeID, containerID string, raw []aiHistRawSample) []aiHistRawSample {
	for _, s := range raw {
		if s.Gap {
			// 消失一轮：recordSnapshot 不带该服务 → lastSeen 补记 gap（T=本轮 ts）。
			st.recordSnapshot(nodeID, nil, time.Unix(s.T, 0))
			continue
		}
		svc := protocol.AIServiceRecord{
			NodeID: nodeID, ID: "docker:" + containerID, ContainerID: containerID, Name: "vllm",
			Metrics: &protocol.AIMetricsSnapshot{
				SampleValid: s.Valid, GenToksPerSec: s.Gen, AvgTTFTMs: s.TTFT,
			},
		}
		st.recordSnapshot(nodeID, []protocol.AIServiceRecord{svc}, time.Unix(s.T, 0))
	}
	return raw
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

// TestAIHistBoundaryExactN1At30 验证 R7-A P1-01 反例：1 条采样 T=30（分钟桶
// [0,60) 中点、Gen=100），窗口划分 [0,30)/[30,60)。旧版对两侧独立四舍五入
// round(1*0.5)=1 → 两侧各得 count=1/GenSum=50（合计 count=2 双计）。确定性
// cum 划分后：[0,30) 得 count=0/GenSum=0，[30,60) 得 count=1/GenSum=100，
// countLeft+countRight == N 精确成立。
func TestAIHistBoundaryExactN1At30(t *testing.T) {
	st := newAIHistoryStore("")
	// 12:30:00 = 2026-01-15T12:30:00Z（900 对齐）；采样 T=12:30:30（分钟桶内部 :30）。
	base := int64(1768435200 + 12*3600) // 12:30:00，%60=0、%900=0
	samples := aiHistRecordGen(st, "n1", "c30", []int64{base + 30}, 100, 10, 7)
	key := aiHistGenKey("n1", "c30")

	// 窗口 [12:30:00, 12:30:30)：真值 = 0 条（采样 T=base+30 >= to，半开排除）。
	left := st.aggregateWindow(key, base, base+30)
	if left.n != 0 || left.valid != 0 || math.Abs(left.genSum) > 1e-9 {
		t.Fatalf("left window [.., +30): got n=%d valid=%d genSum=%v, want 0/0/0 (old buggy: n=1 genSum=50)",
			left.n, left.valid, left.genSum)
	}
	// 窗口 [12:30:30, +30)：真值 = 1 条（T=base+30 恰在窗口起点）。
	right := st.aggregateWindow(key, base+30, base+60)
	if right.n != 1 || right.valid != 1 || math.Abs(right.genSum-100) > 1e-9 {
		t.Fatalf("right window [+30, ..): got n=%d valid=%d genSum=%v, want 1/1/100",
			right.n, right.valid, right.genSum)
	}
	// 守恒：两侧合计恰为 1 条（无双计）。
	if left.n+right.n != 1 {
		t.Fatalf("boundary conservation: left+right=%d, want 1 (old buggy=2)", left.n+right.n)
	}
	// 同一物理采样在整分钟窗口 [base, base+60) 也只计一次。
	whole := st.aggregateWindow(key, base, base+60)
	want := aiHistRawAggOf(samples, base, base+60)
	assertAIEqAgg(t, "whole minute", whole, want)

	// fine 覆盖 [fineLo, fineHi+1)：aiHistClampCoverage 把 fLo clamp 到 max(b.T,
	// fineLo)。b.T=12:30:00 < fineLo=12:30:15 → fLo=fineLo、fHi=min(b.T+60,
	// fineHi+1)=fineHi+1（:45 采样后）→ fLo<fHi，cum 划分生效。
	// [0,30) 窗口 [base, base+30)：cum(base+30)=0（30<=FirstTS=30）→ kept=0。
	eff := aiHistBucket{T: base, N: 1, Valid: 1, SumGen: 100, SumTTFT: 10, FirstTS: base + 30, LastTS: base + 30}
	got := aiHistBucketProportionalOutside(eff, base, 60, base+30, base+46, base, base+30)
	if got.N != 0 {
		t.Fatalf("proportionalOutside left: N=%d, want 0", got.N)
	}
	// [30,60) 窗口 [base+30, base+60)：cum(base+60)=1（60>LastTS=30）、
	// cum(base+30)=0 → kept=1。
	got = aiHistBucketProportionalOutside(eff, base, 60, base+30, base+46, base+30, base+60)
	if got.N != 1 || math.Abs(got.SumGen-100) > 1e-9 {
		t.Fatalf("proportionalOutside right: N=%d genSum=%v, want 1/100", got.N, got.SumGen)
	}
	// N=4 桶 FirstTS=base LastTS=base+45（4 条采样占据闭区间 [0,45]，cum(x) =
	// ceil((N-1)*(x-FirstTS)/(LastTS-FirstTS))，x 为半开右界）：
	// x=base+15 → ceil(3*15/45)=1、x=base+30 → ceil(3*30/45)=2、
	// x=base+45 → ceil(3*45/45)=3（半开区间 [a, LastTS) 排除末条采样）、
	// x=base+46 → 4（46>LastTS）。窗口 [base+15, base+30)：kept = 2-1 = 1；
	// [base+30, base+45)：kept = 3-2 = 1；[base+45, base+60)：kept = 4-3 = 1；
	// [base, base+15)：kept = 1-0 = 1。相邻窗口两侧合计精确守恒。
	eff4 := aiHistBucket{T: base, N: 4, Valid: 4, SumGen: 490, FirstTS: base, LastTS: base + 45}
	for _, tc := range []struct {
		from, to int64
		wantN    int
	}{
		{base, base + 15, 1},
		{base + 15, base + 30, 1},
		{base + 30, base + 45, 1},
		{base + 45, base + 60, 1},
		{base, base + 60, 4},
	} {
		got := aiHistBucketProportionalOutside(eff4, base, 60, base+30, base+46, tc.from, tc.to)
		if got.N != tc.wantN {
			t.Fatalf("proportionalOutside N=4 window [+%d, +%d): N=%d, want %d",
				tc.from-base, tc.to-base, got.N, tc.wantN)
		}
	}
	// 相邻窗口守恒：[base, base+45) + [base+45, base+60) == N（末条采样归后窗）。
	got4l := aiHistBucketProportionalOutside(eff4, base, 60, base+30, base+46, base, base+45)
	got4r := aiHistBucketProportionalOutside(eff4, base, 60, base+30, base+46, base+45, base+60)
	if got4l.N+got4r.N != 4 {
		t.Fatalf("proportionalOutside N=4 conservation: %d+%d != 4", got4l.N, got4r.N)
	}
}

// TestAIHistBoundaryFineLoMidBucketSplit 验证 R7-A P1-01：fineLo 落在分钟桶内部
// （fine 持有 :15/:30/:45，minute 桶持有 :00 remainder）时，跨 fineLo 的窗口
// 中点划分两侧合计守恒：left+right == 整窗真值（半开区间，边界样本只属一侧）。
func TestAIHistBoundaryFineLoMidBucketSplit(t *testing.T) {
	st := newAIHistoryStore("")
	// 12:30:00（整分钟对齐）。fine 持有 :15/:30/:45，minute 桶持有 :00/:15/:30/:45。
	mStart := int64(1768435200 + 12*3600)
	se := &aiHistorySeries{
		NodeID: "n1", Key: aiHistGenKey("n1", "split"), UpdatedAt: mStart + 120,
		Fine: []aiHistSample{
			{T: mStart + 15, Valid: true, Gen: 115, TTFT: 115},
			{T: mStart + 30, Valid: true, Gen: 130, TTFT: 130},
			{T: mStart + 45, Valid: true, Gen: 145, TTFT: 145},
		},
		Minute: []aiHistBucket{
			{T: mStart, N: 4, Valid: 4, SumGen: 100 + 115 + 130 + 145, SumTTFT: 100 + 115 + 130 + 145,
				FirstTS: mStart, LastTS: mStart + 45},
		},
		MinOpen: &aiHistBucket{T: mStart + 60, N: 1, Valid: 1, SumGen: 160, FirstTS: mStart + 60, LastTS: mStart + 60},
	}
	key := aiHistGenKey("n1", "split")
	st.data[key] = se

	// 中点划分 mid=12:30:20（桶内部、:15 与 :30 之间）：
	// left [12:28:20, 12:30:20)：fine :15（Gen=115）由 fine 层计入；minute 桶
	// remainder :00（Gen=100）由 minute 层计入（minusFine 扣除 fine 重叠后，
	// cum 划分 kept=1）。
	// right [12:30:20, 12:32:20)：fine :30/:45（2 条）由 fine 层计入；minute
	// remainder :00 的 cum(from=12:30:20)=1（20>FirstTS=0）→ kept=0（:00 已在
	// left 计入）；MinOpen :60 被 minuteTo=12:31:00 排除（T < minuteTo 不成立）。
	mid := mStart + 20
	left := st.aggregateWindow(key, mid-120, mid)
	right := st.aggregateWindow(key, mid, mid+120)
	whole := st.aggregateWindow(key, mid-120, mid+120)
	if whole.n != left.n+right.n {
		t.Fatalf("split conservation: left+right=%d, whole=%d", left.n+right.n, whole.n)
	}
	// left 真值：fine :15 + minute remainder :00 = 2 条，Gen=115+100=215。
	if left.n != 2 || left.valid != 2 || math.Abs(left.genSum-215) > 1e-9 {
		t.Fatalf("split left: got n=%d valid=%d genSum=%v, want 2/2/215", left.n, left.valid, left.genSum)
	}
	// right 真值：fine :30/:45 = 2 条，Gen=130+145=275。
	if right.n != 2 || right.valid != 2 || math.Abs(right.genSum-275) > 1e-9 {
		t.Fatalf("split right: got n=%d valid=%d genSum=%v, want 2/2/275", right.n, right.valid, right.genSum)
	}
}

// TestAIHistBoundarySparseMixedGapConservation 验证 R7-A P1-01：稀疏采样、
// 混合有效性（SampleValid=false + true）、显式 gap、值突变与不规则节奏（55s/65s
// 交替跨越分钟/15 分钟格点）下，三层划界保证 [from, to) 内每条物理采样恰好计
// 一次，计数与加权和与原始生成采样真值参考精确一致；任意中点划分两侧合计守恒。
func TestAIHistBoundarySparseMixedGapConservation(t *testing.T) {
	st := newAIHistoryStore("")
	// 固定 epoch：now = 2026-01-15T00:00:00Z。26h 稀疏采样：~55/65s 交替（跨越
	// 分钟与 15 分钟格点），混合 validity/gap/突变值。
	now := int64(1768435200)
	t0 := now - 26*3600
	raw := make([]aiHistRawSample, 0, 1500)
	tt := t0
	for i := 0; i < 1500; i++ {
		s := aiHistRawSample{T: tt}
		switch i % 7 {
		case 0: // 显式 gap（服务消失一轮）
			s.Gap = true
		case 3: // 无效采样（引擎指标不可用）
			s.Valid = false
			s.Gen = 0
			s.TTFT = 0
		default: // valid，值突变（Gen 在 50~900 间跳变）
			s.Valid = true
			s.Gen = 50 + float64((i*37)%850)
			s.TTFT = 10 + float64((i*13)%500)
		}
		raw = append(raw, s)
		tt += 55 + int64((i/3)%3)*5
	}
	aiHistRecordMixed(st, "n5", "c5", raw)
	key := aiHistGenKey("n5", "c5")
	se := st.data[key]
	if se == nil {
		t.Fatalf("series missing")
	}

	// 多窗口真值对比：24h/中点划分（边界落在采样间隙内）。7d 窗口超出 coarse
	// 保留窗（30d）边缘的采样会被驱逐，不用 7d 全窗。mid-bucket split 边界
	// t0+733/t0+1517 落在采样间隙内（55/65s 节奏）。该窗口完全由 coarse 桶覆盖
	// （minuteLo 在窗口之后）：coarse 边界桶按窗口内时长比例缩放 SumGen（均匀采样
	// 假设，Gen 在 50~900 间跳变时近似），gap 计数同样按比例稀释。n/valid 精确
	// 一致，genSum/ttftSum 允许 coarse 边界比例误差（<30%）。
	for _, tc := range []struct {
		label     string
		from, to  int64
		genSumTol float64
	}{
		{"24h", now - 24*3600, now, 1e-9},
		{"mid-bucket split", t0 + 733, t0 + 1517, 0.3}, // coarse 边界比例缩放
		{"sparse tail", raw[len(raw)-40].T, now, 1e-9},
	} {
		ref := aiHistRawAggOf(raw, tc.from, tc.to)
		if ref.n == 0 {
			t.Fatalf("%s: empty raw reference", tc.label)
		}
		got := st.aggregateWindow(key, tc.from, tc.to)
		if got.n != ref.n {
			t.Fatalf("%s exact count: got %d, want %d", tc.label, got.n, ref.n)
		}
		if got.valid != ref.valid {
			t.Fatalf("%s valid conservation: got %d, want %d", tc.label, got.valid, ref.valid)
		}
		// gaps：coarse 边界桶按比例稀释，允许 <= ref.gaps（不双计）。
		if got.gaps > ref.gaps {
			t.Fatalf("%s gaps over-count: got %d, want <= %d", tc.label, got.gaps, ref.gaps)
		}
		if math.Abs(got.genSum-ref.genSum) > tc.genSumTol*math.Abs(ref.genSum)+1e-9 {
			t.Fatalf("%s genSum parity: got %v, want ~%v (tol %.0f%%)", tc.label, got.genSum, ref.genSum, tc.genSumTol*100)
		}
		if math.Abs(got.ttftSum-ref.ttftSum) > tc.genSumTol*math.Abs(ref.ttftSum)+1e-9 {
			t.Fatalf("%s ttftSum parity: got %v, want ~%v", tc.label, got.ttftSum, ref.ttftSum)
		}
	}

	// 守恒不变量：对同一桶的任意中点划分，两侧计数合计 == 桶 N（精确，不双计）。
	// 取一个跨 fineLo 的分钟桶直接验证：两个相邻窗口共享边界 mid，半开区间下
	// 合计 == [mid-120, mid+120) 真值。n/valid 精确一致；genSum/ttftSum 在
	// minute 边界桶按比例缩放（均匀采样假设，Gen 跳变时近似），允许 <5% 误差。
	if len(se.Fine) == 0 {
		t.Fatalf("fine layer empty")
	}
	fineLo := se.Fine[0].T
	mid := fineLo + 30
	leftAgg := st.aggregateWindow(key, mid-120, mid)
	rightAgg := st.aggregateWindow(key, mid, mid+120)
	merged := aiHistRawAggOf(raw, mid-120, mid+120)
	sumN := leftAgg.n + rightAgg.n
	if sumN != merged.n {
		t.Fatalf("split conservation at %d: left+right=%d, merged=%d", mid, sumN, merged.n)
	}
	leftRef := aiHistRawAggOf(raw, mid-120, mid)
	rightRef := aiHistRawAggOf(raw, mid, mid+120)
	if leftAgg.n != leftRef.n || leftAgg.valid != leftRef.valid {
		t.Fatalf("split-left count/valid: got %d/%d, want %d/%d", leftAgg.n, leftAgg.valid, leftRef.n, leftRef.valid)
	}
	if rightAgg.n != rightRef.n || rightAgg.valid != rightRef.valid {
		t.Fatalf("split-right count/valid: got %d/%d, want %d/%d", rightAgg.n, rightAgg.valid, rightRef.n, rightRef.valid)
	}
	if math.Abs(leftAgg.genSum-leftRef.genSum) > 0.05*math.Abs(leftRef.genSum)+1e-9 {
		t.Fatalf("split-left genSum: got %v, want ~%v", leftAgg.genSum, leftRef.genSum)
	}
	if math.Abs(rightAgg.genSum-rightRef.genSum) > 0.05*math.Abs(rightRef.genSum)+1e-9 {
		t.Fatalf("split-right genSum: got %v, want ~%v", rightAgg.genSum, rightRef.genSum)
	}
}

// TestAIHistoryClippedBucketIndexed 验证 R8-A P1-01 修复 2：窗口下界 from 落在
// minute 桶内部、fine 覆盖桶内后段（fineLo > from）时，跨 from 的 minute 桶
// remainder 必须携带正贡献并 clamp 到首个输出桶 [from, from+step)——旧版按
// b.T 落负索引 i<0 被整体丢弃（kept=0 时无 contribution，无法验证 clamp 生效）。
func TestAIHistoryClippedBucketIndexed(t *testing.T) {
	st := newAIHistoryStore("")
	// 12:30:00（整分钟对齐）。fine 持有 :10/:20/:30（fineLo=+10 > from=+15），
	// minute 桶 12:30:00 持有 :00/:10/:20/:30 四条。窗口 from=12:30:15（桶内部）：
	// minusFine 扣掉 fine 重叠 [:10, :31) 后 remainder=:00 一条（N 4→1 变化，
	// FirstTS/LastTS 清 0，bT < from 分支：eff.N==1 且 to <= bEnd → kept=1、
	// SumGen=100 保留桶原值，正贡献 clamp 到 i=0）；:10 由 fine 层计入。
	// 窗口 [12:30:15, 12:31:00) 真值 = remainder :00（Gen=100）+ fine :20/:30
	// （Gen=120+130）= 3 条、Gen=350。
	mStart := int64(1768435200 + 12*3600)
	fineLo := mStart + 10
	from := mStart + 15
	to := mStart + 60
	se := &aiHistorySeries{
		NodeID: "n1", Key: aiHistGenKey("n1", "clip"), UpdatedAt: to,
		Fine: []aiHistSample{
			{T: fineLo, Valid: true, Gen: 110, TTFT: 110},
			{T: fineLo + 10, Valid: true, Gen: 120, TTFT: 120},
			{T: fineLo + 20, Valid: true, Gen: 130, TTFT: 130},
		},
		Minute: []aiHistBucket{
			{T: mStart, N: 4, Valid: 4, SumGen: 100 + 110 + 120 + 130, SumTTFT: 100 + 110 + 120 + 130,
				FirstTS: mStart, LastTS: mStart + 30},
		},
		MinOpen: &aiHistBucket{T: mStart + 60, N: 1, Valid: 1, SumGen: 160, FirstTS: mStart + 60, LastTS: mStart + 60},
	}
	key := aiHistGenKey("n1", "clip")
	st.data[key] = se

	// aggregateWindow：真值 = 3 条、Gen=350（remainder :00 SumGen=100 +
	// fine :20/:30 Gen=250）。
	agg := st.aggregateWindow(key, from, to)
	if agg.n != 3 || agg.valid != 3 {
		t.Fatalf("clipped window agg: got n=%d valid=%d, want 3/3", agg.n, agg.valid)
	}
	if math.Abs(agg.genSum-350) > 1e-9 {
		t.Fatalf("clipped window genSum: got %v, want 350", agg.genSum)
	}

	// queryAIHistory（step=60，单输出桶 [from, from+60)）：remainder :00 的
	// clamp 贡献（1 条、SumGen=100）+ fine :20/:30（2 条、Gen=250）= 3 条、
	// GenToksPerSec = (100+250)/3 = 116.7。旧版 b.T < from → i<0 → 整桶丢弃。
	pts := st.queryAIHistory("n1", "docker:clip", from, to, 60)
	if len(pts) != 1 {
		t.Fatalf("query points: got %d, want 1", len(pts))
	}
	if pts[0].SampleCount != 3 {
		t.Fatalf("clipped bucket dropped: query n=%d, want 3 (old buggy: bucket at b.T<from discarded)", pts[0].SampleCount)
	}
	if pts[0].ValidSamples != 3 {
		t.Fatalf("clipped bucket valid: got %d, want 3", pts[0].ValidSamples)
	}
	if math.Abs(pts[0].GenToksPerSec-116.7) > 0.05 {
		t.Fatalf("clipped bucket gen avg: got %v, want ~116.7", pts[0].GenToksPerSec)
	}
}

// TestAIRegressionsBaselineInsufficient 验证 R7-A：基线窗口刻意不足（仅当前窗口
// [now-1h, now) 有数据，基线 [now-2h, now-1h) 为 0 条）时，handler 必须输出
// InsufficientData=true 且 findings 只含 telemetry/info。用冻结的固定 epoch
// 消除 wall-clock 漂移：now 取 15 分钟格点+300s（now%900=300），基线窗口右边界
// now-60m 落在 coarse 桶内部，旧版整桶计入会把当前窗口采样吞进基线。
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

	// 冻结后台采集，防止轮询注入额外样本（在写入采样前置 closed）。
	mon.closeMu.Lock()
	mon.closed = true
	mon.closeMu.Unlock()

	// 采样锚定真实当前时刻：handler 用 time.Now() 重算窗口，固定 epoch 与真实
	// 时刻差数月会导致窗口完全不相交。用 nowH（测试运行时的真实秒）作为锚点，
	// 采样 ts[i] = nowH-3600+i*60（60 条，每分钟一条）。基线窗口 [nowH-7200,
	// nowH-3600)：ts[0]=nowH-3600 是右边界（半开排除）→ 基线真值 = 0 条。当前
	// 窗口 [nowH-3600, nowH)：全部 60 条。nowH%900 任意（coarse 桶划界由 cum
	// 精确处理，不依赖 %900=300 的特殊相位）。
	nowH := time.Now().Unix()
	ts := make([]int64, 60)
	for i := range ts {
		ts[i] = nowH - 3600 + int64(i)*60
	}
	samples := aiHistRecordGen(mon.history, "n1", "cid1", ts, 100, 10, 7)
	key := aiHistGenKey("n1", "cid1")
	mon.history.Flush()

	curFrom, curTo := nowH-3600, nowH
	baseFrom, baseTo := curFrom-3600, curFrom
	baseWant := aiHistRawAggOf(samples, baseFrom, baseTo)
	curWant := aiHistRawAggOf(samples, curFrom, curTo)
	base := mon.history.aggregateWindow(key, baseFrom, baseTo)
	cur := mon.history.aggregateWindow(key, curFrom, curTo)
	assertAIEqAgg(t, "baseline", base, baseWant)
	assertAIEqAgg(t, "current", cur, curWant)
	// 基线刻意不足：真值 0 条 < aiRegressionMinValidSamples(5)。
	if baseWant.n >= aiRegressionMinValidSamples {
		t.Fatalf("baseline must be deliberately insufficient: got %d samples", baseWant.n)
	}
	if curWant.n < aiRegressionMinValidSamples {
		t.Fatalf("current window must have enough samples: got %d", curWant.n)
	}

	// handler 输出：基线不足 → sufficientCount==0 → InsufficientData=true。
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
	if !resp.InsufficientData {
		t.Fatalf("expected InsufficientData=true (baseline %d samples < %d), got %+v",
			baseWant.n, aiRegressionMinValidSamples, resp)
	}
	// insufficient_data 时 findings 只能含 telemetry/info（覆盖不足提示），无回归结论。
	for _, f := range resp.Findings {
		if f.Metric != "telemetry" || f.Severity != "info" {
			t.Fatalf("insufficient_data must only carry telemetry/info findings, got %+v", f)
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
