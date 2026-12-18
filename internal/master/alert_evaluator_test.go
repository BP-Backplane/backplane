package master

// AlertEvaluator 测试：mock Store（内嵌 Store 接口只覆写所需方法）+ 时间注入，
// 覆盖 7 规则触发、duration 延迟触发、自动恢复广播、cooldown 抑制、
// Enabled=false 不触发、RemoveNodeState 清理、Close 后 tick 停止、-race 并发。

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// ---------- mock 基础设施 ----------

// mockStore 内嵌 Store 接口（未覆写方法 panic 兜底），只实现评估器读取的路径。
type mockStore struct {
	Store
	mu       sync.Mutex
	nodes    []NodeRecord
	metrics  map[string][]HostMetricSample
	sensors  map[string][]SensorSnapshot
	klogs    map[string][]protocol.DmesgEntry
	topology map[string]*protocol.NodeTopologyReport
}

func newMockStore() *mockStore {
	return &mockStore{
		metrics:  make(map[string][]HostMetricSample),
		sensors:  make(map[string][]SensorSnapshot),
		klogs:    make(map[string][]protocol.DmesgEntry),
		topology: make(map[string]*protocol.NodeTopologyReport),
	}
}

func (m *mockStore) ListNodes() []NodeRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nodes
}

func (m *mockStore) GetNodeMetricsHistory(nodeID string, sinceTS int64) []HostMetricSample {
	m.mu.Lock()
	defer m.mu.Unlock()
	// 与真实 FileStore 一致：sinceTS 同时作用于存储集合（只返回窗口内样本），
	// 避免测试中「旧超阈样本滞留在窗口内」与真实行为不一致。
	var out []HostMetricSample
	for _, s := range m.metrics[nodeID] {
		if s.TS > sinceTS {
			out = append(out, s)
		}
	}
	return out
}

func (m *mockStore) GetSensorHistory(nodeID string) []SensorSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sensors[nodeID]
}

func (m *mockStore) GetNodeKernelLogs(nodeID string) []protocol.DmesgEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.klogs[nodeID]
}

func (m *mockStore) GetTopologyReport(nodeID string) (*protocol.NodeTopologyReport, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rep, ok := m.topology[nodeID]
	if !ok {
		return nil, false
	}
	cp := *rep
	return &cp, true
}

func (m *mockStore) addNode(rec NodeRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nodes = append(m.nodes, rec)
}

// recorder：实现 AlertEventPublisher + WebhookAlertDispatcher，记录广播与投递。
type recorder struct {
	mu        sync.Mutex
	published []struct {
		typ    string
		nodeID string
		event  AlertEvent
	}
	dispatched []AlertEvent
	// dispatchOK 控制 DispatchAlert 返回值（默认 true=投递凭据已持久化）；
	// P1-05 持久化失败回归测试注入 false 模拟 Ensure 落盘失败。
	dispatchOK bool
	// dispatchOKSet 未显式设置 dispatchOK 时默认 true。
	dispatchOKSet bool
}

func (r *recorder) Publish(evtType, nodeID string, payload any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ev, _ := payload.(AlertEvent)
	r.published = append(r.published, struct {
		typ    string
		nodeID string
		event  AlertEvent
	}{evtType, nodeID, ev})
}

func (r *recorder) DispatchAlert(ev AlertEvent) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dispatched = append(r.dispatched, ev)
	if !r.dispatchOKSet {
		return true // 默认投递凭据已持久化：补投递待办可消费
	}
	return r.dispatchOK
}

func (r *recorder) count(typ string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, p := range r.published {
		if p.typ == typ {
			n++
		}
	}
	return n
}

func (r *recorder) dispatchedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.dispatched)
}

// ---------- 测试脚手架 ----------

// newTestEvaluator 构造评估器 + 固定 now + 纯内存 AlertStore（默认规则）。
func newTestEvaluator(t *testing.T, now time.Time) (*AlertEvaluator, *mockStore, *recorder, *AlertStore) {
	t.Helper()
	ms := newMockStore()
	rec := &recorder{}
	st, err := newAlertStore("")
	if err != nil {
		t.Fatal(err)
	}
	ev := newAlertEvaluator(ms, st, rec, rec)
	ev.nowFn = func() time.Time { return now }
	return ev, ms, rec, st
}

// evalOnce 手动跑一轮 tick（不起后台 goroutine）。
func evalOnce(ev *AlertEvaluator) { ev.runTick() }

// onlyRule 把默认 7 规则裁成仅剩目标规则（便于隔离断言）。
func onlyRule(st *AlertStore, typ string) AlertRule {
	for _, r := range st.ListRules() {
		if r.Type == typ {
			return r
		}
	}
	panic("rule type not found: " + typ)
}

