package master

import (
	"encoding/json"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func findingByID(fs []protocol.DiagFinding, id string) *protocol.DiagFinding {
	for i := range fs {
		if fs[i].ID == id {
			return &fs[i]
		}
	}
	return nil
}

func countByCategory(fs []protocol.DiagFinding, cat string) int {
	n := 0
	for _, f := range fs {
		if f.Category == cat {
			n++
		}
	}
	return n
}

func assertSeveritySorted(t *testing.T, fs []protocol.DiagFinding) {
	t.Helper()
	rank := map[string]int{"critical": 0, "warning": 1, "info": 2}
	for i := 1; i < len(fs); i++ {
		if rank[fs[i-1].Severity] > rank[fs[i].Severity] {
			t.Fatalf("findings not sorted by severity at %d: %s after %s", i, fs[i].Severity, fs[i-1].Severity)
		}
	}
}

// healthySnapshot builds a fully-healthy snapshot; used as a base for mutations.
func healthySnapshot() *protocol.PerfSnapshot {
	return &protocol.PerfSnapshot{
		PlatformSupported: true,
		CollectedAtUnix:   1700000000,
		AggregateCPU: &protocol.CoreCPUStat{
			CoreID: "cpu", UserPct: 10, SystemPct: 5, IdlePct: 84, IowaitPct: 1, BusyPct: 15,
		},
		PerCoreCPU: []protocol.CoreCPUStat{
			{CoreID: "cpu", BusyPct: 15, IowaitPct: 1},
			{CoreID: "cpu0", BusyPct: 14, IowaitPct: 1, SoftirqPct: 2, StealPct: 0},
			{CoreID: "cpu1", BusyPct: 16, IowaitPct: 1, SoftirqPct: 2, StealPct: 0},
		},
		Softirqs: &protocol.SoftirqDelta{
			CollectedAtUnix: 1700000000,
			PerCore: []protocol.SoftirqCoreStat{
				{CoreID: "cpu0", NetRxPerSec: 100, TotalPerSec: 200},
				{CoreID: "cpu1", NetRxPerSec: 120, TotalPerSec: 200},
			},
		},
		PSI:            protocol.PSIStats{Available: false},
		ProcCounters:   &protocol.ProcStatusCounters{CtxtPerSec: 1000, ProcsRunning: 2, ProcsBlocked: 0},
		MemoryPressure: &protocol.MemPressureStats{MemTotalBytes: 8e9, MemAvailableBytes: 4e9, MemUsedPct: 50, SwapTotalBytes: 0, SwapFreeBytes: 0},
		NetworkPerf:    &protocol.NetworkPerfCounters{OutSegsPerSec: 100, RetransPct: 0.05, TcpEstablished: 50},
		Disks: []protocol.DiskPerfStat{
			{Name: "sda", Kind: "disk", ReadIOPS: 10, WriteIOPS: 5, InFlight: 0, UtilPct: 5, AwaitMs: 1, SaturationLevel: "none"},
		},
	}
}

func TestDiagnoseHealthyReturnsNone(t *testing.T) {
	fs, sev := DiagnosePerformance(DiagnoseInput{NodeID: "n1", Snapshot: healthySnapshot()})
	if sev != "none" {
		t.Fatalf("expected none, got %q, findings=%+v", sev, fs)
	}
	if len(fs) != 0 {
		t.Fatalf("expected 0 findings, got %d", len(fs))
	}
}

func TestDiagnoseNoSnapshotDoesNotFabricate(t *testing.T) {
	fs, sev := DiagnosePerformance(DiagnoseInput{NodeID: "n1"})
	if len(fs) != 1 || fs[0].ID != "snapshot_unavailable" || fs[0].Severity != "info" || sev != "info" {
		t.Fatalf("expected single info snapshot_unavailable, got %+v sev=%q", fs, sev)
	}
	for _, f := range fs {
		if f.Category != "cpu" {
			t.Fatalf("limitation note category mismatch: %s", f.Category)
		}
	}
}

func TestDiagnosePlatformUnsupportedInfoOnly(t *testing.T) {
	snap := healthySnapshot()
	snap.PlatformSupported = false
	snap.UnavailableReason = "non-linux platform"
	// Wipe everything to prove no rule runs even with data present.
	snap.AggregateCPU = nil
	snap.PerCoreCPU = nil
	snap.Disks = nil
	snap.MemoryPressure = nil
	snap.NetworkPerf = nil

	fs, sev := DiagnosePerformance(DiagnoseInput{NodeID: "n1", Snapshot: snap})
	if len(fs) != 1 || fs[0].ID != "platform_unsupported" || fs[0].Severity != "info" || sev != "info" {
		t.Fatalf("expected single info platform_unsupported, got %+v sev=%q", fs, sev)
	}
}

func TestDiagnoseNilSectionDoesNotPanic(t *testing.T) {
	snap := &protocol.PerfSnapshot{PlatformSupported: true} // everything nil
	fs, sev := DiagnosePerformance(DiagnoseInput{NodeID: "n1", Snapshot: snap})
	if len(fs) != 0 || sev != "none" {
		t.Fatalf("expected no findings for empty-but-supported snapshot, got %+v sev=%q", fs, sev)
	}
}

func TestDiagnoseCPUAggregateSaturated(t *testing.T) {
	snap := healthySnapshot()
	snap.AggregateCPU.BusyPct = 95
	snap.TopCPUProcesses = []protocol.ProcessPerfItem{{Pid: 101, Command: "miner", CPUPct: 300, Unit: "evil.service"}}
	fs, sev := DiagnosePerformance(DiagnoseInput{Snapshot: snap})
	if sev != "critical" {
		t.Fatalf("expected critical, got %q", sev)
	}
	f := findingByID(fs, "cpu_aggregate_saturated")
	if f == nil || f.Severity != "critical" || countByCategory(fs, "cpu") != 1 {
		t.Fatalf("expected cpu_aggregate_saturated critical, got %+v", fs)
	}
	if len(f.Culprits) != 1 {
		t.Fatalf("expected culprit process listed, got %v", f.Culprits)
	}
	// Evidence must cite real numbers.
	if got := f.Evidence[0]; !contains(got, "busy_pct=95.0") {
		t.Fatalf("evidence missing real number: %q", got)
	}
}

func TestDiagnoseCPUAggregateWarning(t *testing.T) {
	snap := healthySnapshot()
	snap.AggregateCPU.BusyPct = 76
	fs, _ := DiagnosePerformance(DiagnoseInput{Snapshot: snap})
	f := findingByID(fs, "cpu_aggregate_saturated")
	if f == nil || f.Severity != "warning" {
		t.Fatalf("expected warning at 76%%, got %+v", fs)
	}
}

func TestDiagnoseCoreIOWaitHighWithDState(t *testing.T) {
	snap := healthySnapshot()
	snap.PerCoreCPU[1].IowaitPct = 35 // cpu0
	snap.DStateProcesses = []protocol.ProcessPerfItem{
		{Pid: 201, Command: "dd", State: "D", Unit: "backup.service", Wchan: "io_schedule"},
	}
	fs, _ := DiagnosePerformance(DiagnoseInput{Snapshot: snap})
	f := findingByID(fs, "cpu_core_iowait_high")
	if f == nil || f.Severity != "warning" {
		t.Fatalf("expected cpu_core_iowait_high warning, got %+v", fs)
	}
	if !contains(f.Evidence[0], "iowait_pct=35.0") {
		t.Fatalf("evidence missing core number: %v", f.Evidence)
	}
	joined := f.Culprits[0] + f.Culprits[1]
	if !contains(joined, "cpu0") || !contains(joined, "dd") || !contains(joined, "wchan=io_schedule") {
		t.Fatalf("culprits should list core + D-state proc with wchan: %v", f.Culprits)
	}
}

func TestDiagnoseCoreSoftirqHighLinksNetRx(t *testing.T) {
	snap := healthySnapshot()
	snap.PerCoreCPU[1].SoftirqPct = 28 // cpu0
	snap.Softirqs.PerCore[0].NetRxPerSec = 50000
	snap.Softirqs.PerCore[0].TotalPerSec = 60000
	fs, _ := DiagnosePerformance(DiagnoseInput{Snapshot: snap})
	f := findingByID(fs, "cpu_core_softirq_high")
	if f == nil || f.Severity != "warning" {
		t.Fatalf("expected cpu_core_softirq_high warning, got %+v", fs)
	}
	joined := ""
	for _, e := range f.Evidence {
		joined += e
	}
	if !contains(joined, "net_rx=50000/s") || !contains(joined, "softirq_pct=28.0") {
		t.Fatalf("evidence must cite per-core softirq rates: %v", f.Evidence)
	}
	if len(f.Culprits) == 0 || !contains(f.Culprits[0], "NetRxPerSec=50000") {
		t.Fatalf("expected NetRx hotspot culprit, got %v", f.Culprits)
	}
	allSuggestions := strings.Join(f.Suggestions, " ")
	if !contains(allSuggestions, "RSS") || !contains(allSuggestions, "RPS") {
		t.Fatalf("expected RSS/RPS hint in suggestions: %v", f.Suggestions)
	}
}

func TestDiagnoseSingleThreadHotspot(t *testing.T) {
	snap := healthySnapshot()
	snap.AggregateCPU.BusyPct = 30
	snap.PerCoreCPU[1].BusyPct = 96 // cpu0 saturated while aggregate low
	fs, _ := DiagnosePerformance(DiagnoseInput{Snapshot: snap})
	f := findingByID(fs, "cpu_single_thread_hotspot")
	if f == nil {
		t.Fatalf("expected single-thread hotspot finding, got %+v", fs)
	}
	if !contains(f.Evidence[0], "busy_pct=96.0") {
		t.Fatalf("evidence missing core busy: %v", f.Evidence)
	}
}

func TestDiagnoseStealHigh(t *testing.T) {
	snap := healthySnapshot()
	snap.AggregateCPU.StealPct = 15
	fs, _ := DiagnosePerformance(DiagnoseInput{Snapshot: snap})
	f := findingByID(fs, "cpu_steal_high")
	if f == nil || !contains(f.Evidence[0], "steal_pct=15.0") {
		t.Fatalf("expected steal finding with real number, got %+v", fs)
	}
}

func TestDiagnoseRunqueueStorm(t *testing.T) {
	snap := healthySnapshot()
	snap.ProcCounters.CtxtPerSec = 80000
	snap.ProcCounters.ProcsBlocked = 7
	fs, _ := DiagnosePerformance(DiagnoseInput{Snapshot: snap})
	f := findingByID(fs, "cpu_runqueue_pressure")
	if f == nil || f.Severity != "warning" {
		t.Fatalf("expected runqueue pressure warning, got %+v", fs)
	}
	joined := f.Evidence[0] + f.Evidence[1]
	if !contains(joined, "ctxt_per_sec=80000") || !contains(joined, "procs_blocked=7") {
		t.Fatalf("evidence missing counters: %v", f.Evidence)
	}
}

func TestDiagnoseCPUPSIStall(t *testing.T) {
	snap := healthySnapshot()
	snap.PSI = protocol.PSIStats{Available: true, CPUSome: &protocol.PSIMetric{Avg10: 25.5}}
	fs, _ := DiagnosePerformance(DiagnoseInput{Snapshot: snap})
	if findingByID(fs, "cpu_runqueue_pressure") == nil {
		t.Fatalf("expected PSI-triggered runqueue pressure, got %+v", fs)
	}
}

func TestDiagnoseDiskCriticalWithTopIOAndDState(t *testing.T) {
	snap := healthySnapshot()
	snap.Disks = []protocol.DiskPerfStat{
		{Name: "sda", Kind: "disk", ReadBps: 100e6, WriteBps: 50e6, ReadIOPS: 900, WriteIOPS: 300, InFlight: 40, UtilPct: 98, AwaitMs: 120, SaturationLevel: "critical"},
	}
	snap.TopIOProcesses = []protocol.ProcessPerfItem{
		{Pid: 301, Command: "mysqld", Unit: "mysql.service", ReadBps: 20e6, WriteBps: 90e6, State: "S"},
		{Pid: 302, Command: "cp", Unit: "copy.service", ReadBps: 40e6, WriteBps: 10e6, State: "R"},
		{Pid: 303, Command: "tar", Unit: "", ReadBps: 1e6, WriteBps: 1e6, State: "S"},
		{Pid: 304, Command: "dd", Unit: "", ReadBps: 0.5e6, WriteBps: 0.5e6, State: "D", Wchan: "io_schedule"},
	}
	snap.DStateProcesses = []protocol.ProcessPerfItem{{Pid: 304, Command: "dd", State: "D", Wchan: "io_schedule"}}
	snap.PSI = protocol.PSIStats{Available: true, IOFull: &protocol.PSIMetric{Avg10: 18}}

	fs, sev := DiagnosePerformance(DiagnoseInput{Snapshot: snap})
	if sev != "critical" {
		t.Fatalf("expected critical, got %q", sev)
	}
	f := findingByID(fs, "io_disk_critical_sda")
	if f == nil || f.Category != "io" {
		t.Fatalf("expected io_disk_critical_sda, got %+v", fs)
	}
	joined := ""
	for _, e := range f.Evidence {
		joined += e + " | "
	}
	if !contains(joined, "util_pct=98.0") || !contains(joined, "await_ms=120.0") || !contains(joined, "in_flight=40") {
		t.Fatalf("evidence missing disk numbers: %v", f.Evidence)
	}
	if !contains(joined, "io full avg10=18.0") {
		t.Fatalf("expected PSI IOFull stall evidence: %v", f.Evidence)
	}
	// Culprits: top-3 IO processes sorted by read+write, plus D-state processes.
	if len(f.Culprits) != 4 {
		t.Fatalf("expected 4 culprit entries (3 top IO + 1 D-state group), got %v", f.Culprits)
	}
	if !contains(f.Culprits[0], "pid=301") || !contains(f.Culprits[0], "unit=mysql.service") {
		t.Fatalf("top IO process must be sorted by bps: %v", f.Culprits)
	}
	if !contains(f.Culprits[3], "wchan=io_schedule") || !contains(f.Culprits[3], "D 状态进程") {
		t.Fatalf("D-state processes must be correlated: %v", f.Culprits)
	}
}

func TestDiagnoseDiskHighViaAwait(t *testing.T) {
	snap := healthySnapshot()
	snap.Disks = []protocol.DiskPerfStat{{Name: "nvme0n1", Kind: "disk", UtilPct: 10, AwaitMs: 25, SaturationLevel: "none"}}
	fs, sev := DiagnosePerformance(DiagnoseInput{Snapshot: snap})
	if sev != "warning" {
		t.Fatalf("expected warning for await>=20, got %q", sev)
	}
	if findingByID(fs, "io_disk_high_nvme0n1") == nil {
		t.Fatalf("expected io_disk_high_nvme0n1, got %+v", fs)
	}
}

func TestDiagnoseMemoryHigh(t *testing.T) {
	snap := healthySnapshot()
	snap.MemoryPressure.MemUsedPct = 95
	snap.MemoryPressure.MemAvailableBytes = 2e8
	fs, sev := DiagnosePerformance(DiagnoseInput{Snapshot: snap})
	if sev != "critical" {
		t.Fatalf("expected critical at 95%%, got %q", sev)
	}
	f := findingByID(fs, "memory_used_critical")
	if f == nil || !contains(f.Evidence[0], "mem_used_pct=95.0") || !contains(f.Evidence[0], "mem_available=0.20 GB") {
		t.Fatalf("evidence must cite usage + available: %+v", f)
	}
}

func TestDiagnoseSwapThrash(t *testing.T) {
	snap := healthySnapshot()
	snap.MemoryPressure = &protocol.MemPressureStats{
		MemTotalBytes: 4e9, MemAvailableBytes: 1e8, MemUsedPct: 88,
		SwapTotalBytes: 4e9, SwapFreeBytes: 1e9, // 75% used, active paging
		PswpinPerSec: 30, PswpoutPerSec: 25,
	}
	fs, _ := DiagnosePerformance(DiagnoseInput{Snapshot: snap})
	f := findingByID(fs, "memory_swap_thrash")
	if f == nil || f.Severity != "warning" {
		t.Fatalf("expected swap thrash warning, got %+v", fs)
	}
	joined := f.Evidence[0] + f.Evidence[1]
	if !contains(joined, "pswpin_per_sec=30.0") || !contains(joined, "pswpout_per_sec=25.0") {
		t.Fatalf("evidence missing swap rates: %v", f.Evidence)
	}
}

func TestDiagnoseMemPSIStall(t *testing.T) {
	snap := healthySnapshot()
	snap.PSI = protocol.PSIStats{Available: true, MemFull: &protocol.PSIMetric{Avg10: 15, Avg60: 10, TotalUs: 1e6}}
	fs, _ := DiagnosePerformance(DiagnoseInput{Snapshot: snap})
	if findingByID(fs, "memory_psi_stall") == nil {
		t.Fatalf("expected memory PSI stall, got %+v", fs)
	}
}

func TestDiagnoseTCPRetransCritical(t *testing.T) {
	snap := healthySnapshot()
	snap.NetworkPerf.RetransPct = 4.2
	snap.NetworkPerf.OutSegsPerSec = 500
	fs, sev := DiagnosePerformance(DiagnoseInput{Snapshot: snap})
	if sev != "critical" {
		t.Fatalf("expected critical retrans, got %q", sev)
	}
	f := findingByID(fs, "network_tcp_retrans_critical")
	if f == nil || !contains(f.Evidence[0], "retrans_pct=4.20") {
		t.Fatalf("evidence must cite retrans numbers: %+v", f)
	}
}

func TestDiagnoseTCPRetransIgnoredWhenTrafficLow(t *testing.T) {
	snap := healthySnapshot()
	snap.NetworkPerf.RetransPct = 5 // 100% but out_segs below minimum
	snap.NetworkPerf.OutSegsPerSec = 2
	fs, _ := DiagnosePerformance(DiagnoseInput{Snapshot: snap})
	if findingByID(fs, "network_tcp_retrans_critical") != nil || findingByID(fs, "network_tcp_retrans") != nil {
		t.Fatalf("must not report retrans when out_segs <= threshold: %+v", fs)
	}
}

func TestDiagnoseNICDropAndCloseWait(t *testing.T) {
	snap := healthySnapshot()
	snap.NetworkPerf.RxDropPerSec = 12
	snap.NetworkPerf.TcpCloseWait = 350
	snap.NetworkPerf.TcpTimeWait = 12000
	fs, _ := DiagnosePerformance(DiagnoseInput{Snapshot: snap})
	if findingByID(fs, "network_nic_drop_err") == nil {
		t.Fatal("expected nic drop finding")
	}
	if findingByID(fs, "network_tcp_close_wait") == nil {
		t.Fatal("expected close-wait finding")
	}
	if findingByID(fs, "network_tcp_time_wait") == nil || findingByID(fs, "network_tcp_time_wait").Severity != "info" {
		t.Fatal("expected time-wait info finding")
	}
}

func TestDiagnosePHPFPMSaturation(t *testing.T) {
	svcs := []protocol.WebSvcMetric{{
		ID: "s1", Kind: protocol.WebSvcKindPHPFPM, Name: "fpm-pool", Status: "healthy",
		StatusSource: "process_probe", WorkerCount: 20, MaxChildrenReached: true, ListenQueue: 5,
	}}
	fs, sev := DiagnosePerformance(DiagnoseInput{WebServices: svcs})
	if sev != "warning" {
		t.Fatalf("expected warning, got %q", sev)
	}
	f := findingByID(fs, "web_service_phpfpm_saturated")
	if f == nil || f.Category != "web_service" {
		t.Fatalf("expected php-fpm saturation, got %+v", fs)
	}
	joined := f.Evidence[0] + f.Evidence[1]
	if !contains(joined, "max_children_reached=true") || !contains(joined, "listen_queue=5") {
		t.Fatalf("evidence must cite real probe numbers: %v", f.Evidence)
	}
}

func TestDiagnoseMySQLConnectionBottleneck(t *testing.T) {
	svcs := []protocol.WebSvcMetric{{
		ID: "s2", Kind: protocol.WebSvcKindMySQL, Name: "db", Status: "healthy",
		StatusSource: "mysqladmin", ConnectionUsagePct: 88, MaxConnections: 500, ActiveConns: 440,
		ThreadsRunning: 40, SlowQueries: 200, RequestsPerSec: 900, BufferPoolHitPct: 75.5,
	}}
	fs, sev := DiagnosePerformance(DiagnoseInput{WebServices: svcs})
	if sev != "critical" {
		t.Fatalf("expected critical for conn>=85, got %q", sev)
	}
	if findingByID(fs, "web_service_mysql_conn_critical") == nil {
		t.Fatal("expected mysql conn critical finding")
	}
	f := findingByID(fs, "web_service_mysql_bottleneck")
	if f == nil {
		t.Fatalf("expected mysql bottleneck finding, got %+v", fs)
	}
	joined := ""
	for _, e := range f.Evidence {
		joined += e + " | "
	}
	if !contains(joined, "threads_running=40") || !contains(joined, "slow_queries=200") || !contains(joined, "buffer_pool_hit_pct=75.5") {
		t.Fatalf("evidence must cite all mysql indicators: %v", f.Evidence)
	}
}

func TestDiagnoseMySQLHealthyMetricsNoBottleneck(t *testing.T) {
	svcs := []protocol.WebSvcMetric{{
		ID: "s3", Kind: protocol.WebSvcKindMySQL, Name: "db", Status: "healthy",
		StatusSource: "mysqladmin", ConnectionUsagePct: 10, ThreadsRunning: 2, SlowQueries: 0,
		BufferPoolHitPct: 99.9,
	}}
	fs, _ := DiagnosePerformance(DiagnoseInput{Snapshot: healthySnapshot(), WebServices: svcs})
	for _, f := range fs {
		if f.Category == "web_service" {
			t.Fatalf("healthy mysql must not produce web_service findings: %+v", f)
		}
	}
}

func TestDiagnoseNginxBusyWorkers(t *testing.T) {
	svcs := []protocol.WebSvcMetric{{
		ID: "s4", Kind: protocol.WebSvcKindNginx, Name: "www", Status: "healthy",
		StatusSource: "stub_status", BusyWorkers: 90, IdleWorkers: 10,
		Reading: 30, Writing: 40, Waiting: 500, ActiveConns: 500,
	}}
	fs, _ := DiagnosePerformance(DiagnoseInput{WebServices: svcs})
	if findingByID(fs, "web_service_worker_saturated") == nil {
		t.Fatalf("expected worker saturated finding, got %+v", fs)
	}
}

func TestDiagnoseServiceDownAndDegraded(t *testing.T) {
	svcs := []protocol.WebSvcMetric{
		{ID: "s5", Kind: protocol.WebSvcKindApache, Name: "apache2", Status: "down", StatusSource: "unavailable", UnavailableReason: "connection refused"},
		{ID: "s6", Kind: protocol.WebSvcKindTomcat, Name: "tomcat", Status: "degraded", StatusSource: "process_probe"},
	}
	fs, sev := DiagnosePerformance(DiagnoseInput{WebServices: svcs})
	if sev != "critical" {
		t.Fatalf("expected critical for down service, got %q", sev)
	}
	if findingByID(fs, "web_service_down") == nil || findingByID(fs, "web_service_degraded") == nil {
		t.Fatalf("expected down+degraded findings: %+v", fs)
	}
}

func TestDiagnoseSeverityOrderingAndOverall(t *testing.T) {
	snap := healthySnapshot()
	snap.AggregateCPU.StealPct = 15      // warning
	snap.MemoryPressure.MemUsedPct = 96  // critical
	snap.NetworkPerf.TcpTimeWait = 15000 // info
	svcs := []protocol.WebSvcMetric{{ID: "s7", Kind: protocol.WebSvcKindPHPFPM, Name: "fpm", Status: "healthy", MaxChildrenReached: true, ListenQueue: 2, StatusSource: "process_probe"}}
	fs, sev := DiagnosePerformance(DiagnoseInput{Snapshot: snap, WebServices: svcs})
	assertSeveritySorted(t, fs)
	if sev != "critical" || fs[0].Severity != "critical" {
		t.Fatalf("expected overall critical, got %q", sev)
	}
	lastInfo := -1
	for i, f := range fs {
		if f.Severity == "info" {
			lastInfo = i
		}
	}
	if lastInfo == 0 {
		t.Fatal("info findings must sort last")
	}
}

func TestDiagnoseHeartbeatTrendInfo(t *testing.T) {
	var samples []HostMetricSample
	for i := 0; i < 30; i++ {
		samples = append(samples, HostMetricSample{TS: int64(1700000000 + i*60), CPUPct: float64(i), MemUsedPct: 50})
	}
	fs, sev := DiagnosePerformance(DiagnoseInput{RecentHeartbeats: samples})
	if sev != "info" {
		t.Fatalf("expected info trend only, got %q", sev)
	}
	f := findingByID(fs, "trend_cpu_rising")
	if f == nil || f.Severity != "info" || f.Category != "cpu" {
		t.Fatalf("expected cpu rising trend info, got %+v", fs)
	}
	if !contains(f.Evidence[1], "前段均值=") || !contains(f.Evidence[1], "后段均值=") {
		t.Fatalf("evidence must cite averaged numbers: %v", f.Evidence)
	}
}

func TestDiagnoseTooFewHeartbeatsNoTrend(t *testing.T) {
	fs, sev := DiagnosePerformance(DiagnoseInput{Snapshot: healthySnapshot(), RecentHeartbeats: []HostMetricSample{{TS: 1, CPUPct: 99}}})
	if sev != "none" {
		t.Fatalf("single sample must not produce trend findings: %+v sev=%q", fs, sev)
	}
}

func mkMetricSample(memTotal uint64, pct float64) HostMetricSample {
	return HostMetricSample{TS: 0, CPUPct: 10, MemUsedPct: pct, MemTotalBytes: memTotal}
}

func TestDiagnoseMemTrendExcludesUncollectedSamplesFromMean(t *testing.T) {
	// 零值心跳样本（MemTotalBytes 未知）MemUsedPct 恒为 0，不得拉低内存趋势均值。
	samples := []HostMetricSample{
		mkMetricSample(8<<30, 20), mkMetricSample(8<<30, 21), mkMetricSample(8<<30, 22),
		mkMetricSample(8<<30, 80), mkMetricSample(8<<30, 82), mkMetricSample(8<<30, 84),
		mkMetricSample(8<<30, 88), mkMetricSample(0, 0), mkMetricSample(0, 0),
	}
	fs, _ := DiagnosePerformance(DiagnoseInput{NodeID: "n1", RecentHeartbeats: samples})
	f := findingByID(fs, "trend_mem_rising")
	if f == nil {
		t.Fatalf("expected trend_mem_rising, got %+v", fs)
	}
	// 后段窗口 (88, 0, 0) 中仅 88 已采集：均值应为 88.0，混入零值会错报 29.3 并压掉趋势。
	if !contains(f.Evidence[1], "后段均值=88.0") {
		t.Fatalf("uncollected samples must be excluded from mean: %v", f.Evidence)
	}
}

func TestDiagnoseMemTrendSkippedWhenWindowUncollected(t *testing.T) {
	// 后段窗口全为未采集（零值）样本：跳过内存趋势，绝不捏造。
	samples := []HostMetricSample{
		mkMetricSample(8<<30, 30), mkMetricSample(8<<30, 31), mkMetricSample(8<<30, 32),
		mkMetricSample(0, 0), mkMetricSample(0, 0), mkMetricSample(0, 0),
	}
	fs, _ := DiagnosePerformance(DiagnoseInput{NodeID: "n1", RecentHeartbeats: samples})
	if findingByID(fs, "trend_mem_rising") != nil {
		t.Fatalf("must skip memory trend when last window uncollected: %+v", fs)
	}
	// 前段窗口全为未采集样本：同样跳过，不制造从假 0 起步的上升趋势。
	samples2 := []HostMetricSample{
		mkMetricSample(0, 0), mkMetricSample(0, 0), mkMetricSample(0, 0),
		mkMetricSample(8<<30, 88), mkMetricSample(8<<30, 90), mkMetricSample(8<<30, 92),
	}
	fs2, _ := DiagnosePerformance(DiagnoseInput{NodeID: "n1", RecentHeartbeats: samples2})
	if findingByID(fs2, "trend_mem_rising") != nil {
		t.Fatalf("must skip memory trend when first window uncollected: %+v", fs2)
	}
}

func TestDiagnoseEvidenceAlwaysNonEmptyAndReal(t *testing.T) {
	snap := healthySnapshot()
	snap.AggregateCPU.BusyPct = 99
	snap.MemoryPressure.MemUsedPct = 99
	snap.NetworkPerf.RetransPct = 9
	snap.NetworkPerf.OutSegsPerSec = 100
	snap.Disks = append(snap.Disks, protocol.DiskPerfStat{Name: "sdb", Kind: "disk", UtilPct: 99, AwaitMs: 80, InFlight: 40, SaturationLevel: "critical"})
	fs, _ := DiagnosePerformance(DiagnoseInput{Snapshot: snap, WebServices: []protocol.WebSvcMetric{
		{ID: "x", Kind: protocol.WebSvcKindPHPFPM, Name: "fpm", Status: "degraded", StatusSource: "process_probe", ListenQueue: 3},
	}})
	if len(fs) == 0 {
		t.Fatal("expected findings")
	}
	for _, f := range fs {
		if len(f.Evidence) == 0 {
			t.Fatalf("finding %s has no evidence", f.ID)
		}
		if f.Severity != "critical" && f.Severity != "warning" && f.Severity != "info" {
			t.Fatalf("finding %s bad severity %q", f.ID, f.Severity)
		}
		if f.Title == "" || f.Summary == "" {
			t.Fatalf("finding %s missing title/summary", f.ID)
		}
	}
}

func TestDiagnoseFindingsSerializeNonNullArrays(t *testing.T) {
	// Empty healthy report must serialize findings as [] (not null).
	emptyFs, _ := DiagnosePerformance(DiagnoseInput{NodeID: "n1", Snapshot: healthySnapshot()})
	rawEmpty, err := json.Marshal(emptyFs)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawEmpty) != "[]" {
		t.Fatalf("empty findings JSON = %s, want []", rawEmpty)
	}

	// Finding without culprits (e.g. TCP retrans) must serialize culprits as [] (not null).
	snap := healthySnapshot()
	snap.NetworkPerf.RetransPct = 4.0
	snap.NetworkPerf.OutSegsPerSec = 50
	fs, _ := DiagnosePerformance(DiagnoseInput{NodeID: "n1", Snapshot: snap})
	f := findingByID(fs, "network_tcp_retrans_critical")
	if f == nil {
		t.Fatal("expected network_tcp_retrans_critical finding")
	}
	if f.Evidence == nil || f.Culprits == nil || f.Suggestions == nil {
		t.Fatalf("finding slices must never be nil: %+v", *f)
	}
	rawFinding, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawFinding), ":null") {
		t.Fatalf("finding JSON contains null array: %s", rawFinding)
	}
}

