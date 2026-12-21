package master

// S5 · AI 网关错误率骤升 × 加速卡资源压力关联诊断测试。
// 全部使用注入时钟（固定 now）与预准备证据，无真实 I/O。

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const s5Now = int64(1700000000)

func s5SpikeEvidence(curErr, curReq, baseErr, baseReq uint64) aiGatewayEvidence {
	ev := aiGatewayEvidence{
		NodeID: "n1", ServiceID: "manual:gw-1", ServiceName: "DeepSeek Gateway",
		CurrentRequests: curReq, CurrentErrors: curErr,
		BaselineRequests: baseReq, BaselineErrors: baseErr,
		FromUnix: s5Now - diagAIGatewayWindowSec, ToUnix: s5Now,
		LastSampleUnix: s5Now, CoveragePct: 100, BaselineCoveragePct: 100,
	}
	if curReq > 0 {
		ev.CurrentRatePct = 100 * float64(curErr) / float64(curReq)
	}
	if baseReq > 0 {
		ev.BaselineRatePct = 100 * float64(baseErr) / float64(baseReq)
	}
	return ev
}

func s5Accel(vendor string, idx int, ts int64, usedMB, totalMB uint64, tempC float64) acceleratorEvidence {
	return acceleratorEvidence{
		NodeID: "n1", Vendor: vendor, Index: idx, BDF: "0000:9a:00.0",
		Name: "card", Timestamp: ts, MemUsedMB: usedMB, MemTotalMB: totalMB, TempC: tempC,
	}
}

func s5Run(t *testing.T, evs []aiGatewayEvidence, accs []acceleratorEvidence, alerts []AlertEvent) ([]protocol.DiagFinding, string) {
	t.Helper()
	fs, sev := DiagnosePerformance(DiagnoseInput{
		NodeID: "n1", Snapshot: healthySnapshot(),
		NowUnix: s5Now, AIGateways: evs, Accelerators: accs, RecentAlertEvents: alerts,
	})
	return fs, sev
}

func s5FindAI(fs []protocol.DiagFinding) *protocol.DiagFinding {
	for i := range fs {
		if fs[i].Category == "ai" {
			return &fs[i]
		}
	}
	return nil
}

// 验收：错误骤升 + NVIDIA 高显存 → warning。
func TestDiagnoseAISpikeWithNVIDIAVRAM(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(20, 200, 2, 200)} // 1% → 10%
	accs := []acceleratorEvidence{
		s5Accel("nvidia", 0, s5Now-30, 62000, 64000, 70),
		s5Accel("nvidia", 1, s5Now-15, 61952, 64000, 72),
	}
	fs, sev := s5Run(t, evs, accs, nil)
	f := s5FindAI(fs)
	if f == nil || f.Severity != "warning" || sev != "warning" {
		t.Fatalf("expected warning ai finding, got sev=%q findings=%+v", sev, fs)
	}
	if f.ID != "ai_gateway_accelerator_pressure:manual:gw-1" {
		t.Fatalf("unexpected id %q", f.ID)
	}
	joined := ""
	for _, e := range f.Evidence {
		joined += e + "\n"
	}
	if !contains(joined, "当前窗口 20/200") || !contains(joined, "基线窗口 2/200") {
		t.Fatalf("evidence must cite window counts: %v", f.Evidence)
	}
	if !contains(joined, "显存") || !contains(joined, "96.") {
		t.Fatalf("evidence must cite VRAM pressure: %v", f.Evidence)
	}
	// 无服务-卡映射：必须显式标注节点级关联。
	if !contains(joined, "节点级关联") {
		t.Fatalf("node-level correlation wording missing: %v", f.Evidence)
	}
	if len(f.Culprits) < 2 || !contains(f.Culprits[0], "DeepSeek Gateway") {
		t.Fatalf("culprits must list service + device: %v", f.Culprits)
	}
}

// 验收：错误骤升 + 华为 NPU 过热 → warning（温度佐证需实测读数）。
func TestDiagnoseAISpikeWithHuaweiNPUTemp(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(20, 200, 2, 200)}
	accs := []acceleratorEvidence{
		s5Accel("huawei", 2, s5Now-40, 20000, 64000, 90),
		s5Accel("huawei", 2, s5Now-10, 20100, 64000, 88),
	}
	fs, sev := s5Run(t, evs, accs, nil)
	f := s5FindAI(fs)
	if f == nil || f.Severity != "warning" || sev != "warning" {
		t.Fatalf("expected warning, got %q %+v", sev, fs)
	}
	joined := ""
	for _, e := range f.Evidence {
		joined += e + "\n"
	}
	if !contains(joined, "Ascend NPU #2") || !contains(joined, "温度") {
		t.Fatalf("expected Ascend NPU temp evidence: %v", f.Evidence)
	}
}

// 验收：严重骤升 + 显存与高温同时 → critical（同一设备两条不同时间戳观测）。
func TestDiagnoseAISpikeSevereBothConditionsCritical(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(50, 200, 1, 200)} // 0.5% → 25%
	accs := []acceleratorEvidence{
		s5Accel("nvidia", 0, s5Now-20, 62400, 64000, 89),
		s5Accel("nvidia", 0, s5Now-10, 62600, 64000, 90),
	}
	fs, sev := s5Run(t, evs, accs, nil)
	f := s5FindAI(fs)
	if f == nil || f.Severity != "critical" || sev != "critical" {
		t.Fatalf("expected critical, got %q %+v", sev, fs)
	}
	joined := ""
	for _, e := range f.Evidence {
		joined += e + "\n"
	}
	if !contains(joined, "显存") || !contains(joined, "温度") {
		t.Fatalf("expected both VRAM and temp evidence: %v", f.Evidence)
	}
}

// 验收：累计错误率高但近窗速率稳定 → 无骤升 finding。
func TestDiagnoseAIStableHighRateNoSpike(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(21, 200, 20, 200)} // 10% → 10.5%
	accs := []acceleratorEvidence{
		s5Accel("nvidia", 0, s5Now-30, 63000, 64000, 70),
		s5Accel("nvidia", 1, s5Now-15, 63100, 64000, 71),
	}
	fs, _ := s5Run(t, evs, accs, nil)
	if f := s5FindAI(fs); f != nil {
		t.Fatalf("steady 10%% rate must not spike: %+v", f)
	}
}

// 验收：健康网关 + 高显存 → 无关联。
func TestDiagnoseAIHealthyGatewayHighVRAM(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(2, 200, 1, 200)}
	accs := []acceleratorEvidence{
		s5Accel("nvidia", 0, s5Now-30, 63000, 64000, 70),
		s5Accel("nvidia", 1, s5Now-15, 63100, 64000, 71),
	}
	fs, _ := s5Run(t, evs, accs, nil)
	if f := s5FindAI(fs); f != nil {
		t.Fatalf("healthy gateway must not correlate: %+v", f)
	}
}

// 验收：网关骤升但无加速卡压力 → 无关联。
func TestDiagnoseAISpikeNoAcceleratorPressure(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(20, 200, 2, 200)}
	accs := []acceleratorEvidence{
		s5Accel("nvidia", 0, s5Now-30, 30000, 64000, 60),
		s5Accel("nvidia", 1, s5Now-15, 31000, 64000, 61),
	}
	fs, _ := s5Run(t, evs, accs, nil)
	if f := s5FindAI(fs); f != nil {
		t.Fatalf("no accelerator pressure must not correlate: %+v", f)
	}
}

// 验收：其他节点的 GPU 压力不参与关联。
func TestDiagnoseAIOtherNodeGPUIgnored(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(20, 200, 2, 200)}
	accs := []acceleratorEvidence{
		{NodeID: "n2", Vendor: "nvidia", Index: 0, Timestamp: s5Now - 30, MemUsedMB: 63000, MemTotalMB: 64000, TempC: 70},
		{NodeID: "n2", Vendor: "nvidia", Index: 1, Timestamp: s5Now - 15, MemUsedMB: 63100, MemTotalMB: 64000, TempC: 71},
	}
	fs, _ := s5Run(t, evs, accs, nil)
	if f := s5FindAI(fs); f != nil {
		t.Fatalf("other-node GPUs must not correlate: %+v", f)
	}
}

// 验收：仅 CPU/主板温度告警事件（无同期加速卡实测高温）不能确立加速卡过热。
func TestDiagnoseAITempAlertAloneNoCorrelation(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(20, 200, 2, 200)}
	// 只有显存压力命中（2 条读数），温度全部正常；告警事件为通用 temp_high。
	accs := []acceleratorEvidence{
		s5Accel("nvidia", 0, s5Now-30, 63000, 64000, 60),
		s5Accel("nvidia", 1, s5Now-15, 63100, 64000, 61),
	}
	alerts := []AlertEvent{{
		ID: "ev-1", RuleID: "r1", RuleType: AlertTypeTempHigh, NodeID: "n1",
		Severity: "warning", Title: "节点温度过高", Status: AlertStatusFiring, TriggeredAtUnix: s5Now - 60,
	}}
	fs, _ := s5Run(t, evs, accs, alerts)
	f := s5FindAI(fs)
	if f == nil {
		t.Fatal("expected VRAM-only correlation finding")
	}
	joined := ""
	for _, e := range f.Evidence {
		joined += e + "\n"
	}
	if contains(joined, "告警事件") || contains(joined, "温度") {
		t.Fatalf("temp_high alert without accelerator temp reading must not corroborate: %v", f.Evidence)
	}
	if f.Severity != "warning" {
		t.Fatalf("single condition must stay warning, got %q", f.Severity)
	}
}