func onlineNode(id string) NodeRecord {
	return NodeRecord{
		ID: id, Status: graph.StatusOnline,
		Host:     protocol.HostSummary{Hostname: "host-" + id},
		LastSeen: time.Unix(1700000000, 0),
	}
}

// ---------- 1. 7 规则各至少一例触发 ----------

func TestEvaluatorAllRulesFire(t *testing.T) {
	now := time.Unix(1700000000, 0)
	ev, ms, rec, st := newTestEvaluator(t, now)
	defer func() { _ = ev.Close() }()

	// 节点 n1 在线：cpu/mem/temp/raid/kernel/disk 全部超阈。
	ms.addNode(onlineNode("n1"))
	ms.metrics["n1"] = []HostMetricSample{{TS: now.Unix() - 5, CPUPct: 95, MemUsedPct: 93, DiskIOPS: 98}}
	ms.sensors["n1"] = []SensorSnapshot{{TimestampUnix: now.Unix(), Temps: []SensorPoint{{Name: "cpu", Value: 90}}}}
	ms.topology["n1"] = &protocol.NodeTopologyReport{
		// 真实 mdadm fixture（照抄 internal/topology/raid_test.go）：
		// State 为 `mdadm --detail` 原样整串 "clean, degraded, recovering"。
		RAIDArrays:   []protocol.RAIDArray{{Device: "/dev/md0", State: "clean, degraded, recovering", TotalDisks: 6, ActiveDisks: 5, FailedDisks: 0, SpareDisks: 1}},
		KernelAlerts: []string{"MCE: machine check exception"},
	}
	ms.klogs["n1"] = []protocol.DmesgEntry{{Level: "err", Message: "nvme timeout"}}

	// 节点 n2 离线：node_offline 触发。
	offline := onlineNode("n2")
	offline.Status = graph.StatusOffline
	ms.addNode(offline)

	// 关小 duration 便于单轮触发（默认规则 cpu/mem 300s）。
	for _, r := range st.ListRules() {
		if r.DurationSec > 0 {
			r.DurationSec = 0
			if _, err := st.UpsertRule(r); err != nil {
				t.Fatal(err)
			}
		}
	}

	evalOnce(ev)

	types := map[string]bool{}
	stEv, _ := st.ListEvents(AlertStatusFiring)
	for _, e := range stEv {
		types[e.RuleType] = true
	}
	for _, typ := range []string{
		AlertTypeNodeOffline, AlertTypeCPUHigh, AlertTypeMemHigh, AlertTypeTempHigh,
		AlertTypeRAIDDegraded, AlertTypeKernelAlert, AlertTypeDiskIOSaturation,
	} {
		if !types[typ] {
			t.Fatalf("规则类型 %s 未触发；已触发: %+v", typ, types)
		}
	}
	if rec.count("alert_triggered") != 7 || rec.dispatchedCount() != 7 {
		t.Fatalf("广播 %d / 投递 %d, 期望各 7", rec.count("alert_triggered"), rec.dispatchedCount())
	}

	// 去重：再跑一轮不新增事件（全部活跃去重刷新）。
	evalOnce(ev)
	stEv, _ = st.ListEvents(AlertStatusFiring)
	if len(stEv) != 7 {
		t.Fatalf("第二轮后事件数 = %d, 期望 7（去重失败）", len(stEv))
	}
}

// ---------- 2. duration_sec 延迟触发 ----------

