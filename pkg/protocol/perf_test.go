package protocol

import (
	"encoding/json"
	"testing"
)

// roundTrip marshals v then unmarshals into a new value of the same type,
// returning both the decoded value and the intermediate JSON bytes.
func roundTrip[T any](t *testing.T, v T) (T, []byte) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return out, b
}

func mustJSON(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal into map: %v", err)
	}
	return m
}

func TestCoreCPUStatRoundTrip(t *testing.T) {
	in := CoreCPUStat{
		CoreID: "cpu2", UserPct: 30.5, NicePct: 0, SystemPct: 10.25,
		IdlePct: 55.0, IowaitPct: 1.5, IrqPct: 0.5, SoftirqPct: 1.75,
		StealPct: 0.05, BusyPct: 45.0,
		Anomalies: []string{"high_iowait", "single_core_saturated"},
	}
	out, _ := roundTrip(t, in)
	if out.CoreID != "cpu2" || out.UserPct != 30.5 || out.IowaitPct != 1.5 ||
		out.SoftirqPct != 1.75 || len(out.Anomalies) != 2 || out.Anomalies[1] != "single_core_saturated" {
		t.Fatalf("roundtrip mismatch: %+v", out)
	}
	m := mustJSON(t, in)
	if _, ok := m["core_id"]; !ok {
		t.Fatal("missing core_id key")
	}
	if _, ok := m["busy_pct"]; !ok {
		t.Fatal("missing busy_pct key")
	}
}

func TestCoreCPUStatAnomaliesOmitEmpty(t *testing.T) {
	in := CoreCPUStat{CoreID: "cpu", IdlePct: 90.0}
	m := mustJSON(t, in)
	if _, ok := m["anomalies"]; ok {
		t.Fatal("expected anomalies key to be omitted when empty")
	}
}

func TestSoftirqDeltaRoundTrip(t *testing.T) {
	in := SoftirqDelta{
		PerCore: []SoftirqCoreStat{
			{CoreID: "cpu0", NetRxPerSec: 1200.5, NetTxPerSec: 800.25, TotalPerSec: 3000.75},
			{CoreID: "cpu1", NetRxPerSec: 100.0, BlockPerSec: 50.0, TotalPerSec: 150.0},
		},
		CollectedAtUnix: 1717000000,
	}
	out, _ := roundTrip(t, in)
	if len(out.PerCore) != 2 || out.PerCore[0].NetRxPerSec != 1200.5 ||
		out.PerCore[1].CoreID != "cpu1" || out.CollectedAtUnix != 1717000000 {
		t.Fatalf("roundtrip mismatch: %+v", out)
	}
}

func TestPSIStatsRoundTripAndNilPointers(t *testing.T) {
	in := PSIStats{
		CPUSome:   &PSIMetric{Avg10: 1.5, Avg60: 2.0, Avg300: 1.8, TotalUs: 12345.6},
		IOFull:    &PSIMetric{Avg10: 10.0, Avg60: 12.0, Avg300: 11.0, TotalUs: 999.0},
		Available: true,
	}
	out, b := roundTrip(t, in)
	if out.CPUSome == nil || out.CPUSome.Avg60 != 2.0 || out.CPUSome.TotalUs != 12345.6 {
		t.Fatalf("cpu_some roundtrip mismatch: %+v", out)
	}
	if out.IOFull == nil || out.IOFull.Avg10 != 10.0 {
		t.Fatalf("io_full roundtrip mismatch: %+v", out)
	}
	if out.CPUFull != nil || out.IOSome != nil {
		t.Fatal("expected nil pointers to stay nil")
	}
	m := mustJSON(t, in)
	// Non-omitempty pointer fields must always appear, even when nil.
	if v, ok := m["cpu_full"]; !ok || v != nil {
		t.Fatalf("expected cpu_full key present but null, got %v", m["cpu_full"])
	}
	if v, ok := m["io_some"]; !ok || v != nil {
		t.Fatalf("expected io_some key present but null, got %v", m["io_some"])
	}
	if !json.Valid(b) {
		t.Fatal("invalid json")
	}
}

func TestPSIStatsUnavailableNoFabrication(t *testing.T) {
	in := PSIStats{Available: false}
	m := mustJSON(t, in)
	if m["available"] != false {
		t.Fatal("expected available=false")
	}
	for _, key := range []string{"cpu_some", "cpu_full", "io_some", "io_full", "mem_some", "mem_full"} {
		if v, ok := m[key]; !ok || v != nil {
			t.Fatalf("expected %s to be null when PSI unavailable, got %v", key, m[key])
		}
	}
}

