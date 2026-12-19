package master

// S5 · AI 网关错误率骤升 × 加速卡资源压力关联诊断测试。
// 全部使用注入时钟（固定 now）与预准备证据，无真实 I/O。

import (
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
		LastSampleUnix: s5Now, CoveragePct: 100,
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

// 验收：严重骤升 + 显存与高温同时 → critical。
func TestDiagnoseAISpikeSevereBothConditionsCritical(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(50, 200, 1, 200)} // 0.5% → 25%
	accs := []acceleratorEvidence{s5Accel("nvidia", 0, s5Now-20, 62400, 64000, 89)}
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

// 验收：计数器复位/网关重启（当前窗口累计低于基线）→ 无伪骤升。
func TestDiagnoseAICounterResetNoSpike(t *testing.T) {
	evs := []aiGatewayEvidence{s5SpikeEvidence(5, 50, 20, 200)} // 当前累计 50 < 基线 200
	accs := []acceleratorEvidence{
		s5Accel("nvidia", 0, s5Now-30, 63000, 64000, 70),
		s5Accel("nvidia", 1, s5Now-15, 63100, 64000, 71),
	}
	fs, _ := s5Run(t, evs, accs, nil)
	if f := s5FindAI(fs); f != nil {
		t.Fatalf("counter reset must not spike: %+v", f)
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

// 骤升判定单元：相对倍数与基线安静区、覆盖率、时间新鲜度。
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
		{"coverage low", func() aiGatewayEvidence { e := s5SpikeEvidence(20, 200, 2, 200); e.CoveragePct = 50; return e }(), false},
		{"stale evidence", func() aiGatewayEvidence { e := s5SpikeEvidence(20, 200, 2, 200); e.ToUnix = s5Now - 400; return e }(), false},
	}
	for _, c := range cases {
		got, _ := aiGatewayErrorSpike(c.ev, s5Now)
		if got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// 历史聚合路径：aiGatewayEvidenceForNode 从 Fine 累计计数构造窗口证据并触发骤升。
func TestAIGatewayEvidenceFromHistoryStore(t *testing.T) {
	st := newAIHistoryStore("")
	now := time.Now().Unix()
	var fine []aiHistSample
	// 基线窗口 [now-600, now-300)：累计 0→200 请求、0→2 错误（1%）。
	// 当前窗口 [now-300, now]：累计 200→400 请求、2→22 错误（10%），20 条采样。
	for i := 0; i < 20; i++ {
		tS := now - 600 + int64(i)*15
		fine = append(fine, aiHistSample{T: tS, Valid: true, ReqT: float64(i)*10 + 10, ErrT: float64(i / 10)})
	}
	for i := 20; i < 40; i++ {
		tS := now - 300 + int64(i-20)*15
		fine = append(fine, aiHistSample{T: tS, Valid: true, ReqT: float64(i)*10 + 10, ErrT: 2 + float64((i-20)*20)/10})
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
	if ev.CurrentRequests != 190 || ev.CurrentErrors != 38 {
		t.Fatalf("current window wrong: %+v", ev)
	}
	if ev.BaselineRequests != 190 || ev.BaselineErrors != 1 {
		t.Fatalf("baseline window wrong: %+v", ev)
	}
	if ev.CoveragePct < diagAIGatewayMinCoveragePct {
		t.Fatalf("coverage wrong: %+v", ev)
	}
	spike, _ := aiGatewayErrorSpike(ev, now)
	if !spike {
		t.Fatalf("history-derived evidence must spike: %+v", ev)
	}
}

// 加速卡观测环行为由 ai_accelerator_history_test.go 覆盖。