func TestEvaluatorDurationDelay(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, _ := newTestEvaluator(t, base)
	defer func() { _ = ev.Close() }()

	ms.addNode(onlineNode("n1"))
	rule := onlyRule(ev.alerts, AlertTypeCPUHigh)
	rule.DurationSec = 300
	if _, err := ev.alerts.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	// 注：与真实 FileStore 一致，追加样本时修剪超过回看窗口（300s）的旧样本，
	// 避免旧超阈样本长期滞留为「最新样本」干扰判定。
	appendSample := func(ts time.Time, pct float64) {
		ms.mu.Lock()
		var kept []HostMetricSample
		for _, s := range ms.metrics["n1"] {
			if s.TS > ts.Unix()-alertMetricLookbackSec {
				kept = append(kept, s)
			}
		}
		kept = append(kept, HostMetricSample{TS: ts.Unix(), CPUPct: pct})
		ms.metrics["n1"] = kept
		ms.mu.Unlock()
	}

	// 阶段 1：duration 延迟触发。t0 超阈开始计时 → 100/299s 未满不触发 → 300s 满触发。
	appendSample(base, 95)
	evalOnce(ev) // t0：首次超阈，只开始计时
	if rec.count("alert_triggered") != 0 {
		t.Fatal("duration 未满即触发")
	}

	ev.nowFn = func() time.Time { return base.Add(100 * time.Second) }
	appendSample(base.Add(100*time.Second), 95)
	evalOnce(ev)
	if rec.count("alert_triggered") != 0 {
		t.Fatal("duration 未满（100<300）即触发")
	}

	ev.nowFn = func() time.Time { return base.Add(299 * time.Second) }
	appendSample(base.Add(299*time.Second), 95)
	evalOnce(ev)
	if rec.count("alert_triggered") != 0 {
		t.Fatal("duration 299<300 即触发")
	}

	ev.nowFn = func() time.Time { return base.Add(300 * time.Second) }
	appendSample(base.Add(300*time.Second), 95)
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("duration 满 300s 应触发一次, got %d", rec.count("alert_triggered"))
	}

	// 阶段 2：中途恢复清除计时。清空内存态（含 lastNotifyTS 冷却基准，
	// 否则重新超阈会被 cooldown 而非 duration 抑制）后重验：
	// 1000s 超阈开始计时 → 1100s 恢复清除计时 → 1150s 再超阈但计时仅 50s 不应触发。
	ev.RemoveNodeState("n1")
	ms.mu.Lock()
	ms.metrics["n1"] = nil
	ms.mu.Unlock()
	_ = ev.alerts.DeleteNodeEvents("n1")
	rec.mu.Lock()
	rec.published, rec.dispatched = nil, nil
	rec.mu.Unlock()

	ev.nowFn = func() time.Time { return base.Add(1000 * time.Second) }
	appendSample(base.Add(1000*time.Second), 95)
	evalOnce(ev) // 开始计时

	ev.nowFn = func() time.Time { return base.Add(1100 * time.Second) }
	appendSample(base.Add(1100*time.Second), 10) // 恢复（最新样本正常）
	evalOnce(ev)                                 // 清除计时

	ev.nowFn = func() time.Time { return base.Add(1150 * time.Second) }
	appendSample(base.Add(1150*time.Second), 95) // 再次超阈但计时仅 50s
	evalOnce(ev)
	// 阶段 1 已触发 1 次；阶段 2 不应新增。
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("中途恢复应清除计时（阶段 2 不应新增触发）: triggered=%d, 期望 1（仅阶段 1）", rec.count("alert_triggered"))
	}
}

// ---------- 3. 自动恢复 + 广播 + 投递 ----------

func TestEvaluatorAutoResolve(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st := newTestEvaluator(t, base)
	defer func() { _ = ev.Close() }()

	ms.addNode(onlineNode("n1"))
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() - 5, CPUPct: 95}}
	rule := onlyRule(st, AlertTypeCPUHigh)
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	evalOnce(ev) // 触发
	if rec.count("alert_triggered") != 1 || rec.dispatchedCount() != 1 {
		t.Fatalf("触发广播/投递异常: %d/%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}

	// 指标恢复 → 自动 resolve + 广播 + 投递 resolved 事件。
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 5, CPUPct: 20}}
	ms.mu.Unlock()
	evalOnce(ev)

	if rec.count("alert_resolved") != 1 || rec.dispatchedCount() != 2 {
		t.Fatalf("恢复广播/投递异常: resolved=%d dispatched=%d", rec.count("alert_resolved"), rec.dispatchedCount())
	}
	stEv, firing := st.ListEvents("")
	if firing != 0 || len(stEv) != 1 || stEv[0].Status != AlertStatusResolved {
		t.Fatalf("resolve 后事件状态异常: firing=%d events=%+v", firing, stEv)
	}

	// 数据暂时不可得（无样本）且存在活跃告警：不误 resolve。
	evalOnce2(t, ev, ms, base, rec, st)
}

func evalOnce2(t *testing.T, ev *AlertEvaluator, ms *mockStore, base time.Time, rec *recorder, st *AlertStore) {
	t.Helper()
	// 再触发一次后清空指标数据：活跃事件应保持 firing（数据不可得不 resolve）。
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 105, CPUPct: 95}}
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_triggered") != 2 {
		t.Fatalf("二次触发失败: %d", rec.count("alert_triggered"))
	}
	ms.mu.Lock()
	ms.metrics["n1"] = nil // 数据消失
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("数据不可得不应误 resolve: resolved=%d", rec.count("alert_resolved"))
	}
	if _, firing := st.ListEvents(AlertStatusFiring); firing != 1 {
		t.Fatal("数据不可得时活跃事件应保持 firing")
	}
}