// 验收：temp_high 事件 + 同期实测高温读数 → 佐证行出现。
func TestDiagnoseAITempAlertCorroboratesWithRealReadings(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(20, 200, 2, 200)}
	accs := []acceleratorEvidence{
		s5Accel("huawei", 2, s5Now-40, 20000, 64000, 91),
		s5Accel("huawei", 2, s5Now-10, 20100, 64000, 89),
	}
	alerts := []AlertEvent{{
		ID: "ev-9", RuleID: "r1", RuleType: AlertTypeTempHigh, NodeID: "n1",
		Severity: "warning", Title: "节点温度过高", Status: AlertStatusFiring, TriggeredAtUnix: s5Now - 60,
	}}
	fs, _ := s5Run(t, evs, accs, alerts)
	f := s5FindAI(fs)
	if f == nil {
		t.Fatal("expected finding")
	}
	joined := ""
	for _, e := range f.Evidence {
		joined += e + "\n"
	}
	if !contains(joined, "告警事件 ev-9") {
		t.Fatalf("expected alert corroboration line: %v", f.Evidence)
	}
}

// 验收：显存总量缺失/为零或 used>total → 不除零、跳过该维度。
func TestDiagnoseAIZeroMemTotalNoDivZero(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(20, 200, 2, 200)}
	accs := []acceleratorEvidence{
		s5Accel("nvidia", 0, s5Now-30, 5000, 0, 90),    // total=0：显存维度跳过
		s5Accel("nvidia", 1, s5Now-15, 9000, 8000, 88), // used>total：不一致，跳过
	}
	fs, _ := s5Run(t, evs, accs, nil)
	f := s5FindAI(fs)
	if f == nil || f.Severity != "warning" {
		t.Fatalf("expected warning from temp-only readings, got %+v", fs)
	}
	joined := ""
	for _, e := range f.Evidence {
		joined += e + "\n"
	}
	if !contains(joined, "温度") {
		t.Fatalf("expected temp evidence: %v", f.Evidence)
	}
}

// 验收（P1-19）：当前窗口流量低于基线（200 → 100 请求）不是计数器复位，
// 1% → 10% 的有效比较必须判定骤升。
func TestDiagnoseAITrafficDropStillSpikes(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(10, 100, 2, 200)} // 当前 100 请求 10%，基线 200 请求 1%
	accs := []acceleratorEvidence{
		s5Accel("nvidia", 0, s5Now-30, 63000, 64000, 70),
		s5Accel("nvidia", 1, s5Now-15, 63100, 64000, 71),
	}
	fs, _ := s5Run(t, evs, accs, nil)
	f := s5FindAI(fs)
	if f == nil {
		t.Fatalf("traffic drop 200→100 with 1%%→10%% must spike: %+v", fs)
	}
}

// 验收（P1-19）：计数器复位在采样归档时处理（复位区间标记无网关观测并被排除），
// 窗口聚合复用 S1 共享实现后当前窗口仍得到干净的增量且不制造伪骤升。
func TestAIGatewayWindowResetAtIngestion(t *testing.T) {
	st := newAIHistoryStore("")
	now := time.Now().Unix()
	se := &aiHistorySeries{NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "DeepSeek Gateway", UpdatedAt: now}
	st.data[se.Key] = se
	snap := func(reqTotal, errTotal float64) *protocol.AIMetricsSnapshot {
		return &protocol.AIMetricsSnapshot{RequestsTotal: reqTotal, RequestErrorsTotal: errTotal, GatewayCountersValid: true}
	}
	// 基线窗口 [now-600, now-300)：累计 10→200 请求、0→3.8 错误（首样本建立基线，
	// 其余 19 个区间各 10 请求 0.2 错误，~1%），全部有效。
	for i := 0; i < 20; i++ {
		tS := now - 600 + int64(i)*15
		valid, req, errs := aiGatewaySampleDelta(se, snap(float64((i+1)*10), float64(i)*2.0/10), tS)
		se.Fine = append(se.Fine, aiHistSample{T: tS, Valid: true, GatewayValid: valid, GatewayRequests: req, GatewayErrors: errs})
	}
	// 当前窗口前 10 条：累计延续 210→300 请求、4.8→12.8 错误（每样本 10 请求 1 错误）。
	for i := 0; i < 10; i++ {
		tS := now - 300 + int64(i)*15
		valid, req, errs := aiGatewaySampleDelta(se, snap(float64(210+i*10), 4.8+float64(i)), tS)
		se.Fine = append(se.Fine, aiHistSample{T: tS, Valid: true, GatewayValid: valid, GatewayRequests: req, GatewayErrors: errs})
	}
	// 第 11 条：计数器复位（300 → 5），该区间必须标记无效并排除出增量。
	tS := now - 300 + 10*15
	valid, req, errs := aiGatewaySampleDelta(se, snap(5, 1), tS)
	se.Fine = append(se.Fine, aiHistSample{T: tS, Valid: true, GatewayValid: valid, GatewayRequests: req, GatewayErrors: errs})
	if valid {
		t.Fatal("reset interval must be marked gateway-invalid")
	}
	// 复位后 9 条：累计 15→95 请求、2→10 错误（每样本 10 请求 1 错误）。
	for i := 11; i < 20; i++ {
		tS := now - 300 + int64(i)*15
		valid, req, errs := aiGatewaySampleDelta(se, snap(float64(5+(i-10)*10), float64(1+(i-10))), tS)
		se.Fine = append(se.Fine, aiHistSample{T: tS, Valid: true, GatewayValid: valid, GatewayRequests: req, GatewayErrors: errs})
	}
	evs := st.aiGatewayEvidenceForNode("n1", now)
	if len(evs) != 1 {
		t.Fatalf("expected 1 evidence, got %+v", evs)
	}
	ev := evs[0]
	// 当前窗口：19 个有效采样（复位区间无效不计），190 请求、19 错误（10%）。
	if ev.CurrentRequests != 190 || ev.CurrentErrors != 19 {
		t.Fatalf("current window wrong (reset interval must be excluded): %+v", ev)
	}
	// 基线窗口：19 个有效采样，190 请求、3.8 错误（uint64 截断为 3，~1.6%）。
	if ev.BaselineRequests != 190 || ev.BaselineErrors != 3 {
		t.Fatalf("baseline window wrong: %+v", ev)
	}
	if ev.CoveragePct != 95 || ev.BaselineCoveragePct != 100 {
		t.Fatalf("coverage must count only gateway-valid samples (current 19/20, baseline 20/20): %+v", ev)
	}
	spike, _ := aiGatewayErrorSpike(ev, now) // ~1.6% → 10%，+8.4pp，10 ≥ 2×1.6
	if !spike {
		t.Fatalf("post-reset window must still spike on clean deltas: %+v", ev)
	}
}

// 验收：流量不足 → 无关联。
func TestDiagnoseAILowTrafficNoCorrelation(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(5, 15, 2, 15)}
	accs := []acceleratorEvidence{
		s5Accel("nvidia", 0, s5Now-30, 63000, 64000, 70),
		s5Accel("nvidia", 1, s5Now-15, 63100, 64000, 71),
	}
	fs, _ := s5Run(t, evs, accs, nil)
	if f := s5FindAI(fs); f != nil {
		t.Fatalf("insufficient traffic must not correlate: %+v", f)
	}
}

// 验收：陈旧拓扑回退观测（超出 ±2 分钟邻近窗口）→ 不制造新鲜读数。
func TestDiagnoseAIStaleTopologyFallbackExcluded(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(20, 200, 2, 200)}
	accs := []acceleratorEvidence{
		s5Accel("nvidia", 0, s5Now-600, 63000, 64000, 95),
		s5Accel("nvidia", 1, s5Now-590, 63100, 64000, 96),
	}
	fs, _ := s5Run(t, evs, accs, nil)
	if f := s5FindAI(fs); f != nil {
		t.Fatalf("stale topology fallback must be excluded: %+v", f)
	}
}

