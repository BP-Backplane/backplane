package master

// 硬件告警采集与判定的补充单测：isHardwareAlertRule、runHardwareAlertCommand
// 各失败形态、pollHardware 节点筛选与采样落缓存、checkHardwareAlert 边界。

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/topology"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// mockStore.GetNode 供 pollHardware 存在性校验使用（定义在此避免改动既有测试文件）。
func (m *mockStore) GetNode(id string) (*NodeRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.nodes {
		if m.nodes[i].ID == id {
			rec := m.nodes[i]
			return &rec, true
		}
	}
	return nil, false
}

func TestIsHardwareAlertRule(t *testing.T) {
	for _, typ := range []string{AlertTypeSMARTBadSector, AlertTypeDiskTempHigh, AlertTypeKernelMCE, AlertTypeKernelPCIEAER} {
		if !isHardwareAlertRule(typ) {
			t.Errorf("isHardwareAlertRule(%s) = false, want true", typ)
		}
	}
	for _, typ := range []string{AlertTypeNodeOffline, AlertTypeCPUHigh, AlertTypeMemHigh, AlertTypeTempHigh, AlertTypeRAIDDegraded, AlertTypeKernelAlert, AlertTypeDiskIOSaturation, ""} {
		if isHardwareAlertRule(typ) {
			t.Errorf("isHardwareAlertRule(%s) = true, want false", typ)
		}
	}
}

// hwFakeExecutor 按 action 返回预置响应，支持注入错误与 nil 响应。
type hwFakeExecutor struct {
	sessions map[string]bool
	resp     func(action string) (*protocol.CommandResponse, error)
}

func (e *hwFakeExecutor) ExecuteCommand(_ context.Context, _ string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	return e.resp(req.Action)
}
func (e *hwFakeExecutor) HasSession(id string) bool { return e.sessions[id] }
func (e *hwFakeExecutor) ActiveCount() int          { return len(e.sessions) }

func TestRunHardwareAlertCommandShapes(t *testing.T) {
	ctx := context.Background()
	diskReport := topology.DiskManagementReport{PhysicalDisks: []topology.PhysicalDiskDetail{{Device: "/dev/sda", TempC: 55}}}

	cases := []struct {
		name    string
		resp    *protocol.CommandResponse
		err     error
		wantOK  bool
		wantDis int
	}{
		{"success", &protocol.CommandResponse{OK: true, Data: map[string]any{"disk_management": diskReport}}, nil, true, 1},
		{"transport error", nil, errors.New("boom"), false, 0},
		{"nil response", nil, nil, false, 0},
		{"not ok", &protocol.CommandResponse{OK: false, Error: "denied"}, nil, false, 0},
		{"unmarshal mismatch", &protocol.CommandResponse{OK: true, Data: map[string]any{"disk_management": "not-an-object"}}, nil, false, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			exec := &hwFakeExecutor{resp: func(string) (*protocol.CommandResponse, error) { return c.resp, c.err }}
			var got struct {
				Report topology.DiskManagementReport `json:"disk_management"`
			}
			ok := runHardwareAlertCommand(ctx, exec, "n1", "disk_smart", nil, &got)
			if ok != c.wantOK {
				t.Fatalf("runHardwareAlertCommand ok = %v, want %v", ok, c.wantOK)
			}
			if c.wantOK && len(got.Report.PhysicalDisks) != c.wantDis {
				t.Fatalf("unexpected disks: %+v", got.Report.PhysicalDisks)
			}
		})
	}
}