// node_offline 恢复：节点回到 online 即使无其他数据也应 resolve。
func TestEvaluatorOfflineResolveOnOnline(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st := newTestEvaluator(t, base)
	defer func() { _ = ev.Close() }()

	offline := onlineNode("n1")
	offline.Status = graph.StatusOffline
	ms.addNode(offline)
	rule := onlyRule(st, AlertTypeNodeOffline)
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	evalOnce(ev) // 离线触发
	if rec.count("alert_triggered") != 1 {
		t.Fatal("离线未触发")
	}

	// 节点回到 online（无任何指标/拓扑数据）：必须 resolve。
	ms.mu.Lock()
	ms.nodes[0].Status = graph.StatusOnline
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 {
		t.Fatalf("上线后离线告警应 resolve: resolved=%d", rec.count("alert_resolved"))
	}
}

// ---------- 4. cooldown 抑制 ----------

func TestEvaluatorCooldown(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st := newTestEvaluator(t, base)
	defer func() { _ = ev.Close() }()

	ms.addNode(onlineNode("n1"))
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() - 5, CPUPct: 95}}
	rule := onlyRule(st, AlertTypeCPUHigh)
	rule.DurationSec = 0
	rule.CooldownSec = 120
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	evalOnce(ev) // 触发（活跃）
	if rec.count("alert_triggered") != 1 {
		t.Fatal("首次触发失败")
	}

	// 冷却语义：活跃窗口内指标短暂回落再超阈，cooldown 内不重新触发通知。
	t1 := base.Add(60 * time.Second)
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: t1.Unix() - 1, CPUPct: 20}} // 回落
	ms.mu.Unlock()
	evalOnce(ev) // resolve

	t2 := base.Add(90 * time.Second)
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: t2.Unix() - 1, CPUPct: 95}} // 90s 后再超阈 < cooldown 120
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("cooldown 内不应重新触发: triggered=%d", rec.count("alert_triggered"))
	}

	// 冷却期满（t0+150）：允许重新触发。
	t3 := base.Add(150 * time.Second)
	ev.nowFn = func() time.Time { return t3 }
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: t3.Unix() - 1, CPUPct: 95}}
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_triggered") != 2 {
		t.Fatalf("cooldown 期满应重新触发: triggered=%d", rec.count("alert_triggered"))
	}
}

// ---------- 5. Enabled=false 规则不触发 ----------

func TestEvaluatorDisabledRuleSkipped(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, _, st := newTestEvaluator(t, base)
	defer func() { _ = ev.Close() }()

	ms.addNode(onlineNode("n1"))
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() - 5, CPUPct: 99}}
	rule := onlyRule(st, AlertTypeCPUHigh)
	rule.Enabled = false
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	evalOnce(ev)
	if events, _ := st.ListEvents(AlertTypeCPUHigh); len(events) != 0 {
		t.Fatalf("Enabled=false 规则不应触发: %+v", events)
	}
}

// ---------- 6. RemoveNodeState 清理 ----------

func TestEvaluatorRemoveNodeState(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, _, _ := newTestEvaluator(t, base)
	defer func() { _ = ev.Close() }()

	ms.addNode(onlineNode("n1"))
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() - 5, CPUPct: 95}}
	rule := onlyRule(ev.alerts, AlertTypeCPUHigh)
	rule.DurationSec = 120
	if _, err := ev.alerts.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	evalOnce(ev) // 开始计时
	ev.mu.Lock()
	if _, ok := ev.state["n1"]; !ok {
		ev.mu.Unlock()
		t.Fatal("评估态未建立")
	}
	st := ev.state["n1"][rule.ID]
	if st == nil || st.sinceTS == 0 {
		t.Fatal("超阈计时未建立")
	}
	ev.mu.Unlock()

	ev.RemoveNodeState("n1")
	ev.mu.Lock()
	_, ok := ev.state["n1"]
	ev.mu.Unlock()
	if ok {
		t.Fatal("RemoveNodeState 未清理节点评估态")
	}

	// 清理后计时从零开始：立即评估（now 未变）不会立刻触发（sinceTS 重置为当前 now，elapsed=0 < 120）。
	evalOnce(ev)
	events, _ := ev.alerts.ListEvents(AlertTypeCPUHigh)
	if len(events) != 0 {
		t.Fatal("RemoveNodeState 后计时应重置")
	}
}

// ---------- 7. Close 后 tick 停止 ----------

