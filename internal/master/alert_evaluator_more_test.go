package master

// AlertEvaluator 补充状态机分支单测：活跃期 Detail 刷新、样本过期抑制、
// LastSeen 判定离线、温度拓扑回退、硬件规则在线守卫、SetInterval/Start/Stop
// 生命周期与 nil 依赖降级。复用 alert_evaluator_test.go 的 mock 基础设施。

import (
	"context"
	"strings"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/topology"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// hwSampleFixture 构造一份必然超阈的硬件采样（SMART 坏道 + 磁盘温度）。
func hwSampleFixture(collected int64) hardwareAlertSample {
	return hardwareAlertSample{
		collected: collected,
		disks: []topology.PhysicalDiskDetail{{
			Device: "/dev/sda",
			TempC:  80,
			Attributes: []topology.SMARTAttribute{
				{ID: "5", Label: "Reallocated_Sector_Ct", RawValue: 10},
			},
		}},
	}
}

// hwNoopExecutor 假执行器：无会话、无指令（pollHardware 提前返回路径）。
type hwNoopExecutor struct{}

func (hwNoopExecutor) ExecuteCommand(_ context.Context, _ string, _ protocol.CommandRequest) (*protocol.CommandResponse, error) {
	return nil, nil
}
func (hwNoopExecutor) HasSession(string) bool { return false }
func (hwNoopExecutor) ActiveCount() int       { return 0 }

func TestEvaluatorRefreshActiveDetail(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st := newTestEvaluator(t, base)
	defer func() { _ = ev.Close() }()

	ms.addNode(onlineNode("n1"))
	rule := onlyRule(st, AlertTypeCPUHigh)
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() - 1, CPUPct: 95}}
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("initial trigger failed: %d", rec.count("alert_triggered"))
	}

	// 活跃期间超阈值变化：仅刷新 Detail（去重），不新增事件/广播。
	ev.nowFn = func() time.Time { return base.Add(60 * time.Second) }
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 59, CPUPct: 99}}
	ms.mu.Unlock()
	evalOnce(ev)

	if rec.count("alert_triggered") != 1 {
		t.Fatalf("refresh must not re-trigger: %d", rec.count("alert_triggered"))
	}
	events, firing := st.ListEvents(AlertStatusFiring)
	if firing != 1 || len(events) != 1 {
		t.Fatalf("expected exactly one firing event, got firing=%d len=%d", firing, len(events))
	}
	if !strings.Contains(events[0].Detail, "99.0") {
		t.Fatalf("event detail not refreshed: %q", events[0].Detail)
	}
}

func TestEvaluatorStaleSampleDoesNotFire(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st := newTestEvaluator(t, base)
	defer func() { _ = ev.Close() }()

	ms.addNode(onlineNode("n1"))
	rule := onlyRule(st, AlertTypeCPUHigh)
	rule.DurationSec = 60
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	// 样本在回看窗口（300s）内但年龄超过 duration（60s）：视为数据过期，不触发。
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() - 100, CPUPct: 95}}
	evalOnce(ev)
	if rec.count("alert_triggered") != 0 {
		t.Fatalf("stale sample must not fire: %d", rec.count("alert_triggered"))
	}
	if _, firing := st.ListEvents(AlertStatusFiring); firing != 0 {
		t.Fatal("stale sample created firing event")
	}
}

func TestEvaluatorOfflineByStaleLastSeen(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st := newTestEvaluator(t, base)
	defer func() { _ = ev.Close() }()

	node := onlineNode("n1")
	node.LastSeen = base.Add(-120 * time.Second) // 状态 online 但心跳过期
	ms.addNode(node)
	rule := onlyRule(st, AlertTypeNodeOffline)
	rule.DurationSec = 60
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	// 首轮开始计时，duration 满后第二轮触发。
	evalOnce(ev)
	if rec.count("alert_triggered") != 0 {
		t.Fatalf("offline alert fired before duration elapsed: %d", rec.count("alert_triggered"))
	}
	ev.nowFn = func() time.Time { return base.Add(70 * time.Second) }
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("stale LastSeen should trigger offline alert: %d", rec.count("alert_triggered"))
	}

	// 心跳恢复 → 自动 resolve。
	ms.mu.Lock()
	ms.nodes[0].LastSeen = base.Add(70 * time.Second)
	ms.nodes[0].Status = graph.StatusOnline
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("fresh LastSeen should resolve offline alert: %d", rec.count("alert_resolved"))
	}
}

