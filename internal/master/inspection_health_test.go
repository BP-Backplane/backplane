package master

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// runHealthInspection POSTs /api/v1/inspections and decodes all NDJSON rows.
func runHealthInspection(t *testing.T, server *Server, body string) []nodeOperationResult {
	t.Helper()
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/inspections", strings.NewReader(body)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status %d: %s", recorder.Code, recorder.Body.String())
	}
	decoder := json.NewDecoder(recorder.Body)
	var header struct{ Total int }
	if err := decoder.Decode(&header); err != nil || header.Total == 0 {
		t.Fatalf("bad header: %+v %v", header, err)
	}
	results := make([]nodeOperationResult, 0, header.Total)
	for range header.Total {
		var row nodeOperationResult
		if err := decoder.Decode(&row); err != nil {
			t.Fatal(err)
		}
		results = append(results, row)
	}
	return results
}

func coverageOf(t *testing.T, row nodeOperationResult, category string) inspectionHealthCoverage {
	t.Helper()
	for _, cov := range row.Health {
		if cov.Category == category {
			return cov
		}
	}
	t.Fatalf("node %s missing coverage for %q: %+v", row.NodeID, category, row.Health)
	return inspectionHealthCoverage{}
}

func rowByID(t *testing.T, rows []nodeOperationResult, id string) nodeOperationResult {
	t.Helper()
	for _, row := range rows {
		if row.NodeID == id {
			return row
		}
	}
	t.Fatalf("node %s missing from results", id)
	return nodeOperationResult{}
}

func saveHealthNode(t *testing.T, server *Server, node NodeRecord) {
	t.Helper()
	if err := server.store.SaveNode(&node); err != nil {
		t.Fatal(err)
	}
}