func TestPollHardwareSelectsOnlineLinuxNodes(t *testing.T) {
	base := time.Unix(1700000000, 0)
	ev, ms, _, st := newTestEvaluator(t, base)
	defer func() { _ = ev.Close() }()

	linux := onlineNode("n1")
	linux.Host.OS = "linux"
	ms.addNode(linux)
	windows := onlineNode("n2")
	windows.Host.OS = "windows"
	ms.addNode(windows)
	offline := onlineNode("n3")
	offline.Status = graph.StatusOffline
	offline.Host.OS = "linux"
	ms.addNode(offline)
	noSession := onlineNode("n4")
	noSession.Host.OS = "linux"
	ms.addNode(noSession)

	// 启用 SMART 与 MCE 规则以驱动 wantDisks/wantLogs。
	smart := onlyRule(st, AlertTypeSMARTBadSector)
	smart.Enabled = true
	if _, err := st.UpsertRule(smart); err != nil {
		t.Fatal(err)
	}
	mce := onlyRule(st, AlertTypeKernelMCE)
	mce.Enabled = true
	if _, err := st.UpsertRule(mce); err != nil {
		t.Fatal(err)
	}

	exec := &hwFakeExecutor{
		sessions: map[string]bool{"n1": true, "n2": true, "n4": false},
		resp: func(action string) (*protocol.CommandResponse, error) {
			switch action {
			case "disk_smart":
				return &protocol.CommandResponse{OK: true, Data: map[string]any{
					"disk_management": topology.DiskManagementReport{
						PhysicalDisks: []topology.PhysicalDiskDetail{{Device: "/dev/sda", TempC: 40}},
					},
				}}, nil
			case "dmesg_logs":
				return &protocol.CommandResponse{OK: true, Data: map[string]any{
					"entries": []protocol.DmesgEntry{{Level: "err", Message: "mce: [Hardware Error]: Machine check events logged"}},
				}}, nil
			}
			return nil, errors.New("unexpected action " + action)
		},
	}
	ev.hardwareExecutor = func() CommandExecutor { return exec }

	ev.pollHardware(context.Background())

	ev.mu.Lock()
	defer ev.mu.Unlock()
	if _, ok := ev.hardware["n1"]; !ok {
		t.Fatal("online linux node with session must be sampled")
	}
	for _, skipped := range []string{"n2", "n3", "n4"} {
		if _, ok := ev.hardware[skipped]; ok {
			t.Fatalf("node %s must not be sampled", skipped)
		}
	}
	sample := ev.hardware["n1"]
	if sample.collected != base.Unix() || len(sample.disks) != 1 || !sample.logsOK || len(sample.logs) != 1 {
		t.Fatalf("unexpected sample: %+v", sample)
	}

	// executor 为 nil 时 pollHardware 直接返回（不 panic）。
	ev.hardware = nil
	ev.hardwareExecutor = func() CommandExecutor { return nil }
	ev.pollHardware(context.Background())
	if ev.hardware != nil {
		t.Fatal("nil executor must not populate hardware cache")
	}
}