// 骤升判定单元：相对倍数与基线安静区、双窗口覆盖率、时间新鲜度。
func TestAIGatewayErrorSpikeRules(t *testing.T) {
	cases := []struct {
		name string
		ev   aiGatewayEvidence
		want bool
	}{
		{"example 1%->10%", s5SpikeEvidence(20, 200, 2, 200), true},
		{"rise below 3pp", s5SpikeEvidence(15, 200, 10, 200), false},                        // 5%→7.5% = 2.5pp
		{"rate below 5%", s5SpikeEvidence(8, 200, 1, 200), false},                           // 4%
		{"relative below 2x with quiet baseline", s5SpikeEvidence(18, 200, 10, 200), false}, // 5%→9%: rise 4pp, 9<10, base>=1%
		{"quiet baseline exempt", s5SpikeEvidence(12, 200, 1, 200), true},                   // 0.5%→6%: rise 5.5pp, base<1%
		{"traffic drop 200->100 valid", s5SpikeEvidence(10, 100, 2, 200), true},             // P1-19：流量下降不是复位
		{"current coverage low", func() aiGatewayEvidence { e := s5SpikeEvidence(20, 200, 2, 200); e.CoveragePct = 50; return e }(), false},
		{"baseline coverage low", func() aiGatewayEvidence { e := s5SpikeEvidence(20, 200, 2, 200); e.BaselineCoveragePct = 50; return e }(), false},
		{"stale evidence", func() aiGatewayEvidence { e := s5SpikeEvidence(20, 200, 2, 200); e.ToUnix = s5Now - 400; return e }(), false},
	}
	for _, c := range cases {
		got, _ := aiGatewayErrorSpike(c.ev, s5Now)
		if got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// 历史聚合路径：aiGatewayEvidenceForNode 复用 S1 共享窗口聚合（采样期增量）
// 构造窗口证据并触发骤升。
func TestAIGatewayEvidenceFromHistoryStore(t *testing.T) {
	st := newAIHistoryStore("")
	now := time.Now().Unix()
	var fine []aiHistSample
	// 基线窗口 [now-600, now-300)：每采样 10 请求 0.1 错误 → 200 请求 2 错误（1%）。
	for i := 0; i < 20; i++ {
		tS := now - 600 + int64(i)*15
		fine = append(fine, aiHistSample{T: tS, Valid: true, GatewayValid: true, GatewayRequests: 10, GatewayErrors: 0.1})
	}
	// 当前窗口 [now-300, now)：每采样 10 请求 1 错误 → 200 请求 20 错误（10%）。
	for i := 0; i < 20; i++ {
		tS := now - 300 + int64(i)*15
		fine = append(fine, aiHistSample{T: tS, Valid: true, GatewayValid: true, GatewayRequests: 10, GatewayErrors: 1})
	}
	st.data["n1|manual:gw-1"] = &aiHistorySeries{
		NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "DeepSeek Gateway", UpdatedAt: now,
		Fine: fine,
	}
	evs := st.aiGatewayEvidenceForNode("n1", now)
	if len(evs) != 1 {
		t.Fatalf("expected 1 evidence, got %+v", evs)
	}
	ev := evs[0]
	if ev.CurrentRequests != 200 || ev.CurrentErrors != 20 {
		t.Fatalf("current window wrong: %+v", ev)
	}
	if ev.BaselineRequests != 200 || ev.BaselineErrors != 2 {
		t.Fatalf("baseline window wrong: %+v", ev)
	}
	if ev.CoveragePct < diagAIGatewayMinCoveragePct || ev.BaselineCoveragePct < diagAIGatewayMinCoveragePct {
		t.Fatalf("coverage wrong: %+v", ev)
	}
	if ev.ServiceID != "manual:gw-1" {
		t.Fatalf("service id wrong: %+v", ev)
	}
	spike, _ := aiGatewayErrorSpike(ev, now)
	if !spike {
		t.Fatalf("history-derived evidence must spike: %+v", ev)
	}
}

// 验收（P1-20）：单条异常观测同时命中显存与温度只算一条样本，
// 绝不满足「至少两条不同样本」要求。
func TestDiagnoseAISingleReadingNoFinding(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(20, 200, 2, 200)}
	accs := []acceleratorEvidence{
		s5Accel("nvidia", 0, s5Now-30, 63000, 64000, 90), // 98.4% 显存 + 90°C，一条观测双条件命中
	}
	fs, _ := s5Run(t, evs, accs, nil)
	if f := s5FindAI(fs); f != nil {
		t.Fatalf("one dual-condition reading must not satisfy two-sample requirement: %+v", f)
	}
}

// 验收（P1-20）：设备标签与 culprits 只收录确有异常命中的设备，
// 健康设备绝不因独立收集标签而进入 finding。
func TestDiagnoseAIOnlyCorroboratedDevicesListed(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(20, 200, 2, 200)}
	accs := []acceleratorEvidence{
		s5Accel("nvidia", 0, s5Now-30, 63000, 64000, 70), // 异常：98.4% 显存
		s5Accel("nvidia", 2, s5Now-25, 30000, 64000, 60), // 健康
		s5Accel("nvidia", 0, s5Now-15, 63100, 64000, 71), // 异常：98.6% 显存
		s5Accel("nvidia", 2, s5Now-5, 31000, 64000, 61),  // 健康
	}
	fs, _ := s5Run(t, evs, accs, nil)
	f := s5FindAI(fs)
	if f == nil {
		t.Fatal("expected VRAM correlation finding from device #0")
	}
	joined := ""
	for _, e := range f.Evidence {
		joined += e + "\n"
	}
	if !contains(joined, "NVIDIA GPU #0") {
		t.Fatalf("corroborated device missing from evidence: %v", f.Evidence)
	}
	if contains(joined, "NVIDIA GPU #2") {
		t.Fatalf("healthy device must not appear in evidence: %v", f.Evidence)
	}
	for _, c := range f.Culprits {
		if contains(c, "#2") {
			t.Fatalf("healthy device must not be a culprit: %v", f.Culprits)
		}
	}
	if !contains(f.Summary, "NVIDIA GPU #0") || contains(f.Summary, "#2") {
		t.Fatalf("summary must list only corroborated devices: %q", f.Summary)
	}
}