func TestEvaluatorCloseStopsTick(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st := newTestEvaluator(t, base)

	ms.addNode(onlineNode("n1"))
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() - 5, CPUPct: 95}}
	rule := onlyRule(st, AlertTypeCPUHigh)
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	ev.Start(10 * time.Millisecond) // 立即执行一轮 + 10ms 周期
	// 等待至少一轮完成（Start 先同步跑一轮）。
	deadline := time.Now().Add(2 * time.Second)
	for rec.count("alert_triggered") < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if rec.count("alert_triggered") < 1 {
		t.Fatal("Start 后未完成首轮评估")
	}

	// Close：停止 goroutine + 落盘。
	if err := ev.Close(); err != nil {
		t.Fatal(err)
	}
	n := rec.count("alert_triggered")
	// Close 后触发数据变化：不应再产生新广播。
	ms.mu.Lock()
	ms.metrics["n1"] = append(ms.metrics["n1"], HostMetricSample{TS: base.Unix() + 500, CPUPct: 95})
	ms.mu.Unlock()
	time.Sleep(100 * time.Millisecond)
	if rec.count("alert_triggered") != n {
		t.Fatalf("Close 后 tick 仍在运行: %d -> %d", n, rec.count("alert_triggered"))
	}
	// Close 幂等。
	if err := ev.Close(); err != nil {
		t.Fatal(err)
	}
}

// ---------- 8. -race 并发：tick 与 RemoveNodeState/Stop 并发 ----------

func TestEvaluatorConcurrentRace(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, _, st := newTestEvaluator(t, base)

	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("n%d", i)
		ms.addNode(onlineNode(id))
		ms.mu.Lock()
		ms.metrics[id] = []HostMetricSample{{TS: base.Unix() - 5, CPUPct: 95}}
		ms.mu.Unlock()
	}
	_ = st

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ev.Start(5 * time.Millisecond)
	}()
	for i := 0; i < 50; i++ {
		ev.RemoveNodeState(fmt.Sprintf("n%d", i%5))
		evalOnce(ev)
		time.Sleep(time.Millisecond)
	}
	_ = ev.Close()
	wg.Wait()
}

// ---------- 9. 边界：raid 健康/坏态判定对齐采集端真实产出 / kernel 级别过滤 ----------

func TestEvaluatorRaidKernelEdgeCases(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, _, st := newTestEvaluator(t, base)
	defer func() { _ = ev.Close() }()

	// 健康节点（均为采集端真实产出）：mdadm 健康 "clean"；btrfs/lvm-raid 健康 "active"；
	// zfs 健康 "ONLINE"；hwraid(storcli) "Optl"。盘数字段置 0 = 不启用盘数兜底，
	// 隔离验证 State 子串主判定（"active" 与 "inactive" 无子串包含误判）。
	ms.addNode(onlineNode("healthy"))
	ms.topology["healthy"] = &protocol.NodeTopologyReport{
		RAIDArrays: []protocol.RAIDArray{
			{Device: "/dev/md0", Kind: "mdadm", State: "clean"},
			{Device: "btrfs:uuid", Kind: "btrfs", State: "active"},
			{Device: "/dev/vg/lv", Kind: "lvm-raid", State: "active"},
			{Device: "zpool:tank", Kind: "zfs", State: "ONLINE"},
			{Device: "hwraid:c0:0", Kind: "hwraid", State: "Optl"},
		},
	}
	// 坏态节点：mdadm 真实 fixture 整串 + lvm degraded + zfs FAULTED（盘数均健康，
	// 只能靠 State 子串判定——验证 FailedDisks/ActiveDisks 兜底之外的主判定）。
	ms.addNode(onlineNode("bad"))
	ms.topology["bad"] = &protocol.NodeTopologyReport{
		RAIDArrays: []protocol.RAIDArray{
			{Device: "/dev/md0", Kind: "mdadm", State: "clean, degraded, recovering", TotalDisks: 6, ActiveDisks: 5, FailedDisks: 0},
			{Device: "/dev/vg/lv", Kind: "lvm-raid", State: "degraded", TotalDisks: 2, ActiveDisks: 2},
			{Device: "zpool:tank", Kind: "zfs", State: "FAULTED", TotalDisks: 3, ActiveDisks: 3},
		},
	}
	// 盘数兜底节点：State 健康但 ActiveDisks < TotalDisks。
	ms.addNode(onlineNode("diskfall"))
	ms.topology["diskfall"] = &protocol.NodeTopologyReport{
		RAIDArrays: []protocol.RAIDArray{{Device: "/dev/md1", Kind: "mdadm", State: "clean", TotalDisks: 4, ActiveDisks: 3}},
	}
	// kernel 仅 warn 级别 → 不触发。
	ms.klogs["warn"] = []protocol.DmesgEntry{{Level: "WARN", Message: "mild warning"}}
	ms.addNode(onlineNode("warn"))

	for _, r := range st.ListRules() {
		r.DurationSec = 0
		if _, err := st.UpsertRule(r); err != nil {
			t.Fatal(err)
		}
	}
	evalOnce(ev)

	types := map[string]map[string]bool{} // nodeID -> ruleType
	events, _ := st.ListEvents(AlertStatusFiring)
	for _, e := range events {
		if types[e.NodeID] == nil {
			types[e.NodeID] = map[string]bool{}
		}
		types[e.NodeID][e.RuleType] = true
	}
	if types["bad"][AlertTypeRAIDDegraded] != true {
		t.Fatalf("mdadm/lvm/zfs 坏态应触发 raid_degraded: %+v", types)
	}
	if types["diskfall"][AlertTypeRAIDDegraded] != true {
		t.Fatalf("ActiveDisks<TotalDisks 兜底应触发: %+v", types)
	}
	if types["healthy"][AlertTypeRAIDDegraded] {
		t.Fatal("健康阵列（clean/active/ONLINE/Optl）不应触发 raid_degraded")
	}
	if len(types["warn"]) != 0 {
		t.Fatalf("warn 级日志不应触发任何规则: %+v", types["warn"])
	}
}