func TestProcStatusCountersAndMemPressureRoundTrip(t *testing.T) {
	pc := ProcStatusCounters{CtxtPerSec: 5000.5, IntrPerSec: 12000.25, ProcsRunning: 3, ProcsBlocked: 7}
	pcOut, _ := roundTrip(t, pc)
	if pcOut.CtxtPerSec != 5000.5 || pcOut.ProcsBlocked != 7 {
		t.Fatalf("proc counters roundtrip mismatch: %+v", pcOut)
	}

	mp := MemPressureStats{
		MemTotalBytes: 8589934592, MemAvailableBytes: 2147483648, MemUsedPct: 75.0,
		SwapTotalBytes: 0, SwapFreeBytes: 0, PswpinPerSec: 0.0, PswpoutPerSec: 12.5,
	}
	mpOut, _ := roundTrip(t, mp)
	if mpOut.MemTotalBytes != 8589934592 || mpOut.MemUsedPct != 75.0 || mpOut.PswpoutPerSec != 12.5 {
		t.Fatalf("mem pressure roundtrip mismatch: %+v", mpOut)
	}
}

func TestNetworkPerfCountersRoundTrip(t *testing.T) {
	in := NetworkPerfCounters{
		RetransSegsPerSec: 45.5, OutSegsPerSec: 9000.0, RetransPct: 0.5,
		TcpEstablished: 120, TcpTimeWait: 35, TcpCloseWait: 2,
		RxDropPerSec: 0.1, TxDropPerSec: 0.0, RxErrPerSec: 0.0, TxErrPerSec: 0.02,
	}
	out, _ := roundTrip(t, in)
	if out.RetransSegsPerSec != 45.5 || out.TcpEstablished != 120 || out.TcpCloseWait != 2 ||
		out.TxErrPerSec != 0.02 || out.RetransPct != 0.5 {
		t.Fatalf("roundtrip mismatch: %+v", out)
	}
}

func TestDiskPerfStatRoundTrip(t *testing.T) {
	in := DiskPerfStat{
		Name: "sda", Kind: "disk", Model: "Samsung SSD 870", SizeBytes: 1000204886000,
		ReadBps: 1048576, WriteBps: 524288, ReadIOPS: 250.5, WriteIOPS: 100.0,
		InFlight: 3, UtilPct: 85.5, AwaitMs: 12.5, SaturationLevel: "high",
	}
	out, _ := roundTrip(t, in)
	if out.Name != "sda" || out.Model != "Samsung SSD 870" || out.SizeBytes != 1000204886000 ||
		out.ReadIOPS != 250.5 || out.UtilPct != 85.5 || out.AwaitMs != 12.5 ||
		out.SaturationLevel != "high" || out.InFlight != 3 {
		t.Fatalf("roundtrip mismatch: %+v", out)
	}
	m := mustJSON(t, in)
	if _, ok := m["saturation_level"]; !ok {
		t.Fatal("missing saturation_level key")
	}
}

func TestProcessPerfItemRoundTrip(t *testing.T) {
	in := ProcessPerfItem{
		Pid: 1234, Ppid: 1, Command: "nginx: worker process", State: "D",
		Unit: "nginx.service", CPUPct: 12.5, RSSBytes: 10485760,
		ReadBps: 2048, WriteBps: 1024, Wchan: "io_schedule",
	}
	out, _ := roundTrip(t, in)
	if out.Pid != 1234 || out.Command != "nginx: worker process" || out.State != "D" ||
		out.CPUPct != 12.5 || out.Wchan != "io_schedule" {
		t.Fatalf("roundtrip mismatch: %+v", out)
	}
}

func TestProcessPerfItemWchanOmitEmpty(t *testing.T) {
	in := ProcessPerfItem{Pid: 1, Command: "bash", State: "S"}
	m := mustJSON(t, in)
	if _, ok := m["wchan"]; ok {
		t.Fatal("expected wchan key to be omitted when empty")
	}
	if _, ok := m["unit"]; ok {
		t.Fatal("expected unit key to be omitted when empty")
	}
}