// 验收（P1-19）：覆盖率期望值由各窗口自身历史节奏分段推算（注入时钟 + 直接构造
// 窗口样本）。非默认周期（5s/30s/300s）下完整采样必须得到 100% 覆盖率并能触发
// 骤升；采样缺失按比例折减并仍然受 60% 阈值约束。单采样窗口无节奏证据：按默认
// 15s 节奏折算期望（5 分钟窗口仅 ~5%），绝不因「单采样覆盖整窗」而通过门槛。
func TestAIGatewayCoverageFollowsPollInterval(t *testing.T) {
	now := s5Now
	cases := []struct {
		name        string
		pollSec     int64
		curSamples  int   // 当前窗口实际归档样本数（基线窗口按同节奏满采样）
		reqPer      int64 // 当前窗口每样本请求数
		wantCurPct  float64
		wantBasePct float64
		wantSpike   bool
	}{
		{"30s 完整采样", 30, 10, 10, 100, 100, true},
		{"300s 单采样（无节奏证据）", 300, 1, 300, 5, 5, false},
		{"5s 完整采样", 5, 60, 2, 100, 100, true},
		{"30s 半数缺失", 30, 5, 20, 50, 100, false},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		var fine []aiHistSample
		perWindow := diagAIGatewayWindowSec / c.pollSec
		// 基线窗口 [now-600, now-300)：满采样，每样本 30 请求 0 错误（安静基线，
		// 且满足单窗口最小请求数 20）。
		for i := int64(0); i < perWindow; i++ {
			fine = append(fine, aiHistSample{T: now - 600 + i*c.pollSec, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
		}
		// 当前窗口 [now-300, now)：curSamples 个样本，每样本 reqPer 请求 10% 错误。
		for i := 0; i < c.curSamples; i++ {
			fine = append(fine, aiHistSample{T: now - 300 + int64(i)*c.pollSec, Valid: true, GatewayValid: true, GatewayRequests: float64(c.reqPer), GatewayErrors: float64(c.reqPer) / 10})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: fine,
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		if ev.CoveragePct != c.wantCurPct {
			t.Fatalf("%s: current coverage = %.1f, want %.1f (%+v)", c.name, ev.CoveragePct, c.wantCurPct, ev)
		}
		if ev.BaselineCoveragePct != c.wantBasePct {
			t.Fatalf("%s: baseline coverage = %.1f, want %.1f (%+v)", c.name, ev.BaselineCoveragePct, c.wantBasePct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		if spike != c.wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, c.wantSpike, ev)
		}
	}
}

// 验收（P1-19 R3/R4）：两个窗口的覆盖率期望值各自由本窗口自身历史节奏分段
// （相邻间隔 + 局部节奏中位数）独立推算，与当前轮询配置完全无关。轮询周期在
// 窗口之间变更（60s→15s、15s→60s）以及窗口内部过渡（前慢后快、前快后慢）时，
// 满采样窗口必须得到按自身节奏计算的 ~100% 覆盖率并能触发骤升，绝不被全局
// 中位数或当前节奏错误压低。R4 反例：前 180s @60s（3 样本）+ 后 120s @15s
// （8 样本）共 11 样本满采样，旧中位数算法只有 55% 而被错误拒绝。
func TestAIGatewayCoverageFollowsIntervalChange(t *testing.T) {
	now := s5Now
	gapSamples := func(step int64, from, to int64, req, errs float64) []aiHistSample {
		var out []aiHistSample
		for ts := from; ts < to; ts += step {
			out = append(out, aiHistSample{T: ts, Valid: true, GatewayValid: true, GatewayRequests: req, GatewayErrors: errs})
		}
		return out
	}
	cases := []struct {
		name     string
		fine     []aiHistSample
		wantBase float64
		wantCur  float64
	}{
		{
			// 基线 60s 满采样（5 样本），当前 15s 满采样（20 样本）。
			name: "60s→15s 周期间变更",
			fine: append(
				gapSamples(60, now-600, now-300, 30, 0),
				gapSamples(15, now-300, now, 10, 1)...),
			wantBase: 100, wantCur: 100,
		},
		{
			// 反方向：基线 15s 满采样，当前 60s 满采样（5 样本）。
			name: "15s→60s 周期间变更",
			fine: append(
				gapSamples(15, now-600, now-300, 30, 0),
				gapSamples(60, now-300, now, 10, 1)...),
			wantBase: 100, wantCur: 100,
		},
		{
			// 基线窗口内部 60s→15s 过渡：2 个 60s 样本 + 12 个 15s 样本，各段按
			// 自身节奏分段计，满采样 → 100%；当前窗口 15s 满采样。
			name: "基线窗口内 60s→15s 过渡",
			fine: append(
				append(
					gapSamples(60, now-600, now-480, 30, 0),
					gapSamples(15, now-480, now-300, 30, 0)...),
				gapSamples(15, now-300, now, 10, 1)...),
			wantBase: 100, wantCur: 100,
		},
		{
			// 当前窗口内部 15s→60s 过渡：9 个 15s 样本 + 3 个 60s 样本，满采样
			// → 100%；基线 15s 满采样。
			name: "当前窗口内 15s→60s 过渡",
			fine: append(
				gapSamples(15, now-600, now-300, 30, 0),
				append(
					gapSamples(15, now-300, now-165, 10, 1),
					gapSamples(60, now-165, now, 10, 1)...)...),
			wantBase: 100, wantCur: 100,
		},
		{
			// R4 反例（P1-19）：当前窗口前 180s @60s（3 样本：now-300/-240/-180）
			// + 后 120s @15s（8 样本：now-120 … now-15），共 11 样本满采样。
			// 旧全局中位数算法：中位间隔 15s → 期望 20 → 11/20 = 55% < 60% 被
			// 错误拒绝；分段节奏算法期望 11 → 100%。
			name: "R4 反例：180s@60s + 120s@15s 满采样",
			fine: append(
				gapSamples(15, now-600, now-300, 30, 0),
				append(
					gapSamples(60, now-300, now-179, 10, 1),
					gapSamples(15, now-120, now, 10, 1)...)...),
			wantBase: 100, wantCur: 100,
		},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: c.fine,
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		if ev.BaselineCoveragePct != c.wantBase || ev.CoveragePct != c.wantCur {
			t.Fatalf("%s: coverage = base %.1f cur %.1f, want %.1f/%.1f (%+v)",
				c.name, ev.BaselineCoveragePct, ev.CoveragePct, c.wantBase, c.wantCur, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		if !spike {
			t.Fatalf("%s: interval change must not suppress spike: %+v", c.name, ev)
		}
	}
}

// 验收（P1-19 R5）：孤立大间隔（监控中断/窗口边界缺口/稀疏采样）没有重复节奏
// 证据，绝不重定义局部节奏。R5 反例：300s 窗口归档 0,15,30,45,60,285（末样本
// 为失败轮询），gap 序列 15,15,15,15,225：225s 中断按既定 15s 节奏折算为 15 个
// 缺失轮询 → 期望 4+15+1=20，覆盖率 5/20=25% < 60%，不产生伪骤升（旧算法取
// [15,225] 上中位 225 自成一档 → 98.68% 通过门槛）。前导缺口 225..285 同理
// 25%；稀疏双样本 0,285 无邻居回退默认 15s 节奏 → 期望 20，覆盖率 10%。
func TestAIGatewayCoverageSparseOutageGaps(t *testing.T) {
	now := s5Now
	valid := func(ts int64) aiHistSample {
		return aiHistSample{T: ts, Valid: true, GatewayValid: true, GatewayRequests: 10, GatewayErrors: 1}
	}
	// 基线窗口 [now-600, now-300)：15s 满采样 20 条（安静基线，30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	cases := []struct {
		name      string
		curFine   []aiHistSample
		wantCur   float64
		wantSpike bool
	}{
		{
			// R5 反例：尾部监控中断。gap 15×4 + 225 → 期望 20，覆盖率 25%。
			name: "trailing outage gap",
			curFine: []aiHistSample{
				valid(now - 300), valid(now - 285), valid(now - 270), valid(now - 255), valid(now - 240),
				{T: now - 15, Valid: true, GatewayValid: false, GatewayRequests: 10, GatewayErrors: 1},
			},
			wantCur: 25, wantSpike: false,
		},
		{
			// 前导缺口：225s 未采样 + 5 条 15s 采样 → 期望 4+15+1=20，覆盖率 25%。
			name: "leading outage gap",
			curFine: []aiHistSample{
				valid(now - 75), valid(now - 60), valid(now - 45), valid(now - 30), valid(now - 15),
			},
			wantCur: 25, wantSpike: false,
		},
		{
			// 稀疏双样本 0,285：唯一 gap 无邻居，回退默认 15s 节奏 → 期望 19+1=20，
			// 覆盖率 2/20=10%。
			name: "sparse two-sample window",
			curFine: []aiHistSample{
				valid(now - 300), valid(now - 15),
			},
			wantCur: 10, wantSpike: false,
		},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), c.curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		if ev.CoveragePct != c.wantCur {
			t.Fatalf("%s: current coverage = %.1f, want %.1f (%+v)", c.name, ev.CoveragePct, c.wantCur, ev)
		}
		if ev.CoveragePct >= diagAIGatewayMinCoveragePct {
			t.Fatalf("%s: outage gaps must not inflate coverage: %+v", c.name, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		if spike != c.wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, c.wantSpike, ev)
		}
	}
}

// 验收（P1-19 R6）：同一窗口内完整 2× 节奏台阶（15s→30s）绝不被合并为一段。
// R6 反例：当前窗口 [now-300, now) 归档 12 条采样，ts 0,15,30,45,60,90,120,
// 150,180,210,240,270（4×15s 间隔 + 7×30s 间隔，真实期望 12）。旧算法把两段
// 按相邻比值 ≤2 合并、取中位 30 → 期望 4×0.5+7×1+尾部 1 = 10 → 6/12=50% 被
// 虚增为 60% 通过门槛；新算法按段锚定节奏分段折算 → 期望 12 → 6 条有效 =
// 50% < 60% 拒绝，8 条有效 = 66.7% ≥ 60% 接受（60% 门槛两侧均覆盖）。
func TestAIGatewayCoverageMixedCadenceStep(t *testing.T) {
	now := s5Now
	// 真实 15s→30s 节奏台阶：4×15s + 7×30s 间隔，共 12 条归档采样。
	stepTS := []int64{0, 15, 30, 45, 60, 90, 120, 150, 180, 210, 240, 270}
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	cases := []struct {
		name      string
		validN    int
		wantSpike bool
	}{
		{"6/12 = 50% 拒绝", 6, false},
		{"8/12 = 66.7% 接受", 8, true},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(stepTS))
		for i, off := range stepTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 12)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		if spike != c.wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, c.wantSpike, ev)
		}
	}
}

// 验收（P1-19 R7 反例 A）：节奏台阶 + 部分尾段间隔。当前窗口 [now-300, now)
// 归档 12 条采样，ts 0,15,30,45,75,105,135,165,195,225,255,285（4×15s 间隔 +
// 7×30s 间隔 + 15s 尾部余量）。分段折算 = 3 + 8 + 0.5 = 11.5 < 12（每条归档
// 采样都是真实轮询机会），7/11.5 = 60.87% 错误越过门槛。取 max(期望, 采样数)
// = 12 后：7/12 = 58.33% 拒绝，8/12 = 66.7% 接受。
func TestAIGatewayCoverageCadencePartialTailFloor(t *testing.T) {
	now := s5Now
	stepTS := []int64{0, 15, 30, 45, 75, 105, 135, 165, 195, 225, 255, 285}
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	cases := []struct {
		name      string
		validN    int
		wantSpike bool
	}{
		{"7/12 = 58.3% 拒绝", 7, false},
		{"8/12 = 66.7% 接受", 8, true},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(stepTS))
		for i, off := range stepTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 12)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		if spike != c.wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, c.wantSpike, ev)
		}
	}
}

// 验收（P1-19 R8 反例 C）：内部缺失轮询（无归档占位）。在反例 A（ts 0,15,30,45,
// 75,105,135,165,195,225,255,285）基础上删除 135s 处采样：窗口 [now-300, now)
// 归档 11 条 ts 0,15,30,45,75,105,165,195,225,255,285，105→165 的 60s 孤立缺口
// 两侧均为 30s 节奏，推断局部节奏 30s，缺失 1 次轮询 → 真实机会数 12。分段
// 折算 = 3×1 + 6×1 + 2 + 尾部 15/30=0.5 = 11.5 < 12，7/11.5 = 60.87% 错误越过
// 门槛；离散机会数 max(11.5, 11+1) = 12 后：7/12 = 58.33% 拒绝，8/12 = 66.7%
// 接受（60% 门槛两侧均覆盖）。
func TestAIGatewayCoverageMissedInteriorPollFloor(t *testing.T) {
	now := s5Now
	stepTS := []int64{0, 15, 30, 45, 75, 105, 165, 195, 225, 255, 285}
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	cases := []struct {
		name      string
		validN    int
		wantSpike bool
	}{
		{"7/12 = 58.3% 拒绝", 7, false},
		{"8/12 = 66.7% 接受", 8, true},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(stepTS))
		for i, off := range stepTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 12)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		if spike != c.wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, c.wantSpike, ev)
		}
	}
}