// TestAlertRaidStateIsBad 坏态子串判定函数直测（含采集端全部真实产出值）。
func TestAlertRaidStateIsBad(t *testing.T) {
	bad := []string{
		"clean, degraded, recovering", // raid_test.go 真实 mdadm fixture
		"clean, degraded",             // raid_test.go 真实 mdadm fixture
		"degraded", "DEGRADED", "Broken", "FAILED", "Offline", "fault", "Faulty", "crashed",
		"inactive",           // lvm-raid 失效（与 "active" 不混淆：子串方向正确）
		"UNAVAIL", "REMOVED", // zfs 坏态
	}
	for _, s := range bad {
		if !alertRaidStateIsBad(s) {
			t.Fatalf("State %q 应判坏态", s)
		}
	}
	healthy := []string{
		"clean", "active", "ACTIVE", "ONLINE", "Optl", "Optimal", "optimal", "ready", "healthy", "onln", "Online",
	}
	for _, s := range healthy {
		if alertRaidStateIsBad(s) {
			t.Fatalf("State %q 应判健康", s)
		}
	}
}

// ---------- 10. 重启前 firing 事件已持久化：activeEvent 重建 ----------

// newRestartEvaluator 构造一次「重启后」评估器：store 已持久化 firing 事件，
// 评估器全新构造（activeEvent 在构造时从 store 重建）。nowFn 注入 now。
func newRestartEvaluator(t *testing.T, ms *mockStore, rec *recorder, st *AlertStore, now time.Time) *AlertEvaluator {
	t.Helper()
	ev := newAlertEvaluator(ms, st, rec, rec)
	ev.nowFn = func() time.Time { return now }
	return ev
}