// TestInspectionHealthRaidCoverage 覆盖 raid 类别四种状态。
func TestInspectionHealthRaidCoverage(t *testing.T) {
	server, _ := alertTestServer(t)
	server.executor = inspectionExecutor{calls: make(chan string, 16)}
	nodes := []NodeRecord{
		{ID: "goodraid", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}, Meta: NodeMeta{Group: "prod"}},
		{ID: "badraid", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h2"}, Meta: NodeMeta{Group: "prod"}},
		{ID: "noraid", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h3"}, Meta: NodeMeta{Group: "prod"}},
		{ID: "noreport", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h4"}, Meta: NodeMeta{Group: "prod"}},
	}
	for _, n := range nodes {
		saveHealthNode(t, server, n)
	}
	if err := server.store.SaveTopologyReport("goodraid", protocol.NodeTopologyReport{
		RAIDArrays: []protocol.RAIDArray{{Device: "/dev/md0", Kind: "mdadm", State: "clean", TotalDisks: 4, ActiveDisks: 4}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := server.store.SaveTopologyReport("badraid", protocol.NodeTopologyReport{
		RAIDArrays: []protocol.RAIDArray{{Device: "/dev/md0", Kind: "mdadm", State: "clean, degraded", TotalDisks: 4, ActiveDisks: 3}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := server.store.SaveTopologyReport("noraid", protocol.NodeTopologyReport{}); err != nil {
		t.Fatal(err)
	}
	rows := runHealthInspection(t, server, `{"group":"prod","checks":["raid"]}`)
	if got := coverageOf(t, rowByID(t, rows, "goodraid"), "raid").State; got != inspectionHealthHealthy {
		t.Errorf("goodraid: %q", got)
	}
	bad := coverageOf(t, rowByID(t, rows, "badraid"), "raid")
	if bad.State != inspectionHealthDegraded || !strings.Contains(bad.Detail, "/dev/md0") {
		t.Errorf("badraid: %+v", bad)
	}
	if got := coverageOf(t, rowByID(t, rows, "noraid"), "raid").State; got != inspectionHealthUnsupported {
		t.Errorf("noraid: %q", got)
	}
	un := coverageOf(t, rowByID(t, rows, "noreport"), "raid")
	if un.State != inspectionHealthUnavailable {
		t.Errorf("noreport: %+v", un)
	}
	// degraded 覆盖产生 warning finding 并抬升节点 severity。
	badRow := rowByID(t, rows, "badraid")
	if badRow.Severity != "warning" {
		t.Errorf("badraid severity: %q", badRow.Severity)
	}
	var found bool
	for _, f := range badRow.Findings {
		if f.Check == "raid" && f.Severity == "warning" {
			found = true
		}
	}
	if !found {
		t.Errorf("badraid missing raid warning finding: %+v", badRow.Findings)
	}
}

// TestInspectionHealthNetworkCoverage 覆盖 network 类别四种状态。
func TestInspectionHealthNetworkCoverage(t *testing.T) {
	server, _ := alertTestServer(t)
	server.executor = inspectionExecutor{calls: make(chan string, 16)}
	for _, n := range []NodeRecord{
		{ID: "nicdown", Status: graph.StatusOnline, Meta: NodeMeta{Group: "prod"}},
		{ID: "allup", Status: graph.StatusOnline, Meta: NodeMeta{Group: "prod"}},
		{ID: "nonic", Status: graph.StatusOnline, Meta: NodeMeta{Group: "prod"}},
		{ID: "noreport", Status: graph.StatusOnline, Meta: NodeMeta{Group: "prod"}},
	} {
		saveHealthNode(t, server, n)
	}
	nicReport := func(states ...graph.NodeStatus) protocol.NodeTopologyReport {
		var nodes []graph.Node
		for i, st := range states {
			nodes = append(nodes, graph.Node{ID: "nic", Kind: graph.KindNIC, Name: "eth" + string(rune('0'+i)), Status: st,
				Metadata: map[string]any{"oper_state": map[bool]string{true: "up", false: "down"}[st == graph.StatusOnline]}})
		}
		return protocol.NodeTopologyReport{Graph: graph.TopologyGraph{Nodes: nodes}}
	}
	_ = server.store.SaveTopologyReport("nicdown", nicReport(graph.StatusOnline, graph.StatusOffline))
	_ = server.store.SaveTopologyReport("allup", nicReport(graph.StatusOnline))
	_ = server.store.SaveTopologyReport("nonic", protocol.NodeTopologyReport{})
	rows := runHealthInspection(t, server, `{"group":"prod","checks":["network"]}`)
	if got := coverageOf(t, rowByID(t, rows, "nicdown"), "network"); got.State != inspectionHealthDegraded || !strings.Contains(got.Detail, "eth1") {
		t.Errorf("nicdown: %+v", got)
	}
	if got := coverageOf(t, rowByID(t, rows, "allup"), "network").State; got != inspectionHealthHealthy {
		t.Errorf("allup: %q", got)
	}
	if got := coverageOf(t, rowByID(t, rows, "nonic"), "network").State; got != inspectionHealthUnsupported {
		t.Errorf("nonic: %q", got)
	}
	if got := coverageOf(t, rowByID(t, rows, "noreport"), "network").State; got != inspectionHealthUnavailable {
		t.Errorf("noreport: %q", got)
	}
}

// TestInspectionHealthFirmwareCoverage 覆盖 firmware 类别（版本缺失/基线漂移/健康）。
func TestInspectionHealthFirmwareCoverage(t *testing.T) {
	server, _ := alertTestServer(t)
	server.executor = inspectionExecutor{calls: make(chan string, 16)}
	saveHealthNode(t, server, NodeRecord{ID: "fwok", Status: graph.StatusOnline,
		Host: protocol.HostSummary{Hostname: "h1", DMI: protocol.DMIInfo{SysVendor: "Acme", ProductName: "X110", BIOSVersion: "2.0"}, BMC: protocol.BMCInfo{FirmwareVersion: "1.0"}},
		Meta: NodeMeta{Group: "prod"}})
	saveHealthNode(t, server, NodeRecord{ID: "fwunknown", Status: graph.StatusOnline,
		Host: protocol.HostSummary{Hostname: "h2", DMI: protocol.DMIInfo{SysVendor: "Acme", ProductName: "X220"}},
		Meta: NodeMeta{Group: "prod"}})
	saveHealthNode(t, server, NodeRecord{ID: "fwdrift", Status: graph.StatusOnline,
		Host: protocol.HostSummary{Hostname: "h3", DMI: protocol.DMIInfo{SysVendor: "Acme", ProductName: "X330", BIOSVersion: "2.0"}, BMC: protocol.BMCInfo{FirmwareVersion: "1.0"}},
		Meta: NodeMeta{Group: "prod"}})
	if err := server.saveVersionBaseline("bios/acme x330", "3.0"); err != nil {
		t.Fatal(err)
	}
	rows := runHealthInspection(t, server, `{"group":"prod","checks":["firmware"]}`)
	if got := coverageOf(t, rowByID(t, rows, "fwok"), "firmware").State; got != inspectionHealthHealthy {
		t.Errorf("fwok: %q", got)
	}
	unk := coverageOf(t, rowByID(t, rows, "fwunknown"), "firmware")
	if unk.State != inspectionHealthDegraded || !strings.Contains(unk.Detail, "版本未知") {
		t.Errorf("fwunknown: %+v", unk)
	}
	drift := coverageOf(t, rowByID(t, rows, "fwdrift"), "firmware")
	if drift.State != inspectionHealthDegraded || !strings.Contains(drift.Detail, "基线漂移") {
		t.Errorf("fwdrift: %+v", drift)
	}
}

// TestInspectionHealthPressureCoverage 覆盖 pressure 类别（PSI 缓存四种状态）。
func TestInspectionHealthPressureCoverage(t *testing.T) {
	server, _ := alertTestServer(t)
	server.executor = inspectionExecutor{calls: make(chan string, 16)}
	for _, n := range []NodeRecord{
		{ID: "pshot", Status: graph.StatusOnline, Meta: NodeMeta{Group: "prod"}},
		{ID: "psok", Status: graph.StatusOnline, Meta: NodeMeta{Group: "prod"}},
		{ID: "psna", Status: graph.StatusOnline, Meta: NodeMeta{Group: "prod"}},
		{ID: "psempty", Status: graph.StatusOnline, Meta: NodeMeta{Group: "prod"}},
	} {
		saveHealthNode(t, server, n)
	}
	server.perfMu.Lock()
	server.perfCache["pshot"] = &protocol.PerfAnalysisReport{Snapshot: &protocol.PerfSnapshot{
		PSI: protocol.PSIStats{Available: true, IOFull: &protocol.PSIMetric{Avg10: 20.0}},
	}}
	server.perfCache["psok"] = &protocol.PerfAnalysisReport{Snapshot: &protocol.PerfSnapshot{
		PSI: protocol.PSIStats{Available: true, CPUSome: &protocol.PSIMetric{Avg10: 0.5}},
	}}
	server.perfCache["psna"] = &protocol.PerfAnalysisReport{Snapshot: &protocol.PerfSnapshot{
		PSI: protocol.PSIStats{Available: false},
	}}
	server.perfMu.Unlock()
	rows := runHealthInspection(t, server, `{"group":"prod","checks":["pressure"]}`)
	hot := coverageOf(t, rowByID(t, rows, "pshot"), "pressure")
	if hot.State != inspectionHealthDegraded || !strings.Contains(hot.Detail, "io_full") {
		t.Errorf("pshot: %+v", hot)
	}
	if got := coverageOf(t, rowByID(t, rows, "psok"), "pressure").State; got != inspectionHealthHealthy {
		t.Errorf("psok: %q", got)
	}
	if got := coverageOf(t, rowByID(t, rows, "psna"), "pressure").State; got != inspectionHealthUnsupported {
		t.Errorf("psna: %q", got)
	}
	if got := coverageOf(t, rowByID(t, rows, "psempty"), "pressure").State; got != inspectionHealthUnavailable {
		t.Errorf("psempty: %q", got)
	}
}

// smartHealthExecutor 按节点返回 disk_smart 报告。
type smartHealthExecutor struct{ calls chan string }

func (e smartHealthExecutor) HasSession(string) bool { return true }
func (e smartHealthExecutor) ActiveCount() int       { return 3 }
func (e smartHealthExecutor) ExecuteCommand(_ context.Context, id string, cmd protocol.CommandRequest) (*protocol.CommandResponse, error) {
	e.calls <- id + ":" + cmd.Action
	if cmd.Action != "disk_smart" {
		return &protocol.CommandResponse{OK: true}, nil
	}
	if id != "smartok" {
		return &protocol.CommandResponse{OK: true, Data: map[string]any{"disk_management": map[string]any{
			"physical_disks": []map[string]any{
				{"device": "/dev/sda", "health_status": "FAILED"},
				{"device": "/dev/sdb", "health_status": "OK", "attributes": []map[string]any{
					{"id": "5", "label": "Reallocated_Sector_Ct", "raw_value": 3},
				}},
			},
		}}}, nil
	}
	return &protocol.CommandResponse{OK: true, Data: map[string]any{"disk_management": map[string]any{
		"physical_disks": []map[string]any{{"device": "/dev/nvme0", "health_status": "OK"}},
	}}}, nil
}

// TestInspectionHealthSmartCoverage 覆盖 smart 类别（实采 + 离线路径）。
func TestInspectionHealthSmartCoverage(t *testing.T) {
	server, _ := alertTestServer(t)
	executor := smartHealthExecutor{calls: make(chan string, 8)}
	server.executor = executor
	for _, n := range []NodeRecord{
		{ID: "smartbad", Status: graph.StatusOnline, Meta: NodeMeta{Group: "prod"}},
		{ID: "smartok", Status: graph.StatusOnline, Meta: NodeMeta{Group: "prod"}},
		{ID: "smartoff", Status: graph.StatusOffline, Meta: NodeMeta{Group: "prod"}},
	} {
		saveHealthNode(t, server, n)
	}
	if err := server.store.SaveTopologyReport("smartoff", protocol.NodeTopologyReport{
		RAIDArrays: []protocol.RAIDArray{{Device: "/dev/md0", Kind: "mdadm", State: "clean", TotalDisks: 2, ActiveDisks: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	rows := runHealthInspection(t, server, `{"group":"prod","checks":["smart","raid"]}`)
	bad := coverageOf(t, rowByID(t, rows, "smartbad"), "smart")
	if bad.State != inspectionHealthDegraded || !strings.Contains(bad.Detail, "/dev/sda") || !strings.Contains(bad.Detail, "Reallocated_Sector_Ct") {
		t.Errorf("smartbad: %+v", bad)
	}
	if got := coverageOf(t, rowByID(t, rows, "smartok"), "smart").State; got != inspectionHealthHealthy {
		t.Errorf("smartok: %q", got)
	}
	offRow := rowByID(t, rows, "smartoff")
	if offRow.Status != "offline" {
		t.Errorf("smartoff status: %q", offRow.Status)
	}
	if got := coverageOf(t, offRow, "smart").State; got != inspectionHealthUnavailable {
		t.Errorf("smartoff smart: %q", got)
	}
	// 离线节点的 store 侧 raid 覆盖仍可用。
	if got := coverageOf(t, offRow, "raid").State; got != inspectionHealthHealthy {
		t.Errorf("smartoff raid: %q", got)
	}
	close(executor.calls)
	var smartCalls int
	for call := range executor.calls {
		if strings.HasSuffix(call, ":disk_smart") {
			smartCalls++
		}
	}
	if smartCalls != 2 {
		t.Errorf("disk_smart calls=%d want 2 (offline node skipped)", smartCalls)
	}
}

// TestInspectionHealthDedupSmartWithDisks 验证 smart 与 disks 同选时 disk_smart 只执行一次。
func TestInspectionHealthDedupSmartWithDisks(t *testing.T) {
	server, _ := alertTestServer(t)
	executor := smartHealthExecutor{calls: make(chan string, 8)}
	server.executor = executor
	saveHealthNode(t, server, NodeRecord{ID: "dedup", Status: graph.StatusOnline, Meta: NodeMeta{Group: "prod"}})
	rows := runHealthInspection(t, server, `{"group":"prod","checks":["disks","smart"]}`)
	if got := coverageOf(t, rowByID(t, rows, "dedup"), "smart").State; got != inspectionHealthDegraded {
		t.Errorf("dedup smart: %q", got)
	}
	close(executor.calls)
	var diskSmart int
	for call := range executor.calls {
		if strings.HasSuffix(call, ":disk_smart") {
			diskSmart++
		}
	}
	if diskSmart != 1 {
		t.Errorf("disk_smart calls=%d want 1", diskSmart)
	}
}