// 验收（P1-19 反例 D）：前导缺失轮询（首条观测不在窗口起点）。在反例 A 基础上
// 删除 t=0 处采样：窗口 [now-300, now) 归档 11 条 ts 15,30,45,75,105,135,165,
// 195,225,255,285。窗口半开 [from, to)，from 是含首轮询槽位：lead=15 恰为边界
// 节奏 15s，t=0 槽位完整错过（floor(15/15)=1 次前导缺失）。分段折算 = 2×1 +
// 8×1 + 尾部 15/30=0.5 = 11.5，旧 1.25×c 检查（15 >= 18.75 false）漏掉该缺口，
// 7/11.5 = 60.87% 错误越过门槛；离散机会数 max(11.5, 11+1) = 12 后：7/12 =
// 58.33% 拒绝，8/12 = 66.7% 接受（60% 门槛两侧均覆盖）。
func TestAIGatewayCoverageMissedLeadingPollFloor(t *testing.T) {
	now := s5Now
	stepTS := []int64{15, 30, 45, 75, 105, 135, 165, 195, 225, 255, 285}
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	cases := []struct {
		name      string
		validN    int
		wantSpike bool
	}{
		{"7/12 = 58.3% 拒绝", 7, false},
		{"8/12 = 66.7% 接受", 8, true},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(stepTS))
		for i, off := range stepTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 12)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		if spike != c.wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, c.wantSpike, ev)
		}
	}
}

// 验收（P1-19 R10 反例 E）：尾部缺失轮询（末槽位严格在窗口内）。稳定 27s 节奏，
// 窗口 [now-300, now) 归档 11 条 ts 0,27,...,270，调度槽位 0,27,...,297 共 12 个：
// 槽位 297 严格在窗口内且完整错过。trail=30 > cad=27，超出 3 >= max(2, 2.7) →
// 缺失 ceil(30/27)-1 = 1 次。旧 1.25×c 检查（30 >= 33.75 false）漏掉该缺口，
// 7/11.1111 = 63.0% 错误越过门槛；离散机会数 max(11.1111, 11+1) = 12 后：
// 7/12 = 58.33% 拒绝，8/12 = 66.7% 接受（60% 门槛两侧均覆盖）。
func TestAIGatewayCoverageMissedTrailingPollFloor(t *testing.T) {
	now := s5Now
	stepTS := []int64{0, 27, 54, 81, 108, 135, 162, 189, 216, 243, 270}
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	cases := []struct {
		name      string
		validN    int
		wantSpike bool
	}{
		{"7/12 = 58.3% 拒绝", 7, false},
		{"8/12 = 66.7% 接受", 8, true},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(stepTS))
		for i, off := range stepTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 12)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		if spike != c.wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, c.wantSpike, ev)
		}
	}
}

// 验收（P1-19 反例 F）：尾部缺失槽位判定相位感知。27s 调度整体平移 phase 秒，
// 窗口 [now-300, now) 归档 11 条 ts phase, phase+27, ..., phase+270：
//   - phase 0/1/2：最后调度槽位 phase+297 严格在窗口内且完整错过 → 12 个机会，
//     7/12 = 58.33% 拒绝，8/12 = 66.7% 接受。phase 1（反例 F 本体）trail=29，
//     旧抖动守卫（超出 2 < max(2, 2.7)）漏计，7/11.1111 = 63.0% 错误越过门槛；
//     相位网格 1+11×27 = 298 < 300 计 1 次缺失。
//   - phase 3：273+27 = 300 为排他边界不在窗口内 → 11 个机会（分段期望
//     10+3/27+1 = 11.1111），7/11.1111 = 63.0% 接受，6/11.1111 = 54.0% 拒绝。
func TestAIGatewayCoverageShifted27sPhaseSweep(t *testing.T) {
	now := s5Now
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	phase3Den := 10.0 + 3.0/27.0 + 1.0 // 分段期望：10 个间隔 + lead 3/27 + trail 27/27
	cases := []struct {
		name      string
		phase     int64
		validN    int
		wantDen   float64
		wantSpike bool
	}{
		{"phase 0: 7/12 = 58.3% 拒绝", 0, 7, 12, false},
		{"phase 0: 8/12 = 66.7% 接受", 0, 8, 12, true},
		{"phase 1: 7/12 = 58.3% 拒绝", 1, 7, 12, false},
		{"phase 1: 8/12 = 66.7% 接受", 1, 8, 12, true},
		{"phase 2: 7/12 = 58.3% 拒绝", 2, 7, 12, false},
		{"phase 2: 8/12 = 66.7% 接受", 2, 8, 12, true},
		{"phase 3: 7/11.1111 = 63.0% 接受", 3, 7, phase3Den, true},
		{"phase 3: 6/11.1111 = 54.0% 拒绝", 3, 6, phase3Den, false},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, 11)
		for i := 0; i < 11; i++ {
			curFine = append(curFine, aiHistSample{T: now - 300 + c.phase + int64(i)*27, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, c.wantDen)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		if spike != c.wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, c.wantSpike, ev)
		}
	}
}

// 验收（P1-19 R12 反例 G）：尾部相位网格锚定重复时序证据，首条/末条观测的
// 完成抖动不再把整条 run 锚死在首样本上。27s 调度窗口 [now-300, now)：
//   - 反例 G 本体：首条观测晚完成 3s 且末槽位 297 错过，归档 ts
//     3,27,...,270（11 条）。旧实现锚在首样本：3+11×27=300 不 < 300，漏掉
//     槽位 297，7/11.1111 = 63.0% 错误越过门槛。run 相位中位 0（10 个样本
//     相位 0、仅首样本相位 3），网格 0+10×27=270，下一槽位 297 < 300 →
//     1 次缺失 → 12 个机会：7/12 = 58.33% 拒绝，8/12 = 66.7% 接受。
//   - 相位 2 且末条观测晚 1s：归档 ts 2,29,...,245,273（11 条），尾部
//     trail=27 恰为节奏，旧实现完全跳过尾部判定。相位中位 2（10 个样本相位
//     2、末样本相位 3），k=round((273-2)/27)=10，网格 2+270=272，下一槽位
//     299 < 300 → 1 次缺失 → 12 个机会：7/12 = 58.33% 拒绝，8/12 = 66.7%
//     接受（60% 门槛两侧均覆盖）。
func TestAIGatewayCoverage27sDelayedFirstObservation(t *testing.T) {
	now := s5Now
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	delayedFirst := []int64{3, 27, 54, 81, 108, 135, 162, 189, 216, 243, 270}
	phase2Late := []int64{2, 29, 56, 83, 110, 137, 164, 191, 218, 245, 273}
	cases := []struct {
		name   string
		curTS  []int64
		validN int
	}{
		{"反例 G：7/12 = 58.3% 拒绝", delayedFirst, 7},
		{"反例 G：8/12 = 66.7% 接受", delayedFirst, 8},
		{"相位 2 末条晚 1s：7/12 = 58.3% 拒绝", phase2Late, 7},
		{"相位 2 末条晚 1s：8/12 = 66.7% 接受", phase2Late, 8},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(c.curTS))
		for i, off := range c.curTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 12)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		wantSpike := c.validN >= 8
		if spike != wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, wantSpike, ev)
		}
	}
}

// 验收（P1-19 R13 反例 H）：相位 2 且末条观测晚完成 2s。27s 调度窗口
// [now-300, now) 归档 ts 2,29,...,245,274（11 条）：最后间隔 29 在抖动带内，
// trail=26 < c=27，旧实现两个尾部分支都不进入，相位网格被跳过，期望分母
// 11.1111，7/11.1111 = 63.0% 错误越过 60% 门槛。有界完成抖动（±25%）可把
// 末条观测推到节奏阈值两侧：相位中位 2，k=round((274-2)/27)=10，网格
// 2+270=272，下一槽位 299 < 300 → 1 次缺失 → 12 个机会：7/12 = 58.33%
// 拒绝，8/12 = 66.7% 接受。
func TestAIGatewayCoverage27sPhase2LateTwoSeconds(t *testing.T) {
	now := s5Now
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	curTS := []int64{2, 29, 56, 83, 110, 137, 164, 191, 218, 245, 274}
	cases := []struct {
		name   string
		validN int
	}{
		{"反例 H：7/12 = 58.3% 拒绝", 7},
		{"反例 H：8/12 = 66.7% 接受", 8},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(curTS))
		for i, off := range curTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 12)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		wantSpike := c.validN >= 8
		if spike != wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, wantSpike, ev)
		}
	}
}