// TestEvaluatorRestartRehydrateFiringState 模拟重启：先给 store 塞入持久化的
// firing 事件，再全新构造评估器（activeEvent 由构造时从 store 重建）。
// 重启后：
//   - 条件持续超阈：评估器不重复初始触发通知（无广播/投递），事件不变；
//   - 条件恢复：原事件恰好 resolve 一次（广播+投递）；
//   - kernel_alert 健康数据正常恢复；不可得样本沿用不可得语义（保持 firing）。
func TestEvaluatorRestartRehydrateFiringState(t *testing.T) {
	base := time.Unix(1700000000, 0)

	t.Run("持续超阈不重复初始触发", func(t *testing.T) {
		ms := newMockStore()
		rec := &recorder{}
		st, err := newAlertStore("")
		if err != nil {
			t.Fatal(err)
		}
		rule := onlyRule(st, AlertTypeCPUHigh)
		rule.DurationSec = 0
		if _, err := st.UpsertRule(rule); err != nil {
			t.Fatal(err)
		}
		ms.addNode(onlineNode("n1"))
		ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() - 5, CPUPct: 95}}
		// 先持久化一条重启前的 firing 事件（模拟重启时该告警已存在）。
		if _, created, err := st.TriggerEvent(rule, "n1", "host-n1", rule.Name, "CPU 使用率 95.0% ≥ 阈值 90.0%", base.Unix()-30); err != nil || !created {
			t.Fatalf("前置创建失败: created=%v err=%v", created, err)
		}
		ev := newRestartEvaluator(t, ms, rec, st, base)
		defer func() { _ = ev.Close() }()

		evalOnce(ev)
		// 重启后持续超阈不重复广播（纯展示通道不补发）；但发件箱补投递恰好
		// 驱动一次（P1-05：rehydrate 置 needsOutboxReconcile，runTick 消费），
		// 保证崩溃窗口丢失的通知在重启后被恢复投递。
		if rec.count("alert_triggered") != 0 {
			t.Fatalf("重启后持续超阈不应重复初始广播: triggered=%d", rec.count("alert_triggered"))
		}
		if rec.dispatchedCount() != 1 {
			t.Fatalf("重启后应补投递一次（P1-05 崩溃恢复）: dispatched=%d", rec.dispatchedCount())
		}
		if _, firing := st.ListEvents(AlertStatusFiring); firing != 1 {
			t.Fatalf("期望 1 条 firing 事件, got %d", firing)
		}
		// 再跑一轮：待办已消费，不重复补投。
		evalOnce(ev)
		if rec.dispatchedCount() != 1 {
			t.Fatalf("补投递待办应只消费一次: dispatched=%d", rec.dispatchedCount())
		}
	})

	t.Run("恢复后原事件恰好 resolve 一次", func(t *testing.T) {
		ms := newMockStore()
		rec := &recorder{}
		st, err := newAlertStore("")
		if err != nil {
			t.Fatal(err)
		}
		rule := onlyRule(st, AlertTypeCPUHigh)
		rule.DurationSec = 0
		if _, err := st.UpsertRule(rule); err != nil {
			t.Fatal(err)
		}
		ms.addNode(onlineNode("n1"))
		ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() - 5, CPUPct: 95}}
		preEvent, _, err := st.TriggerEvent(rule, "n1", "host-n1", rule.Name, "CPU 使用率 95.0% ≥ 阈值 90.0%", base.Unix()-30)
		if err != nil {
			t.Fatal(err)
		}

		// 条件恢复（最新样本回落）→ 重建后的评估器 resolve 原事件。
		ms.mu.Lock()
		ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 5, CPUPct: 20}}
		ms.mu.Unlock()
		ev := newRestartEvaluator(t, ms, rec, st, base)
		defer func() { _ = ev.Close() }()
		evalOnce(ev)

		if rec.count("alert_resolved") != 1 || rec.dispatchedCount() != 1 {
			t.Fatalf("恢复后原事件应恰好 resolve 一次: resolved=%d dispatched=%d",
				rec.count("alert_resolved"), rec.dispatchedCount())
		}
		if rec.count("alert_triggered") != 0 {
			t.Fatalf("重建后不应有新的触发: triggered=%d", rec.count("alert_triggered"))
		}
		events, firing := st.ListEvents("")
		if firing != 0 || len(events) != 1 || events[0].Status != AlertStatusResolved || events[0].ID != preEvent.ID {
			t.Fatalf("事件状态异常: firing=%d events=%+v (期望 resolved, id=%s)", firing, events, preEvent.ID)
		}
	})

	t.Run("kernel_alert 健康数据正常恢复", func(t *testing.T) {
		ms := newMockStore()
		rec := &recorder{}
		st, err := newAlertStore("")
		if err != nil {
			t.Fatal(err)
		}
		krule := onlyRule(st, AlertTypeKernelAlert)
		krule.DurationSec = 0
		if _, err := st.UpsertRule(krule); err != nil {
			t.Fatal(err)
		}
		ms.addNode(onlineNode("n1"))
		if _, _, err := st.TriggerEvent(krule, "n1", "host-n1", krule.Name, "dmesg 异常: [err] nvme timeout", base.Unix()-30); err != nil {
			t.Fatal(err)
		}
		// 重启后内核日志恢复为仅 warn 级。
		ms.klogs["n1"] = []protocol.DmesgEntry{{Level: "warn", Message: "mild"}}
		ev := newRestartEvaluator(t, ms, rec, st, base)
		defer func() { _ = ev.Close() }()
		evalOnce(ev)

		if rec.count("alert_resolved") != 1 || rec.dispatchedCount() != 1 {
			t.Fatalf("kernel_alert 健康后应恢复: resolved=%d dispatched=%d",
				rec.count("alert_resolved"), rec.dispatchedCount())
		}
		if _, firing := st.ListEvents(AlertStatusFiring); firing != 0 {
			t.Fatal("kernel_alert 恢复后不应有 firing")
		}
	})

	t.Run("kernel_alert 不可得样本保持 firing", func(t *testing.T) {
		ms := newMockStore()
		rec := &recorder{}
		st, err := newAlertStore("")
		if err != nil {
			t.Fatal(err)
		}
		krule := onlyRule(st, AlertTypeKernelAlert)
		krule.DurationSec = 0
		if _, err := st.UpsertRule(krule); err != nil {
			t.Fatal(err)
		}
		ms.addNode(onlineNode("n1"))
		if _, _, err := st.TriggerEvent(krule, "n1", "host-n1", krule.Name, "dmesg 异常", base.Unix()-30); err != nil {
			t.Fatal(err)
		}
		// 重启后无日志无拓扑：不可得，活跃事件保持 firing。
		ev := newRestartEvaluator(t, ms, rec, st, base)
		defer func() { _ = ev.Close() }()
		evalOnce(ev)

		if rec.count("alert_resolved") != 0 {
			t.Fatal("kernel_alert 不可得不应 resolve")
		}
		if _, firing := st.ListEvents(AlertStatusFiring); firing != 1 {
			t.Fatalf("不可得时活跃事件应保持 firing, got %d", firing)
		}
	})
}

