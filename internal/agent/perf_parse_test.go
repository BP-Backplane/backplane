package agent

// Parser tests for the perf deep-snapshot module (P2 task 2). Deliberately
// build-tag-free so the parsing logic is exercised identically on Linux CI and
// on macOS/Windows developer machines. The Linux-only sampler/handler logic is
// covered separately in perf_linux_test.go.

import (
	"strings"
	"testing"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

const sampleProcStat = `cpu  1000 50 300 8000 400 10 120 30
cpu0 500 20 150 4000 200 5 60 15
cpu1 300 20 100 3800 100 3 30 10
cpu10 100 5 20 1900 50 1 10 3
intr 9000 1 2 3
ctxt 50000
btime 1700000000
processes 500
procs_running 3
procs_blocked 7
softirq 10000 0 0
`

func TestParseProcStatAllCores(t *testing.T) {
	stats, ok := ParseProcStatAllCores(sampleProcStat)
	if !ok {
		t.Fatal("expected ok=true for valid /proc/stat")
	}
	if len(stats.cores) != 4 {
		t.Fatalf("expected 4 cpu lines (aggregate+3 cores), got %d", len(stats.cores))
	}
	agg, ok := stats.cores["cpu"]
	if !ok || agg.user != 1000 || agg.nice != 50 || agg.system != 300 ||
		agg.idle != 8000 || agg.iowait != 400 || agg.irq != 10 || agg.softirq != 120 || agg.steal != 30 {
		t.Fatalf("aggregate cpu mismatch: %+v", agg)
	}
	c10, ok := stats.cores["cpu10"]
	if !ok || c10.user != 100 || c10.steal != 3 {
		t.Fatalf("cpu10 mismatch: %+v", c10)
	}
	if stats.ctxt != 50000 || stats.intr != 9000 || stats.running != 3 || stats.blocked != 7 {
		t.Fatalf("global counters mismatch: %+v", stats)
	}
	// Non-cpu lines must not leak into cores.
	for id := range stats.cores {
		if !isCPUNumberLine(id) && id != "cpu" {
			t.Fatalf("unexpected core key %q", id)
		}
	}
}

func TestParseProcStatAllCoresInvalid(t *testing.T) {
	if _, ok := ParseProcStatAllCores("intr 1 2\nctxt 5\n"); ok {
		t.Fatal("expected ok=false when no aggregate cpu line exists (never fabricate)")
	}
	if _, ok := ParseProcStatAllCores(""); ok {
		t.Fatal("expected ok=false for empty content")
	}
}

func TestBuildCoreCPUStatsPercentagesAndAnomalies(t *testing.T) {
	prev := perfRawStat{cores: map[string]perfRawCPUCounters{
		"cpu":  {user: 0, nice: 0, system: 0, idle: 0, iowait: 0, irq: 0, softirq: 0, steal: 0},
		"cpu0": {idle: 0, iowait: 0},
	}}
	cur := perfRawStat{cores: map[string]perfRawCPUCounters{
		// aggregate delta = 1000 ticks: user 200, system 100, idle 600, iowait 100
		"cpu": {user: 200, system: 100, idle: 600, iowait: 100},
		// cpu0 delta = 100 ticks, 95 busy -> saturated
		"cpu0": {user: 50, system: 45, idle: 5},
	}}
	agg, perCore := buildCoreCPUStats(prev, cur, 10) // 10s * 100Hz = 1000 ticks
	if agg == nil || agg.CoreID != "cpu" {
		t.Fatal("expected aggregate core")
	}
	if agg.UserPct != 20 || agg.SystemPct != 10 || agg.IdlePct != 60 || agg.IowaitPct != 10 || agg.BusyPct != 30 {
		t.Fatalf("aggregate percentages wrong: %+v", agg)
	}
	if len(perCore) != 1 || perCore[0].CoreID != "cpu0" {
		t.Fatalf("per-core mismatch: %+v", perCore)
	}
	sat := perCore[0].BusyPct >= 90
	hasSat := false
	for _, a := range perCore[0].Anomalies {
		if a == perfAnomalySaturated {
			hasSat = true
		}
	}
	if !sat || !hasSat {
		t.Fatalf("cpu0 busy=%.1f anomalies=%v expected single_core_saturated", perCore[0].BusyPct, perCore[0].Anomalies)
	}
}

func TestBuildCoreCPUStatsAnomalyThresholds(t *testing.T) {
	// iowait 25%, softirq 20%, steal 12% of a 1000-tick delta.
	proto := &protocol.CoreCPUStat{UserPct: 5, SystemPct: 5, IdlePct: 43, IowaitPct: 25, SoftirqPct: 20, StealPct: 12, BusyPct: 32}
	anoms := coreCPUAnomalies("cpu3", proto)
	for _, want := range []string{perfAnomalyHighIOWait, perfAnomalyHighSoftirq, perfAnomalyHighSteal} {
		found := false
		for _, a := range anoms {
			if a == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected anomaly %q in %v", want, anoms)
		}
	}
	// Aggregate cores must never get single_core_saturated even at busy >= 90.
	agg := &protocol.CoreCPUStat{BusyPct: 95}
	for _, a := range coreCPUAnomalies("cpu", agg) {
		if a == perfAnomalySaturated {
			t.Fatal("aggregate must not carry single_core_saturated")
		}
	}
}

func TestBuildCoreCPUStatsNoDataNeverFabricates(t *testing.T) {
	if agg, perCore := buildCoreCPUStats(perfRawStat{}, perfRawStat{}, 1.0); agg != nil || perCore != nil {
		t.Fatal("expected nil results when no snapshots exist")
	}
	// Zero tick delta (idle box or same read twice) must be skipped, not zero-fill.
	same := perfRawStat{cores: map[string]perfRawCPUCounters{"cpu": {user: 10, idle: 90}}}
	if agg, _ := buildCoreCPUStats(same, same, 1.0); agg != nil {
		t.Fatal("expected nil aggregate when counters did not advance")
	}
}

const sampleSoftirqs = `                    CPU0       CPU1
          NET_RX    10000    20000
          NET_TX     5000     6000
           BLOCK     1000     1500
           TIMER    50000    60000
         TASKLET     2000     3000
             RCU    80000    90000
           SCHED    10000    12000
            HIFI        1        2
`

func TestParseProcSoftirqs(t *testing.T) {
	parsed := ParseProcSoftirqs(sampleSoftirqs)
	for _, kind := range []string{"NET_RX", "NET_TX", "BLOCK", "TIMER", "TASKLET", "RCU", "SCHED", "HIFI"} {
		counts, ok := parsed[kind]
		if !ok {
			t.Fatalf("missing kind %q", kind)
		}
		if len(counts) != 2 {
			t.Fatalf("kind %q: expected 2 cores, got %d", kind, len(counts))
		}
	}
	if parsed["NET_RX"]["CPU0"] != 10000 || parsed["TIMER"]["CPU1"] != 60000 {
		t.Fatalf("counters mismatch: %+v", parsed["NET_RX"])
	}
	if empty := ParseProcSoftirqs(""); len(empty) != 0 {
		t.Fatalf("empty content must yield empty map, got %d kinds", len(empty))
	}
}

func TestBuildSoftirqDeltaRates(t *testing.T) {
	prev := ParseProcSoftirqs(sampleSoftirqs)
	cur := ParseProcSoftirqs(strings.ReplaceAll(sampleSoftirqs,
		"NET_RX    10000    20000", "NET_RX    11000    20500"))
	delta := buildSoftirqDelta(prev, cur, 2.0, 1717000000)
	if delta == nil || len(delta.PerCore) != 2 {
		t.Fatalf("delta mismatch: %+v", delta)
	}
	if delta.CollectedAtUnix != 1717000000 {
		t.Fatalf("collectedAt mismatch: %d", delta.CollectedAtUnix)
	}
	cpu0 := delta.PerCore[0]
	if cpu0.CoreID != "CPU0" {
		t.Fatalf("expected CPU0 first, got %q", cpu0.CoreID)
	}
	if cpu0.NetRxPerSec != 500 { // (11000-10000)/2s
		t.Fatalf("NET_RX rate wrong: %v", cpu0.NetRxPerSec)
	}
	if cpu0.TimerPerSec != 0 { // unchanged between samples -> 0
		t.Fatalf("TIMER rate wrong: %v", cpu0.TimerPerSec)
	}
	if cpu0.BlockPerSec != 0 {
		t.Fatalf("BLOCK should be unchanged -> 0, got %v", cpu0.BlockPerSec)
	}
	// Total is the sum of the seven surfaced kinds.
	if cpu0.TotalPerSec != cpu0.NetRxPerSec+cpu0.TimerPerSec+cpu0.BlockPerSec+cpu0.SchedPerSec+cpu0.RcuPerSec+cpu0.TaskletPerSec+cpu0.NetTxPerSec {
		t.Fatalf("total rate mismatch: %+v", cpu0)
	}
}

const samplePSI = `some avg10=1.55 avg60=2.10 avg300=1.80 total=1234567
full avg10=0.30 avg60=0.50 avg300=0.40 total=234567
`

func TestParsePSIContent(t *testing.T) {
	// some-line content
	someRaw := "some avg10=1.55 avg60=2.10 avg300=1.80 total=1234567\n"
	m, ok := ParsePSIContent(someRaw)
	if !ok || m.Avg10 != 1.55 || m.Avg60 != 2.1 || m.Avg300 != 1.8 || m.TotalUs != 1234567 {
		t.Fatalf("some-line mismatch: %+v ok=%v", m, ok)
	}
	fullRaw := "full avg10=0.30 avg60=0.50 avg300=0.40 total=234567\n"
	mf, ok := ParsePSIContent(fullRaw)
	if !ok || mf.Avg10 != 0.3 || mf.TotalUs != 234567 {
		t.Fatalf("full-line mismatch: %+v ok=%v", mf, ok)
	}
	// Full file: ParsePSIContent aggregates all lines; last one wins per field.
	mAll, ok := ParsePSIContent(samplePSI)
	if !ok || mAll.TotalUs != 234567 {
		t.Fatalf("full file mismatch: %+v", mAll)
	}
	// Unavailable: empty or garbage content must report ok=false (nil pointers downstream).
	if _, ok := ParsePSIContent(""); ok {
		t.Fatal("expected ok=false for empty PSI content")
	}
	if _, ok := ParsePSIContent("bogus line\nno avg keys\n"); ok {
		t.Fatal("expected ok=false for unrecognizable PSI content")
	}
}

func TestParsePSIStatsNoFabrication(t *testing.T) {
	st := ParsePSIStats("", "", "", "", "", "")
	if st.Available {
		t.Fatal("expected Available=false when all PSI files missing")
	}
	if st.CPUSome != nil || st.CPUFull != nil || st.IOSome != nil ||
		st.IOFull != nil || st.MemSome != nil || st.MemFull != nil {
		t.Fatal("expected nil pointers when PSI unavailable")
	}
	// Partial availability: only io present.
	st = ParsePSIStats("", "", "some avg10=9.0 avg60=9.0 avg300=9.0 total=5", "", "", "")
	if !st.Available || st.IOSome == nil || st.IOSome.Avg10 != 9.0 {
		t.Fatalf("partial PSI mismatch: %+v", st)
	}
	if st.CPUSome != nil || st.MemFull != nil || st.CPUFull != nil {
		t.Fatal("expected nil pointers for missing PSI groups")
	}
}

func TestParseProcMeminfoAll(t *testing.T) {
	content := `MemTotal:       16384 kB
MemFree:         2048 kB
MemAvailable:    8192 kB
Buffers:         1024 kB
Cached:          4096 kB
SwapTotal:        4096 kB
SwapFree:        2048 kB
`
	info := ParseProcMeminfoAll(content)
	if !info.ok || info.memTotal != 16384*1024 {
		t.Fatalf("memTotal mismatch: %+v", info)
	}
	if info.memAvailable != 8192*1024 {
		t.Fatalf("MemAvailable should take priority: %+v", info)
	}
	// used = 16384-8192 = 8192 -> 50%
	if info.memUsedPct != 50 {
		t.Fatalf("usedPct expected 50, got %v", info.memUsedPct)
	}
	if !info.hasSwap || info.swapTotal != 4096*1024 || info.swapFree != 2048*1024 {
		t.Fatalf("swap mismatch: %+v", info)
	}
	// Fallback path without MemAvailable: free+buffers+cached = 2048+1024+4096 = 7168 kB.
	noAvail := `MemTotal:       16384 kB
MemFree:         2048 kB
Buffers:         1024 kB
Cached:          4096 kB
`
	info2 := ParseProcMeminfoAll(noAvail)
	if !info2.ok || info2.memAvailable != (2048+1024+4096)*1024 {
		t.Fatalf("fallback availability mismatch: %+v", info2)
	}
	// Missing MemTotal -> ok=false.
	if info3 := ParseProcMeminfoAll("MemFree: 1 kB\n"); info3.ok {
		t.Fatal("expected ok=false without MemTotal")
	}
}

func TestParseProcVmstatSwap(t *testing.T) {
	in, out, ok := ParseProcVmstatSwap("pswpin 1234\npswpout 5678\nother 9\n")
	if !ok || in != 1234 || out != 5678 {
		t.Fatalf("vmstat swap mismatch: in=%d out=%d ok=%v", in, out, ok)
	}
	if _, _, ok := ParseProcVmstatSwap("pgpgin 1\n"); ok {
		t.Fatal("expected ok=false when swap counters absent")
	}
}

func TestBuildMemPressureStatsSwapRates(t *testing.T) {
	info := perfMemInfo{memTotal: 2048, memAvailable: 1024, memUsedPct: 50, swapTotal: 1024, swapFree: 512, hasSwap: true, ok: true}
	st := buildMemPressureStats(info, 100, 200, 500, 900, 4.0)
	if st.PswpinPerSec != 25 || st.PswpoutPerSec != 100 {
		t.Fatalf("swap rates wrong: %+v", st)
	}
	if st.SwapTotalBytes != 1024 || st.SwapFreeBytes != 512 || st.MemUsedPct != 50 {
		t.Fatalf("static fields wrong: %+v", st)
	}
	// Counter regression (reboot/reset) must not produce negative or wild rates.
	st = buildMemPressureStats(info, 900, 100, 900, 100, 1.0)
	if st.PswpinPerSec != 0 || st.PswpoutPerSec != 0 {
		t.Fatalf("counter reset must yield 0 rates: %+v", st)
	}
}

const sampleSNMP = `Ip: Forwarding DefaultTTL
Icmp: InMsgs
Tcp: RtoAlgorithm RtoMin MaxSeg RetransSegs OutSegs
Tcp: 1 200 65400 450 900000
Udp: InDatagrams
`

func TestParseProcNetSnmpTCP(t *testing.T) {
	retrans, out, ok := ParseProcNetSnmpTCP(sampleSNMP)
	if !ok || retrans != 450 || out != 900000 {
		t.Fatalf("snmp tcp mismatch: retrans=%d out=%d ok=%v", retrans, out, ok)
	}
	if _, _, ok := ParseProcNetSnmpTCP("Ip: Forwarding\n"); ok {
		t.Fatal("expected ok=false when Tcp lines absent")
	}
}

func TestParseProcNetTCPStates(t *testing.T) {
	v4 := `  sl  local_address rem_address   st tx_queue
   0: 0100007F:C350 00000000:0000 0A *:*
   1: 0100007F:0050 0246AC14:D431 01 *:*
   2: 0100007F:0050 0346AC15:D432 06 *:*
   3: 0100007F:0051 0446AC16:D433 08 *:*
`
	v6 := `   0: 00000000000000000000000000000000:1F90 00000000000000000000000000000000:0 01
   1: 00000000000000000000000000000000:1F91 00000000000000000000000000000000:0 06
`
	est, tw, cw := ParseProcNetTCPStates(v4, v6)
	if est != 2 || tw != 2 || cw != 1 {
		t.Fatalf("state counts wrong: est=%d tw=%d cw=%d", est, tw, cw)
	}
	if est2, tw2, cw2 := ParseProcNetTCPStates("", ""); est2 != 0 || tw2 != 0 || cw2 != 0 {
		t.Fatal("empty input must yield zero counts, never fabricated states")
	}
}

func TestBuildNetworkPerfCounters(t *testing.T) {
	prevNet := map[string]NetInterfaceStat{
		"eth0": {Name: "eth0", RxDrop: 10, TxDrop: 5, RxErrs: 1, TxErrs: 2},
		"lo":   {Name: "lo", RxDrop: 999},
	}
	curNet := map[string]NetInterfaceStat{
		"eth0": {Name: "eth0", RxDrop: 20, TxDrop: 5, RxErrs: 1, TxErrs: 12},
		"lo":   {Name: "lo", RxDrop: 1000},
	}
	st := buildNetworkPerfCounters(100, 145, 1000, 10000, true, 12, 3, 1, prevNet, curNet, true, 1.0)
	if st.OutSegsPerSec != 9000 || st.RetransSegsPerSec != 45 {
		t.Fatalf("snmp rates wrong: %+v", st)
	}
	// retransPct = 45 / (10000-1000) * 100 = 0.45
	if st.RetransPct < 0.4 || st.RetransPct > 0.5 {
		t.Fatalf("retransPct wrong: %v", st.RetransPct)
	}
	if st.RxDropPerSec != 10 || st.TxDropPerSec != 0 || st.TxErrPerSec != 10 {
		t.Fatalf("netdev rates wrong: %+v", st)
	}
	if st.TcpEstablished != 12 || st.TcpTimeWait != 3 || st.TcpCloseWait != 1 {
		t.Fatalf("tcp state fields wrong: %+v", st)
	}
	// Without a physical device, drop/err accumulation must stay zero.
	st2 := buildNetworkPerfCounters(0, 0, 0, 0, false, 0, 0, 0, prevNet, curNet, false, 1.0)
	if st2.RxDropPerSec != 0 || st2.TxErrPerSec != 0 {
		t.Fatalf("no-phys must not accumulate drop/err: %+v", st2)
	}
}

func TestPerfDiskSaturationLevel(t *testing.T) {
	cases := []struct {
		util     float64
		inFlight uint64
		await    float64
		want     string
	}{
		{95, 0, 0, perfDiskSatCritical},
		{94.9, 32, 50, perfDiskSatCritical}, // in-flight >= 32 AND await >= 50
		{94.9, 31, 100, perfDiskSatHigh},    // in-flight below threshold, await high
		{80, 0, 19.9, perfDiskSatHigh},
		{79.9, 0, 20, perfDiskSatHigh},
		{50, 4, 19.9, perfDiskSatNone},
		{0, 0, 0, perfDiskSatNone},
	}
	for _, c := range cases {
		if got := perfDiskSaturationLevel(c.util, c.inFlight, c.await); got != c.want {
			t.Fatalf("saturation(util=%v, inflight=%d, await=%v) = %q, want %q", c.util, c.inFlight, c.await, got, c.want)
		}
	}
}

func TestBuildDiskPerfStats(t *testing.T) {
	stats := []DiskIOStat{
		{Name: "sda", Kind: "disk", UtilPct: 96, InFlight: 1},
		{Name: "nvme0n1", Kind: "disk", AwaitMs: 25},
		{Name: "vdb", Kind: "raid", UtilPct: 10, AwaitMs: 0.5},
	}
	out := buildDiskPerfStats(stats)
	if len(out) != 3 {
		t.Fatalf("expected 3 devices, got %d", len(out))
	}
	if out[0].SaturationLevel != perfDiskSatCritical {
		t.Fatalf("sda should be critical: %+v", out[0])
	}
	if out[1].SaturationLevel != perfDiskSatHigh {
		t.Fatalf("nvme0n1 should be high: %+v", out[1])
	}
	if out[2].SaturationLevel != perfDiskSatNone || out[2].Kind != "raid" {
		t.Fatalf("vdb should be none/raid: %+v", out[2])
	}
}

const samplePIDStat = `1234 (my proc (naughty) name) S 1 1234 0 0 -1 4194560 100 0 5 0 350 120 0 0 20 0 8 0 987654 123456789 456 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 5 0 0 0 0 0`

func TestParseProcPidStatWchan(t *testing.T) {
	st, ok := ParseProcPidStatWchan(samplePIDStat)
	if !ok {
		t.Fatal("expected parse ok")
	}
	if st.ppid != 1 {
		t.Fatalf("ppid mismatch: %d", st.ppid)
	}
	if st.state != 'S' {
		t.Fatalf("state mismatch: %q", st.state)
	}
	if st.utime != 350 || st.stime != 120 {
		t.Fatalf("cpu ticks mismatch: %+v", st)
	}
	if st.startTime != 987654 {
		t.Fatalf("starttime mismatch: %d", st.startTime)
	}
	// D-state process
	dst, ok := ParseProcPidStatWchan(strings.Replace(samplePIDStat, ") S 1", ") D 1", 1))
	if !ok || dst.state != 'D' {
		t.Fatalf("D-state parse mismatch: %+v ok=%v", dst, ok)
	}
	// Garbage
	if _, ok := ParseProcPidStatWchan("garbage"); ok {
		t.Fatal("expected ok=false for garbage stat content")
	}
}

func TestParseProcPIDCmdline(t *testing.T) {
	if got := ParseProcPIDCmdline("/usr/sbin/nginx\x00-g\x00daemon off\x00", ""); got != "/usr/sbin/nginx -g daemon off" {
		t.Fatalf("cmdline mismatch: %q", got)
	}
	// Kernel threads: empty cmdline falls back to comm.
	if got := ParseProcPIDCmdline("", "(kworker/0:1)"); got != "[kworker/0:1]" {
		t.Fatalf("comm fallback mismatch: %q", got)
	}
	if got := ParseProcPIDCmdline("", ""); got != "unknown" {
		t.Fatalf("empty fallback mismatch: %q", got)
	}
}

func TestBuildPerfProcessItems(t *testing.T) {
	prev := map[int]perfPIDSnapshot{
		7: {startTime: 100, command: "fio", state: 'R', readBytes: 0, writeBytes: 0},
		8: {startTime: 100, command: "old", state: 'R', readBytes: 50, writeBytes: 50},
	}
	cur := map[int]perfPIDSnapshot{
		7:  {startTime: 100, command: "fio", state: 'D', readBytes: 4096, writeBytes: 2048, wchan: "io_schedule"},
		8:  {startTime: 200, command: "new", state: 'R', readBytes: 99999, writeBytes: 99999}, // PID reused: startTime differs
		9:  {startTime: 100, command: "sleepy", state: 'S'},
		10: {startTime: 100, command: "tophog", state: 'R'},
	}
	cpuPct := map[int]float64{7: 5, 9: 0, 10: 88.8}
	dState, topCPU, topIO := buildPerfProcessItems(prev, cur, cpuPct, 2.0)
	if len(dState) != 1 || dState[0].Pid != 7 || dState[0].Wchan != "io_schedule" {
		t.Fatalf("D-state mismatch: %+v", dState)
	}
	if dState[0].State != "D" {
		t.Fatalf("state field mismatch: %+v", dState[0])
	}
	// topIO: only pid 7 has valid IO delta (pid 8 PID-reused, pid 9/10 no IO).
	if len(topIO) != 1 || topIO[0].Pid != 7 {
		t.Fatalf("topIO mismatch: %+v", topIO)
	}
	if topIO[0].ReadBps != 2048 || topIO[0].WriteBps != 1024 {
		t.Fatalf("IO rates wrong: %+v", topIO[0])
	}
	// topCPU: pid 10 leads; pid 8's rates stay zero (PID reuse guard).
	if len(topCPU) == 0 || topCPU[0].Pid != 10 {
		t.Fatalf("topCPU ordering wrong: %+v", topCPU)
	}
	for _, it := range topCPU {
		if it.Pid == 8 && (it.ReadBps > 0 || it.WriteBps > 0) {
			t.Fatal("PID-reused process must not get fabricated IO rates")
		}
	}
}

func TestBuildPerfProcessItemsEmpty(t *testing.T) {
	dState, topCPU, topIO := buildPerfProcessItems(nil, nil, nil, 1.0)
	if len(dState) != 0 || len(topCPU) != 0 || len(topIO) != 0 {
		t.Fatal("expected empty lists, not nil-fabricated entries")
	}
}

func TestCPUCoreSortKeyNumericOrder(t *testing.T) {
	// Numeric ordering: cpu0 < cpu1 < cpu2 < cpu10.
	if cpuCoreSortKey("cpu10") <= cpuCoreSortKey("cpu2") {
		t.Fatal("cpu10 must sort after cpu2")
	}
	if cpuCoreSortKey("cpu1") >= cpuCoreSortKey("cpu2") {
		t.Fatal("cpu1 must sort before cpu2")
	}
}