// 验收（P1-19 R14 反例 I）：相位 2 尾部连丢 2 个调度槽位且末条晚 2s。27s 调度
// 窗口 [now-300, now) 槽位 2,29,...,245,272,299：槽位 245 晚 2s 完成（247），
// 槽位 272/299 整体缺失，归档 10 条 ts 2,29,...,218,247。trail=53 >= 1.25×27，
// 旧实现 ceil(53/27)-1 = 1 次缺失，分母 max(11.1111, 10+1) = 11.1111，
// 7/11.1111 = 63.0% 错误越过 60% 门槛。相位中位 2（9 个样本相位 2、末样本
// 相位 4），k=round((247-2)/27)=9，gridLast=245，槽位 272、299 严格在窗口内
// → 2 次缺失 → 12 个机会：7/12 = 58.33% 拒绝，8/12 = 66.7% 接受。
func TestAIGatewayCoverage27sPhase2TwoTrailingMisses(t *testing.T) {
	now := s5Now
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	curTS := []int64{2, 29, 56, 83, 110, 137, 164, 191, 218, 247}
	cases := []struct {
		name   string
		validN int
	}{
		{"反例 I：7/12 = 58.3% 拒绝", 7},
		{"反例 I：8/12 = 66.7% 接受", 8},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(curTS))
		for i, off := range curTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 12)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		wantSpike := c.validN >= 8
		if spike != wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, wantSpike, ev)
		}
	}
}

// 验收（P1-19 R15 反例 J）：相位 2 且 5 个内部槽位晚完成 1s、尾部连丢 2 槽。
// 27s 调度窗口 [now-300, now) 槽位 2,29,...,299：槽位 110,137,164,191,218 各
// 晚 1s 完成（111,138,165,192,219），槽位 272/299 整体缺失，归档 10 条
// ts 2,29,56,83,111,138,165,192,219,245。相位排序 [2×5, 3×5] 对半分，旧实现
// 取上中位 3，网格前移 1s：gridLast=246，槽位 273 在窗口内、300 为排他边界，
// 丢掉槽位 299 → 1 次缺失 → 机会 11（分段期望 11.1111），7/11.1111 = 63.0%
// 错误越过门槛。完成时间戳只会延迟不会提前，对半分取下中位 2：k=round(
// (245-2)/27)=9，gridLast=245，槽位 272/299 均在窗口内 → 2 次缺失 → 12 个
// 机会：7/12 = 58.33% 拒绝，8/12 = 66.7% 接受。
func TestAIGatewayCoverage27sPhase2InteriorJitter(t *testing.T) {
	now := s5Now
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	curTS := []int64{2, 29, 56, 83, 111, 138, 165, 192, 219, 245}
	cases := []struct {
		name   string
		validN int
	}{
		{"反例 J：7/12 = 58.3% 拒绝", 7},
		{"反例 J：8/12 = 66.7% 接受", 8},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(curTS))
		for i, off := range curTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 12)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		wantSpike := c.validN >= 8
		if spike != wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, wantSpike, ev)
		}
	}
}

// 验收（P1-19 R13 反例 H + R14 反例 I + R15 反例 J）：27s 相位扫描叠加首条/
// 内部/末条独立完成抖动 0..3s 与 0..3 个尾部调度槽位缺失。首条晚 d0、内部
// 槽位（第 2 条）晚 di、末条晚 d1（其余按调度槽位 phase+27k），末 m 个槽位
// 整体缺失：内部分段期望恒为 300/27 = 11.1111（内部抖动在跨度内相互抵消，
// lead+间隔和+trail = 300），内部间隔与 lead 均不触发缺失；尾部分支相位网格
// 逐槽位累加 (gridLast, to) 内缺失：phase 0/1/2 时网格 gridLast =
// phase+27×(11-m)，槽位 phase+27×(12-m)..phase+297 共 m 个严格在窗口内 → m
// 次缺失 → 机会数恒 12（7/12 = 58.33% 拒绝，8/12 = 66.7% 接受）；phase 3 时
// 网格 gridLast = 3+27×(10-m)，槽位 3+27×(11-m)..273 共 m 个在窗口内 → m 次
// 缺失，但机会数 n+m = 11 低于分段期望 11.1111，R8 取 max 后分母恒为
// 11.1111（7/11.1111 = 63.0% 接受，8/11.1111 = 72.7% 接受）。内部抖动
// （如反例 J 的 1s 完成延迟）不改变相位下中位（仅 1 个样本相位偏移、其余
// 样本相位一致），网格锚定与缺失数与无内部抖动一致。
func TestAIGatewayCoverage27sPhaseSweepJitteredEnds(t *testing.T) {
	now := s5Now
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	for phase := int64(0); phase <= 3; phase++ {
		// phase 0/1/2 调度槽位 phase+27k（k=0..11）共 12 个；phase 3 时
		// 300 为排他边界，槽位 k=0..10 共 11 个。
		kMax := int64(11)
		if phase == 3 {
			kMax = 10
		}
		for m := 0; m <= 3; m++ {
			for d0 := int64(0); d0 <= 3; d0++ {
				for di := int64(0); di <= 3; di++ {
					for d1 := int64(0); d1 <= 3; d1++ {
						n := int(kMax) - m + 1
						curTS := make([]int64, n)
						for i := range curTS {
							curTS[i] = phase + int64(i)*27
						}
						curTS[0] += d0
						curTS[1] += di
						curTS[n-1] += d1
						// 分段期望与 aiWindowExpectedSamples 同口径：间隔按段节奏
						// 27 逐项累加，再加 lead/trail；期望取 max(分段, 采样数,
						// 采样数+尾部缺失槽位数)（R7/R8 口径）。phase 0/1/2 分母
						// 恒为 12，phase 3 分母恒为分段期望 ~11.1111。
						seg := 0.0
						for i := 1; i < len(curTS); i++ {
							seg += float64(curTS[i]-curTS[i-1]) / 27.0
						}
						seg += float64(curTS[0]) / 27.0
						seg += float64(300-curTS[len(curTS)-1]) / 27.0
						wantDen := seg
						if float64(n) > wantDen {
							wantDen = float64(n)
						}
						if opp := float64(n + m); opp > wantDen {
							wantDen = opp
						}
						name := fmt.Sprintf("phase %d 首条晚 %ds 内部晚 %ds 末条晚 %ds 缺 %d 槽", phase, d0, di, d1, m)
						for _, validN := range []int{7, 8} {
							st := newAIHistoryStore("")
							curFine := make([]aiHistSample, 0, len(curTS))
							for i, off := range curTS {
								curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < validN, GatewayRequests: 10, GatewayErrors: 1})
							}
							st.data["n1|manual:gw-1"] = &aiHistorySeries{
								NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
								Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
							}
							evs := st.aiGatewayEvidenceForNode("n1", now)
							if len(evs) != 1 {
								t.Fatalf("%s: expected 1 evidence, got %+v", name, evs)
							}
							ev := evs[0]
							cn := fmt.Sprintf("%s: %d 有效", name, validN)
							wantPct := aiGatewayCoveragePct(validN, wantDen)
							if ev.CoveragePct != wantPct {
								t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", cn, ev.CoveragePct, wantPct, ev)
							}
							spike, _ := aiGatewayErrorSpike(ev, now)
							wantSpike := aiGatewayCoveragePct(validN, wantDen) >= diagAIGatewayMinCoveragePct
							if spike != wantSpike {
								t.Fatalf("%s: spike = %v, want %v (%+v)", cn, spike, wantSpike, ev)
							}
						}
					}
				}
			}
		}
	}
}

// 验收（P1-19 R16 反例 K）：26s 相位 13 跨越 c/2 回绕边界的相位重建。26s 调度
// 窗口 [now-300, now) 槽位 13,39,...,299：5 个内部槽位 117,143,169,195,221 各
// 晚 1s 完成（118,144,170,196,222），槽位 273/299 整体缺失，归档 10 条
// ts 13,39,65,91,118,144,170,196,222,247。相位 13×5 + 14×5 对半分且 14 在
// c/2=13 之上：旧 c/2 映射把 14 变成 -12 < 13，下中位取 -12 回绕到 14，网格
// 前移 1s：gridLast=248，槽位 274 计 1 次、300 为排他边界，分母
// max(11.5385, 10+1) = 11.5385，7/11.5385 = 60.67% 错误越过门槛。完成时间戳
// 只会延迟：相位聚在最小相位 13 起 < c/4=6.5 的抖动带内，锚定最小相位 13：
// k=round((247-13)/26)=9，gridLast=247，槽位 273/299 均在窗口内 → 2 次缺失 →
// 12 个机会：7/12 = 58.33% 拒绝，8/12 = 66.7% 接受。
func TestAIGatewayCoverage26sPhase13WrapBoundaryInteriorJitter(t *testing.T) {
	now := s5Now
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	curTS := []int64{13, 39, 65, 91, 118, 144, 170, 196, 222, 247}
	cases := []struct {
		name   string
		validN int
	}{
		{"反例 K：7/12 = 58.3% 拒绝", 7},
		{"反例 K：8/12 = 66.7% 接受", 8},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(curTS))
		for i, off := range curTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 12)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		wantSpike := c.validN >= 8
		if spike != wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, wantSpike, ev)
		}
	}
}