func TestEvaluatorTempHighTopologyFallback(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st := newTestEvaluator(t, base)
	defer func() { _ = ev.Close() }()

	ms.addNode(onlineNode("n1"))
	// 无传感器历史，仅拓扑报告含 temp 读数。
	ms.topology["n1"] = &protocol.NodeTopologyReport{
		Sensors: []protocol.SensorReading{{Name: "inlet", Kind: "temp", Value: 92}},
	}
	rule := onlyRule(st, AlertTypeTempHigh)
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	evalOnce(ev)
	events, firing := st.ListEvents(AlertStatusFiring)
	if firing != 1 || len(events) != 1 || !strings.Contains(events[0].Detail, "inlet") {
		t.Fatalf("topology fallback temp alert failed: firing=%d events=%+v", firing, events)
	}

	// 温度恢复正常（拓扑读数回落）→ resolve。
	ms.topology["n1"].Sensors[0].Value = 40
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("temp recovery should resolve: %d", rec.count("alert_resolved"))
	}
}

func TestEvaluatorHardwareRulesGuardedByOnline(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st := newTestEvaluator(t, base)
	defer func() { _ = ev.Close() }()

	offline := onlineNode("n1")
	offline.Status = graph.StatusOffline
	ms.addNode(offline)
	rule := onlyRule(st, AlertTypeSMARTBadSector)
	rule.Enabled = true
	rule.Threshold = 1
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	// 预置一份必然超阈的硬件采样；节点离线时守卫必须拦截。
	ev.mu.Lock()
	if ev.hardware == nil {
		ev.hardware = make(map[string]hardwareAlertSample)
	}
	ev.hardware["n1"] = hwSampleFixture(base.Unix())
	ev.mu.Unlock()

	evalOnce(ev)
	if rec.count("alert_triggered") != 0 {
		t.Fatalf("offline node must skip hardware rules: %d", rec.count("alert_triggered"))
	}

	// 节点上线后同一采样应触发。
	ms.mu.Lock()
	ms.nodes[0].Status = graph.StatusOnline
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("online node should evaluate hardware rule: %d", rec.count("alert_triggered"))
	}
}

func TestCheckRuleUnknownTypeIsNoop(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, _, _, _ := newTestEvaluator(t, base)
	defer func() { _ = ev.Close() }()

	res := ev.checkRule(AlertRule{Type: "weird_type"}, onlineNode("n1"), base.Unix())
	if res.dataOK || res.breach || res.recoverWithoutData {
		t.Fatalf("unknown rule type must be a no-op: %+v", res)
	}
}

func TestEvaluatorSetIntervalAndLifecycle(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, _, _, _ := newTestEvaluator(t, base)
	ev.hardwareExecutor = func() CommandExecutor { return hwNoopExecutor{} }

	// 默认规则未启用硬件类型：pollHardware 提前返回，无副作用。
	ev.Start(0) // interval<=0 → 默认间隔
	ev.SetInterval(3 * time.Second)
	ev.SetInterval(time.Second) // <2s 应被忽略
	time.Sleep(50 * time.Millisecond)
	ev.Stop()
	// 重复 Stop / Close 安全（startOnce/stopOnce 幂等）。
	ev.Stop()
	if err := ev.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// alerts 为 nil 时 Close 直接返回 nil，runTick 静默。
	ev2 := newAlertEvaluator(nil, nil, nil, nil)
	if err := ev2.Close(); err != nil {
		t.Fatalf("Close without alert store: %v", err)
	}
	ev2.runTick()

	// RemoveNodeState 同时清理 hardware 采样缓存。
	ev3, ms3, _, _ := newTestEvaluator(t, base)
	defer func() { _ = ev3.Close() }()
	ms3.addNode(onlineNode("n1"))
	ev3.mu.Lock()
	if ev3.hardware == nil {
		ev3.hardware = make(map[string]hardwareAlertSample)
	}
	ev3.hardware["n1"] = hardwareAlertSample{collected: base.Unix()}
	ev3.mu.Unlock()
	ev3.RemoveNodeState("n1")
	ev3.mu.Lock()
	_, hwOK := ev3.hardware["n1"]
	_, stOK := ev3.state["n1"]
	ev3.mu.Unlock()
	if hwOK || stOK {
		t.Fatal("RemoveNodeState must clear state and hardware cache")
	}
}