// TestEvaluatorFireRuleLockedRespectsDedup fireRuleLocked 使用 store 返回的
// created 布尔值判定是否广播初始触发通知；去重路径（created=false）仍会
// DispatchAlert 补建发件箱投递记录（P1-07 崩溃自愈：事件已落盘但发件箱记录
// 缺失时，Ensure 幂等补建 + ClaimDue 认领去重，不产生重复投递）。
func TestEvaluatorFireRuleLockedRespectsDedup(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st := newTestEvaluator(t, base)
	defer func() { _ = ev.Close() }()
	ms.addNode(onlineNode("n1"))
	rule := onlyRule(st, AlertTypeCPUHigh)
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	// 先创建一条已存在的 firing 事件，使后续 TriggerEvent 走去重路径（created=false）。
	if _, created, err := ev.alerts.TriggerEvent(rule, "n1", "host-n1", rule.Name, "old", base.Unix()-10); err != nil || !created {
		t.Fatalf("前置创建失败: created=%v err=%v", created, err)
	}
	st2 := &alertRuleState{}
	ev.mu.Lock()
	ev.fireRuleLocked(rule, ms.ListNodes()[0], "host-n1", alertCheckResult{dataOK: true, breach: true, detail: "old"}, st2, base.Unix())
	ev.mu.Unlock()
	if rec.count("alert_triggered") != 0 {
		t.Fatalf("去重命中时不应广播: triggered=%d", rec.count("alert_triggered"))
	}
	// 去重路径补建发件箱记录（无 webhook 目标时 dispatched 计 1 但无实际投递）。
	if rec.dispatchedCount() != 1 {
		t.Fatalf("去重命中应补建投递记录: dispatched=%d", rec.dispatchedCount())
	}
	if !st2.activeEvent {
		t.Fatal("去重命中时也应标记活跃，便于后续恢复")
	}
}

// TestEvaluatorAckDuringOngoingBreach 校验评估器侧 ACK 生命周期闭环：
// 活跃 breach 内手动 ack 后，评估器重评且 Detail 变化不会重新创建 firing 事件
// （不重复广播 alert_triggered），事件保持 acked；条件恢复时该 acked 事件
// 恰好 resolve 一次（广播 + 投递）。
func TestEvaluatorAckDuringOngoingOngoing(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, rec, st := newTestEvaluator(t, base)
	defer func() { _ = ev.Close() }()

	ms.addNode(onlineNode("n1"))
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() - 5, CPUPct: 95}}
	rule := onlyRule(st, AlertTypeCPUHigh)
	rule.DurationSec = 0
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	// 触发（活跃，firing）。
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 || rec.dispatchedCount() != 1 {
		t.Fatalf("触发广播/投递异常: %d/%d", rec.count("alert_triggered"), rec.dispatchedCount())
	}
	firingEvents, _ := st.ListEvents(AlertStatusFiring)
	if len(firingEvents) != 1 {
		t.Fatalf("触发后 firing 数 = %d, 期望 1", len(firingEvents))
	}
	evt := firingEvents[0]

	// 手动 ack。
	if err := st.AckEvent(evt.ID); err != nil {
		t.Fatal(err)
	}

	// 同一活跃 breach 内评估器重评且 Detail 变化：不重新创建 firing 事件，不重复广播。
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 5, CPUPct: 97}}
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_triggered") != 1 {
		t.Fatalf("活跃 breach 内 Detail 变化不应重复广播 alert_triggered: triggered=%d", rec.count("alert_triggered"))
	}
	afterEvents, _ := st.ListEvents("")
	if len(afterEvents) != 1 || afterEvents[0].Status != AlertStatusAcked || afterEvents[0].ID != evt.ID {
		t.Fatalf("Detail 变化后事件未保持 acked: %+v", afterEvents)
	}

	// 条件恢复：该 acked 事件恰好 resolve 一次（广播 + 投递）。
	ms.mu.Lock()
	ms.metrics["n1"] = []HostMetricSample{{TS: base.Unix() + 10, CPUPct: 20}}
	ms.mu.Unlock()
	evalOnce(ev)
	if rec.count("alert_resolved") != 1 || rec.dispatchedCount() != 2 {
		t.Fatalf("恢复广播/投递异常: resolved=%d dispatched=%d", rec.count("alert_resolved"), rec.dispatchedCount())
	}
	finalEvents, _ := st.ListEvents("")
	if len(finalEvents) != 1 || finalEvents[0].Status != AlertStatusResolved || finalEvents[0].ID != evt.ID {
		t.Fatalf("恢复后事件状态异常: %+v", finalEvents)
	}
}