// 验收（P1-19 R18 反例 L3）：26s 相位 13，首条观测 ts=20 是孤立 +7s 迟到缺口
// （gaps[0]=19 < 0.75×26=19.5），其后 8 个间隔全在 26s 抖动带内。run 相位
// [13×5, 14×4]（k=1..9），ts[0]=20 相位 20 单独成孤立缺口被 runStart 抖动带
// 检查拦在 run 外。k=round((247-13)/26)=9，gridLast=247，槽位 273/299 均在窗口
// 内 → 2 次缺失 → 12 个机会：7/12 = 58.33% 拒绝，8/12 = 66.67% 接受。旧实现
// runStart 只比较 gapCad==c，把孤立 19s 缺口连同相位 20 样本拉进 run，相位
// [13×5,14×4,20] span=7 > c/4=6.5，p<0 回退 c/2 映射把相邻相位 13(+13)/14(-12)
// 撕到 norm 两端，下中位取 -6 回绕 p=20，网格前移 gridLast=254 仅计槽位 280，
// 分母 max(11.5385, 11) = 11.5385，7/11.5385 = 60.67% 错误越过门槛。
func TestAIGatewayCoverage26sOutlierPlusWrapInteriorJitter(t *testing.T) {
	now := s5Now
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	curTS := []int64{20, 39, 65, 91, 118, 144, 170, 196, 221, 247}
	cases := []struct {
		name   string
		validN int
	}{
		{"反例 L3：7/12 = 58.3% 拒绝", 7},
		{"反例 L3：8/12 = 66.7% 接受", 8},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(curTS))
		for i, off := range curTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 12)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		wantSpike := c.validN >= 8
		if spike != wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, wantSpike, ev)
		}
	}
}

// 验收（R19-P1-03，与 L3 对称的末样本迟到）：26s 相位 13，末条采样 ts=280 孤立
// 晚 7s 完成（gaps[9]=33 > 1.25×26=32.5，槽位 273 晚完成、299 缺失），runStart
// 截断在 n-1，尾部 run 只剩单样本。旧实现单样本相位 280 mod 26 = 20，
// gridLast=280、下一槽位 306，丢失槽位 299，分母 11.5385，7/11.5385 = 60.67%
// 错误越过门槛。新实现由前段 26s 抖动带 run（ts 13..247，10 个样本相位全 13）
// 重建相位 p=13，锚定 <= ts[n-1] 的调度槽位 k=round((280-13)/26)=10，
// gridLast=273，槽位 299 计 1 次缺失 → 12 个机会：7/12 = 58.33% 拒绝，
// 8/12 = 66.67% 接受。
func TestAIGatewayCoverage26sLateFinalSample(t *testing.T) {
	now := s5Now
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	curTS := []int64{13, 39, 65, 91, 117, 143, 169, 195, 221, 247, 280}
	cases := []struct {
		name   string
		validN int
	}{
		{"R19-P1-03：7/12 = 58.3% 拒绝", 7},
		{"R19-P1-03：8/12 = 66.7% 接受", 8},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(curTS))
		for i, off := range curTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 12)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		wantSpike := c.validN >= 8
		if spike != wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, wantSpike, ev)
		}
	}
}

// 验收（R20-P1-03）：14s 相位 5，末 3 个采样分别晚 1s/1s/7s 完成，槽位 299 整体
// 缺失。窗口 [now-300, now) 归档 21 条 ts 5,19,...,243,258,272,292。前段 14s
// 抖动带 run（ts 5..272，相位 [5×18, 6, 6] 紧聚 span=1 <= c/4=3.5）重建相位
// p=5，末条晚 7s：(292-5)/14 = 20.5 旧 round 锚定 k=21，gridLast=299 > ts[n-1]
// =292，把缺失槽位 299 当作已观测，分母 max(21.4286, 21) = 21.4286，
// 13/21.4286 = 60.67% 错误越过 60% 门槛。紧聚相位 floor 锚定：gridLast=285 <=
// 292，槽位 299 计 1 次缺失 → 21+1 = 22 个机会：13/22 = 59.09% 拒绝，
// 14/22 = 63.64% 接受。
func TestAIGatewayCoverage14sHalfCadenceRounding(t *testing.T) {
	now := s5Now
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	curTS := []int64{5, 19, 33, 47, 61, 75, 89, 103, 117, 131, 145, 159, 173, 187, 201, 215, 229, 243, 258, 272, 292}
	cases := []struct {
		name   string
		validN int
	}{
		{"R20-P1-03：13/22 = 59.1% 拒绝", 13},
		{"R20-P1-03：14/22 = 63.6% 接受", 14},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(curTS))
		for i, off := range curTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 22)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		wantSpike := c.validN >= 14
		if spike != wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, wantSpike, ev)
		}
	}
}

// 验收（R21-P1-09）：14s 相位 5，槽位 47/61/75 分别晚 2s/4s/2s 完成（49,65,77），
// 槽位 257/271 晚 1s（258,272），槽位 285 晚 7s（292），槽位 299 整体缺失。窗口
// [now-300, now) 归档 21 条 ts 5,19,33,49,65,77,89,...,243,258,272,292。末条间隔
// 20 > 1.25×14 出抖动带，尾部 run 只剩末条孤立迟到（runStart == n-1），前段 14s
// 抖动带 run（ts 5..272）相位 [5×15, 6×2, 7×2, 9×1] 最小覆盖弧 span=4 > c/4=3.5
// 散布，回退圆环展开下中位偏移 p=5。(292-5)/14 = 20.5 round 锚 k=21，
// gridLast=299 > ts[n-1]=292 丢槽位 299，分母 max(21.4286, 21) = 21.4286，
// 13/21.4286 = 60.67% 错误越过 60% 门槛并触发加速卡关联 warning。末条孤立迟到
// 一律 floor：gridLast=285 <= 292，槽位 299 计 1 次缺失 → 21+1 = 22 个机会：
// 13/22 = 59.09% 拒绝，14/22 = 63.64% 接受。
func TestAIGatewayCoverage14sDispersedPhaseHalfCadenceRounding(t *testing.T) {
	now := s5Now
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	curTS := []int64{5, 19, 33, 49, 65, 77, 89, 103, 117, 131, 145, 159, 173, 187, 201, 215, 229, 243, 258, 272, 292}
	cases := []struct {
		name   string
		validN int
	}{
		{"R21-P1-09：13/22 = 59.1% 拒绝", 13},
		{"R21-P1-09：14/22 = 63.6% 接受", 14},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(curTS))
		for i, off := range curTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 22)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		wantSpike := c.validN >= 14
		if spike != wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, wantSpike, ev)
		}
	}
}

// 验收（R22-P1-13）：14s 相位 5 渐进迟到，无孤立末条缺口。ts 5,19,...,243 后
// 末三条 259,275,292 分别晚 2/4/7s（槽位 257/271/285），槽位 299 整体缺失。
// 末三间隔 16,16,17 全在 c 抖动带内，runStart=0、prevRunStart=-1，走普通尾部
// run 分支。相位分布 5×18 + 7 + 9 + 12，span=7 > c/4=3.5 散布回退下中位 p=5，
// (292-5)/14 = 20.5 旧 round 锚 k=21、gridLast=299 > ts[n-1]=292，槽位 299 被
// 末条迟到完成冒名顶替丢失，分母 max(21.4286, 21) = 21.4286，13/21.4286 =
// 60.67% 错误越过门槛。floor 锚 gridLast=285，槽位 299 计 1 次缺失 → 22 个
// 机会：13/22 = 59.09% 拒绝，14/22 = 63.64% 接受。
func TestAIGatewayCoverage14sGradualLateTrailingRounding(t *testing.T) {
	now := s5Now
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	curTS := []int64{5, 19, 33, 47, 61, 75, 89, 103, 117, 131, 145, 159, 173, 187, 201, 215, 229, 243, 259, 275, 292}
	cases := []struct {
		name   string
		validN int
	}{
		{"R22-P1-13：13/22 = 59.1% 拒绝", 13},
		{"R22-P1-13：14/22 = 63.6% 接受", 14},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(curTS))
		for i, off := range curTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 22)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		wantSpike := c.validN >= 14
		if spike != wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, wantSpike, ev)
		}
	}
}

// 验收（P1-19 R16 多数内部抖动）：27s 相位 2 且 6 个内部槽位晚 1s 完成、尾部
// 连丢 2 槽。槽位 2,29,...,299：槽位 83,110,137,164,191,218 各晚 1s 完成
// （84,111,138,165,192,219），槽位 272/299 整体缺失，归档 10 条
// ts 2,29,56,84,111,138,165,192,219,245。相位排序 2×4 + 3×6，下中位取 3，
// 网格前移 1s：gridLast=246，槽位 273 计 1 次、300 为排他边界，分母
// max(11.1111, 10+1) = 11.1111，7/11.1111 = 63.0% 错误越过门槛。完成时间戳
// 只会延迟：相位聚在最小相位 2 起 < c/4=6.75 的抖动带内，锚定最小相位 2：
// k=round((245-2)/27)=9，gridLast=245，槽位 272/299 均在窗口内 → 2 次缺失 →
// 12 个机会：7/12 = 58.33% 拒绝，8/12 = 66.7% 接受。
func TestAIGatewayCoverage27sPhase2MajorityInteriorJitter(t *testing.T) {
	now := s5Now
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	curTS := []int64{2, 29, 56, 84, 111, 138, 165, 192, 219, 245}
	cases := []struct {
		name   string
		validN int
	}{
		{"多数内部抖动：7/12 = 58.3% 拒绝", 7},
		{"多数内部抖动：8/12 = 66.7% 接受", 8},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(curTS))
		for i, off := range curTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 12)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		wantSpike := c.validN >= 8
		if spike != wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, wantSpike, ev)
		}
	}
}