func TestPerfSnapshotRoundTrip(t *testing.T) {
	in := PerfSnapshot{
		PlatformSupported: true,
		CollectedAtUnix:   1717000123,
		AggregateCPU:      &CoreCPUStat{CoreID: "cpu", UserPct: 20.0, BusyPct: 30.0},
		PerCoreCPU:        []CoreCPUStat{{CoreID: "cpu0"}, {CoreID: "cpu1"}},
		Softirqs:          &SoftirqDelta{PerCore: []SoftirqCoreStat{{CoreID: "cpu0", TotalPerSec: 100}}, CollectedAtUnix: 1717000123},
		PSI:               PSIStats{Available: false},
		ProcCounters:      &ProcStatusCounters{CtxtPerSec: 100, IntrPerSec: 200, ProcsRunning: 1, ProcsBlocked: 2},
		MemoryPressure:    &MemPressureStats{MemTotalBytes: 1024, MemUsedPct: 50},
		NetworkPerf:       &NetworkPerfCounters{TcpEstablished: 10},
		Disks:             []DiskPerfStat{{Name: "vda", Kind: "disk", SaturationLevel: "none"}},
		DStateProcesses:   []ProcessPerfItem{{Pid: 9, Command: "dd", State: "D"}},
		TopCPUProcesses:   []ProcessPerfItem{{Pid: 8, Command: "stress", State: "R", CPUPct: 99.9}},
		TopIOProcesses:    []ProcessPerfItem{{Pid: 7, Command: "fio", State: "D"}},
		Warnings:          []string{"ps_iowait unavailable"},
	}
	out, _ := roundTrip(t, in)
	if out.AggregateCPU == nil || out.AggregateCPU.CoreID != "cpu" ||
		len(out.PerCoreCPU) != 2 || out.Softirqs == nil || out.Softirqs.PerCore[0].TotalPerSec != 100 ||
		out.ProcCounters == nil || out.ProcCounters.ProcsRunning != 1 ||
		out.MemoryPressure == nil || out.MemoryPressure.MemUsedPct != 50 ||
		out.NetworkPerf == nil || out.NetworkPerf.TcpEstablished != 10 ||
		len(out.Disks) != 1 || out.Disks[0].Name != "vda" ||
		len(out.DStateProcesses) != 1 || len(out.TopCPUProcesses) != 1 || len(out.TopIOProcesses) != 1 ||
		len(out.Warnings) != 1 || out.PSI.Available || out.UnavailableReason != "" {
		t.Fatalf("roundtrip mismatch: %+v", out)
	}
}

func TestPerfSnapshotWarningsOmitEmpty(t *testing.T) {
	in := PerfSnapshot{PlatformSupported: false, UnavailableReason: "unsupported platform"}
	m := mustJSON(t, in)
	if _, ok := m["warnings"]; ok {
		t.Fatal("expected warnings key to be omitted when empty")
	}
	if _, ok := m["unavailable_reason"]; !ok {
		t.Fatal("expected unavailable_reason key present when non-empty")
	}
	// nil pointers must not be dropped (no omitempty on metric pointers).
	for _, key := range []string{"aggregate_cpu", "softirqs", "proc_counters", "memory_pressure", "network_perf"} {
		if v, ok := m[key]; !ok || v != nil {
			t.Fatalf("expected %s present but null, got %v", key, m[key])
		}
	}
}

func TestWebSvcDiscoveryRoundTrip(t *testing.T) {
	in := WebSvcDiscovery{
		ID: "d1", Kind: WebSvcKindNginx, Name: "nginx (main)", UnitName: "nginx.service",
		PIDs: []int{101, 102}, ListenPorts: []int{80, 443},
		Endpoints:  []string{"http://127.0.0.1/stub_status"},
		ConfigPath: "/etc/nginx/nginx.conf",
		Status:     "detected", HasCredentials: false,
	}
	out, _ := roundTrip(t, in)
	if out.ID != "d1" || out.Kind != "nginx" || len(out.PIDs) != 2 || out.ListenPorts[1] != 443 ||
		out.Endpoints[0] != "http://127.0.0.1/stub_status" || out.ConfigPath != "/etc/nginx/nginx.conf" ||
		out.HasCredentials {
		t.Fatalf("roundtrip mismatch: %+v", out)
	}
}

func TestWebSvcTargetConfigAndViewRoundTrip(t *testing.T) {
	cfg := WebSvcTargetConfig{
		ID: "t1", NodeID: "node-1", Kind: WebSvcKindMySQL, Name: "prod mysql",
		Host: "10.0.0.5", Port: 3306, Username: "monitor",
		Password: "secret123", Enabled: true, APIKey: "ak-xyz",
	}
	cfgOut, _ := roundTrip(t, cfg)
	if cfgOut.ID != "t1" || cfgOut.Host != "10.0.0.5" || cfgOut.Port != 3306 ||
		cfgOut.Password != "secret123" || cfgOut.APIKey != "ak-xyz" || !cfgOut.Enabled {
		t.Fatalf("config roundtrip mismatch: %+v", cfgOut)
	}

	view := WebSvcTargetView{
		ID: "t1", NodeID: "node-1", Kind: WebSvcKindMySQL, Name: "prod mysql",
		Host: "10.0.0.5", Port: 3306, Username: "monitor",
		HasPassword: true, Enabled: true,
	}
	m := mustJSON(t, view)
	if _, ok := m["password"]; ok {
		t.Fatal("WebSvcTargetView must not serialize a password key")
	}
	if m["has_password"] != true {
		t.Fatal("expected has_password=true")
	}
	if _, ok := m["api_key"]; ok {
		t.Fatal("expected api_key key to be omitted when empty")
	}
}