func contains(s, sub string) bool {
	return strings.Contains(s, sub)
}

// S5 接线：DiagnosePerformance 必须把 AI 网关骤升×加速卡压力关联纳入统一排序与
// overall severity（category=ai）。
func TestDiagnoseAIGatewayCorrelationWired(t *testing.T) {
	ev := aiGatewayEvidence{
		NodeID: "n1", ServiceID: "manual:gw-1", ServiceName: "DeepSeek Gateway",
		CurrentRequests: 200, CurrentErrors: 20, BaselineRequests: 200, BaselineErrors: 2,
		FromUnix: 1700000000 - 300, ToUnix: 1700000000, LastSampleUnix: 1700000000, CoveragePct: 100, BaselineCoveragePct: 100,
	}
	accs := []acceleratorEvidence{
		{NodeID: "n1", Vendor: "nvidia", Index: 0, Timestamp: 1700000000 - 30, MemUsedMB: 62000, MemTotalMB: 64000, TempC: 70},
		{NodeID: "n1", Vendor: "nvidia", Index: 1, Timestamp: 1700000000 - 15, MemUsedMB: 61952, MemTotalMB: 64000, TempC: 71},
	}
	fs, sev := DiagnosePerformance(DiagnoseInput{NodeID: "n1", Snapshot: healthySnapshot(), NowUnix: 1700000000, AIGateways: []aiGatewayEvidence{ev}, Accelerators: accs})
	assertSeveritySorted(t, fs)
	f := findingByID(fs, "ai_gateway_accelerator_pressure:manual:gw-1")
	if f == nil || f.Category != "ai" || f.Severity != "warning" || sev != "warning" {
		t.Fatalf("expected wired ai warning finding, got %+v sev=%q", fs, sev)
	}
}