// 验收（P1-19 R17 反例 L1）：12s→25s 节奏过渡，25s run 相位跨 0/c-1 回绕边界：
// ts 0,12,24,49,75,100,125,150,175,200,224,249，run 相位 24×4 + 0×6，最小覆盖
// 圆弧 [24, 0]（maxGap=24，span=1 <= c/4=6.25）锚定 24：k=round((249-24)/25)=9，
// gridLast=249，槽位 274/299 均在窗口内 → 2 次缺失 → 14 个机会：8/14 = 57.14%
// 拒绝，9/14 = 64.29% 接受。旧线性 phases[0]=0 起检查 24-0=24 >= 6.25 回退
// c/2 映射下中位 0，网格前移 1s：gridLast=250，仅槽位 275 计 1 次缺失，分母
// max(13.04, 13) = 13.04，8/13.04 = 61.35% 错误越过门槛。
func TestAIGatewayCoverage25sWrapBoundaryArcAnchor(t *testing.T) {
	now := s5Now
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	curTS := []int64{0, 12, 24, 49, 75, 100, 125, 150, 175, 200, 224, 249}
	cases := []struct {
		name   string
		validN int
	}{
		{"反例 L1：8/14 = 57.1% 拒绝", 8},
		{"反例 L1：9/14 = 64.3% 接受", 9},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(curTS))
		for i, off := range curTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 14)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		wantSpike := c.validN >= 9
		if spike != wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, wantSpike, ev)
		}
	}
}

// 验收（P1-19 R17 反例 L2）：c=36 相位 11，完成抖动恰为 c/4：ts 11,47,92,128,
// 164,200,227，间隔 [36,45,36,36,36,27] 全在 1.25×c 段抖动带内（45 <= 45），
// run 相位 11×4 + 20×3，最大圆间隙为回绕 11+36-20=27，span=9 = c/4 恰好（与
// <= 1.25×c 段抖动带完成延迟 <= c/4 一致）锚定 11：k=round((227-11)/36)=6，
// gridLast=227，槽位 263/299 → 2 次缺失 → 9 个机会：5/9 = 55.56% 拒绝，
// 6/9 = 66.67% 接受。旧 < c/4 严格检查 20-11=9 >= 9 回退下中位 20，
// gridLast=236，仅槽位 272，分母 max(8.3333, 8) = 8.3333，5/8.3333 = 60.00%
// 错误越过门槛。
func TestAIGatewayCoverage36sExactQuarterBandAnchor(t *testing.T) {
	now := s5Now
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	curTS := []int64{11, 47, 92, 128, 164, 200, 227}
	cases := []struct {
		name   string
		validN int
	}{
		{"反例 L2：5/9 = 55.6% 拒绝", 5},
		{"反例 L2：6/9 = 66.7% 接受", 6},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(curTS))
		for i, off := range curTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 9)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		wantSpike := c.validN >= 6
		if spike != wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, wantSpike, ev)
		}
	}
}

// 验收（P1-19 R7 反例 B + R22-P1-13 floor 锚定）：有界抖动分组。20 条完整采样，
// ts 0,12,27,39,54,66,81,93,108,120,135,153,168,186,201,219,234,252,267,285，
// 间隔序列 [12,15]×5 + [18,15]×4 + [18]，尾部 15s 余量。锚定分段折算
// = 18.1667 < 20，取下限 max(18.1667, 20) = 20：11/20 = 55% 拒绝，12/20 =
// 60% 接受。R22-P1-13 散布相位 floor 锚（p=3，gridLast=273 <= ts[n-1]=285）
// 后槽位 291 如实计 1 次缺失，分母 21：11/21 = 52.38% 拒绝，12/21 = 57.14%
// 拒绝，13/21 = 61.90% 接受。
func TestAIGatewayCoverageJitterBandFloor(t *testing.T) {
	now := s5Now
	jitTS := []int64{0, 12, 27, 39, 54, 66, 81, 93, 108, 120, 135, 153, 168, 186, 201, 219, 234, 252, 267, 285}
	// 基线窗口 [now-600, now-300)：15s 满采样安静基线（30 请求 0 错误）。
	baseFine := make([]aiHistSample, 0, 20)
	for i := 0; i < 20; i++ {
		baseFine = append(baseFine, aiHistSample{T: now - 600 + int64(i)*15, Valid: true, GatewayValid: true, GatewayRequests: 30, GatewayErrors: 0})
	}
	cases := []struct {
		name      string
		validN    int
		wantSpike bool
	}{
		{"11/21 = 52.4% 拒绝", 11, false},
		{"12/21 = 57.1% 拒绝", 12, false},
		{"13/21 = 61.9% 接受", 13, true},
	}
	for _, c := range cases {
		st := newAIHistoryStore("")
		curFine := make([]aiHistSample, 0, len(jitTS))
		for i, off := range jitTS {
			curFine = append(curFine, aiHistSample{T: now - 300 + off, Valid: true, GatewayValid: i < c.validN, GatewayRequests: 10, GatewayErrors: 1})
		}
		st.data["n1|manual:gw-1"] = &aiHistorySeries{
			NodeID: "n1", Key: "n1|manual:gw-1", RecordID: "gw-1", Name: "GW", UpdatedAt: now,
			Fine: append(append([]aiHistSample(nil), baseFine...), curFine...),
		}
		evs := st.aiGatewayEvidenceForNode("n1", now)
		if len(evs) != 1 {
			t.Fatalf("%s: expected 1 evidence, got %+v", c.name, evs)
		}
		ev := evs[0]
		wantPct := aiGatewayCoveragePct(c.validN, 21)
		if ev.CoveragePct != wantPct {
			t.Fatalf("%s: current coverage = %.4f, want %.4f (%+v)", c.name, ev.CoveragePct, wantPct, ev)
		}
		spike, _ := aiGatewayErrorSpike(ev, now)
		if spike != c.wantSpike {
			t.Fatalf("%s: spike = %v, want %v (%+v)", c.name, spike, c.wantSpike, ev)
		}
	}
}

// 验收（P1-20）：展示标签相同但 BDF 身份不同的两台设备不得合并。同一时间戳下
// 设备 A（显存压力）与设备 B（高温）各计一条命中，凑满两条样本并产出双条件证据。
func TestDiagnoseAIDistinctDevicesSameLabelNotCollapsed(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(20, 200, 2, 200)}
	ts := s5Now - 30
	accs := []acceleratorEvidence{
		{NodeID: "n1", Vendor: "nvidia", Index: 3, BDF: "0000:aa:00.0", Name: "card", Timestamp: ts, MemUsedMB: 63000, MemTotalMB: 64000, TempC: 60},
		{NodeID: "n1", Vendor: "nvidia", Index: 3, BDF: "0000:ab:00.0", Name: "card", Timestamp: ts, MemUsedMB: 1000, MemTotalMB: 64000, TempC: 92},
	}
	fs, sev := s5Run(t, evs, accs, nil)
	f := s5FindAI(fs)
	if f == nil {
		t.Fatalf("distinct devices sharing a display label must each count: %+v", fs)
	}
	joined := strings.Join(f.Evidence, "\n")
	if !contains(joined, "显存") || !contains(joined, "温度") {
		t.Fatalf("expected VRAM evidence from device A and temp evidence from device B: %v", f.Evidence)
	}
	if sev != "warning" {
		t.Fatalf("expected warning, got %q", sev)
	}
}

// 验收（P1-20）：设备身份跨 index 变化保持稳定（拓扑重新枚举场景）。同一 BDF
// index 3 → 4 视为同一设备：仅一个展示标签（取最早命中读数的标签），绝不拆成
// 两台设备。
func TestDiagnoseAIDeviceIdentityStableAcrossIndexChange(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(20, 200, 2, 200)}
	accs := []acceleratorEvidence{
		{NodeID: "n1", Vendor: "nvidia", Index: 4, BDF: "0000:aa:00.0", Name: "card", Timestamp: s5Now - 10, MemUsedMB: 63000, MemTotalMB: 64000, TempC: 60},
		{NodeID: "n1", Vendor: "nvidia", Index: 3, BDF: "0000:aa:00.0", Name: "card", Timestamp: s5Now - 30, MemUsedMB: 1000, MemTotalMB: 64000, TempC: 92},
	}
	fs, _ := s5Run(t, evs, accs, nil)
	f := s5FindAI(fs)
	if f == nil {
		t.Fatal("expected correlation finding from one device observed twice")
	}
	joined := strings.Join(f.Evidence, "\n")
	if !contains(joined, "NVIDIA GPU #3 温度") || !contains(joined, "NVIDIA GPU #3 显存") {
		t.Fatalf("same device must render with one stable label: %v", f.Evidence)
	}
	if contains(joined, "#4") || contains(f.Summary, "#4") {
		t.Fatalf("index change must not create a second device identity: evidence=%v summary=%q", f.Evidence, f.Summary)
	}
}

// 加速卡观测环行为由 ai_accelerator_history_test.go 覆盖。