func TestWebSvcMetricRoundTrip(t *testing.T) {
	in := WebSvcMetric{
		ID: "m1", Kind: WebSvcKindNginx, Name: "nginx", Status: "healthy",
		StatusSource: "stub_status", CollectedAtUnix: 1717000500,
		WorkerCount: 4, RSSBytes: 20971520, Threads: 8, OpenFds: 120,
		ActiveConns: 35, ListenQueue: 0, RequestsTotal: 1234567, RequestsPerSec: 12.5,
		RawDetails: map[string]string{"accepts": "100", "handled": "100"},
	}
	out, _ := roundTrip(t, in)
	if out.Status != "healthy" || out.StatusSource != "stub_status" || out.RequestsTotal != 1234567 ||
		out.RequestsPerSec != 12.5 || out.RawDetails["accepts"] != "100" || out.OpenFds != 120 {
		t.Fatalf("roundtrip mismatch: %+v", out)
	}
}

func TestWebSvcMetricRawDetailsOmitEmpty(t *testing.T) {
	in := WebSvcMetric{ID: "m2", Kind: WebSvcKindApache, Status: "down", StatusSource: "unavailable"}
	m := mustJSON(t, in)
	if _, ok := m["raw_details"]; ok {
		t.Fatal("expected raw_details key to be omitted when empty")
	}
}

func TestDiagFindingAndReportRoundTrip(t *testing.T) {
	finding := DiagFinding{
		ID: "f1", Category: "io", Severity: "critical",
		Title: "磁盘 IO 饱和", Summary: "vda util 持续 99%",
		Evidence:    []string{"util_pct=99.2"},
		Culprits:    []string{"pid 4321 (mysqld)"},
		Suggestions: []string{"检查慢查询", "考虑升级磁盘"},
	}
	fOut, _ := roundTrip(t, finding)
	if fOut.ID != "f1" || fOut.Category != "io" || fOut.Severity != "critical" ||
		len(fOut.Evidence) != 1 || len(fOut.Culprits) != 1 || len(fOut.Suggestions) != 2 {
		t.Fatalf("finding roundtrip mismatch: %+v", fOut)
	}

	report := PerfAnalysisReport{
		NodeID: "node-1", AnalyzedAtUnix: 1717000600, PlatformSupported: true,
		Snapshot:        &PerfSnapshot{PlatformSupported: true, CollectedAtUnix: 1717000599},
		WebServices:     []WebSvcMetric{{ID: "m1", Kind: WebSvcKindPHPFPM, Status: "partial", StatusSource: "process_probe"}},
		Findings:        []DiagFinding{finding},
		OverallSeverity: "critical",
	}
	rOut, _ := roundTrip(t, report)
	if rOut.NodeID != "node-1" || rOut.Snapshot == nil || rOut.Snapshot.CollectedAtUnix != 1717000599 ||
		len(rOut.WebServices) != 1 || rOut.WebServices[0].Status != "partial" ||
		len(rOut.Findings) != 1 || rOut.OverallSeverity != "critical" {
		t.Fatalf("report roundtrip mismatch: %+v", rOut)
	}
	if _, ok := mustJSON(t, report)["warnings"]; ok {
		t.Fatal("expected warnings key to be omitted when empty")
	}
}

func TestActionConstants(t *testing.T) {
	if ActionPerfDeepSnapshot != "perf_deep_snapshot" || ActionPerfDiagnose != "perf_diagnose" {
		t.Fatal("perf action constants mismatch")
	}
	if ActionWebSvcDiscover != "webservices_discover" || ActionWebSvcMetrics != "webservices_metrics" ||
		ActionWebSvcTargetsSave != "webservices_targets_save" || ActionWebSvcTargetsList != "webservices_targets_list" {
		t.Fatal("webservices action constants mismatch")
	}
	if WebSvcKindNginx != "nginx" || WebSvcKindApache != "apache" || WebSvcKindPHPFPM != "php-fpm" ||
		WebSvcKindMySQL != "mysql" || WebSvcKindTomcat != "tomcat" {
		t.Fatal("webservices kind constants mismatch")
	}
}