func TestCheckHardwareAlertEdges(t *testing.T) {
	now := int64(1000)

	// TempC=0 的盘不产生温度数据（dataOK=false）。
	zeroTemp := hardwareAlertSample{collected: now, disks: []topology.PhysicalDiskDetail{{Device: "/dev/sda", TempC: 0}}}
	if got := checkHardwareAlert(AlertRule{Type: AlertTypeDiskTempHigh, Threshold: 50}, zeroTemp, now); got.dataOK {
		t.Fatalf("zero-temp disk should not mark dataOK: %+v", got)
	}

	// SMART 阈值下限 1：RawValue=0 不触发；RawValue=1 在 Threshold=0 时按 max(1,t)=1 触发。
	zeroRaw := hardwareAlertSample{collected: now, disks: []topology.PhysicalDiskDetail{{
		Device: "/dev/sda", Attributes: []topology.SMARTAttribute{{ID: "5", RawValue: 0}},
	}}}
	if got := checkHardwareAlert(AlertRule{Type: AlertTypeSMARTBadSector}, zeroRaw, now); !got.dataOK || got.breach {
		t.Fatalf("zero raw value should be dataOK without breach: %+v", got)
	}
	oneRaw := hardwareAlertSample{collected: now, disks: []topology.PhysicalDiskDetail{{
		Device: "/dev/sda", Attributes: []topology.SMARTAttribute{{ID: "197", Label: "Pending", RawValue: 1}},
	}}}
	if got := checkHardwareAlert(AlertRule{Type: AlertTypeSMARTBadSector}, oneRaw, now); !got.breach {
		t.Fatalf("threshold floor of 1 must apply: %+v", got)
	}

	// 非监控属性 ID 忽略（无数据）。
	otherAttr := hardwareAlertSample{collected: now, disks: []topology.PhysicalDiskDetail{{
		Device: "/dev/sda", Attributes: []topology.SMARTAttribute{{ID: "123", RawValue: 999}},
	}}}
	if got := checkHardwareAlert(AlertRule{Type: AlertTypeSMARTBadSector}, otherAttr, now); got.dataOK {
		t.Fatalf("non-monitored attribute must be ignored: %+v", got)
	}

	// 内核日志：logsOK=false 且无匹配 → dataOK=false。
	noLogs := hardwareAlertSample{collected: now}
	if got := checkHardwareAlert(AlertRule{Type: AlertTypeKernelMCE}, noLogs, now); got.dataOK {
		t.Fatalf("missing log data must not mark dataOK: %+v", got)
	}

	// 过期采样（>3 个轮询周期）一律视为无数据。
	stale := hwSampleFixture(100)
	if got := checkHardwareAlert(AlertRule{Type: AlertTypeSMARTBadSector}, stale, 100+3*60+1); got.dataOK {
		t.Fatalf("stale sample must be rejected: %+v", got)
	}
}

func TestMatchesHardwareKernelAlertTable(t *testing.T) {
	cases := []struct {
		ruleType string
		message  string
		want     bool
	}{
		{AlertTypeKernelMCE, "MCE: Machine Check Exception at CPU 3", true},
		{AlertTypeKernelMCE, "[Hardware Error]: Machine check events logged", true},
		{AlertTypeKernelMCE, "mce: [Hardware Error]: CPU 0: Machine Check: 0", true},
		{AlertTypeKernelMCE, "just a normal boot message", false},
		{AlertTypeKernelMCE, "pcie bus error: corrected", false}, // AER 消息不匹配 MCE 规则
		{AlertTypeKernelPCIEAER, "pcieport 0000:00:1c.0: PCIe Bus Error: severity=Corrected", true},
		{AlertTypeKernelPCIEAER, "AER: Uncorrected (Non-Fatal) error received", true},
		{AlertTypeKernelPCIEAER, "AER: Multiple Corrected error received", true},
		{AlertTypeKernelPCIEAER, "ghes_edac: AER: fatal error", true},
		{AlertTypeKernelPCIEAER, "pcieport: AER: Error reporting enabled", false},
		{AlertTypeKernelPCIEAER, "nothing relevant here", false},
	}
	for _, c := range cases {
		if got := matchesHardwareKernelAlert(c.ruleType, c.message); got != c.want {
			t.Errorf("matchesHardwareKernelAlert(%s, %q) = %v, want %v", c.ruleType, c.message, got, c.want)
		}
	}
}

// 确保 JSON 编解码路径与真实 Agent 响应结构一致（防协议漂移）。
func TestHardwareAlertCommandJSONRoundTrip(t *testing.T) {
	raw := json.RawMessage(`{"ok":true,"data":{"entries":[{"level":"err","message":"mce: [Hardware Error]: Machine check events logged"}]}}`)
	var resp protocol.CommandResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	var entries []protocol.DmesgEntry
	if err := json.Unmarshal(mustMarshal(t, resp.Data["entries"]), &entries); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || !matchesHardwareKernelAlert(AlertTypeKernelMCE, entries[0].Message) {
		t.Fatalf("round-trip entries mismatch: %+v", entries)
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
