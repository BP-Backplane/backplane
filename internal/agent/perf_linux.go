//go:build linux

// Linux deep-perf collector for the perf_deep_snapshot master command (P2 task
// 2). Everything here reads real procfs data; whenever a source is missing or
// unreadable the corresponding snapshot field stays nil (PSI pointers) or the
// section is skipped, with a human-readable entry in Warnings — never
// fabricated values.
package agent

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// perfInitInterval is the short sampling gap used on the first deep-snapshot
// call so rates are real from the very first response instead of all-zero.
// 200ms is comfortably inside the 20s action timeout.
const perfInitInterval = 200 * time.Millisecond

// perfRawSample bundles one full raw reading of every procfs source used by
// the deep-snapshot module. prev/cur pairs of these structs drive all rate
// computation; a source that could not be read stays zero/nil inside the
// sample and downstream sections degrade gracefully.
type perfRawSample struct {
	stat       perfRawStat
	statOK     bool
	softirqs   perfRawSoftirqs
	vmIn       uint64
	vmOut      uint64
	retrans    uint64
	outSegs    uint64
	snmpOK     bool
	net        map[string]NetInterfaceStat
	disk       map[string]rawDiskCounter
	blockKinds map[string]string
	proc       map[int]perfPIDSnapshot
	hasPhys    bool
}

// perfSampler keeps the previous raw sample so consecutive perf_deep_snapshot
// calls can compute true rates. One mutex covers the whole collection to
// serialize concurrent master requests (handlers must be concurrency-safe;
// rates require paired prev/cur reads).
type perfSampler struct {
	mu       sync.Mutex
	havePrev bool
	prevTime time.Time
	prev     perfRawSample
}

var perfDeepSampler = &perfSampler{}

// ---- platform file readers ----

// readPerfFile reads a procfs/sysfs file; ok=false when missing/unreadable
// (callers degrade gracefully, never fabricate).
func readPerfFile(path string) (content string, ok bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return string(data), true
}

// minU64 returns the smaller of two values (used to bound counter deltas
// against wraps before dividing by the interval).
func minU64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

// hasPhysicalNetDevice reports whether /sys/class/net contains at least one
// device with a backing driver directory (the same criterion sumNetRateDelta
// uses to decide which interfaces are physical).
func hasPhysicalNetDevice() bool {
	entries, err := os.ReadDir("/sys/class/net")
	if err != nil {
		return false
	}
	for _, e := range entries {
		name := e.Name()
		if name == "lo" || isVirtualBridgeOrVeth(name) {
			continue
		}
		if _, err := os.Stat("/sys/class/net/" + name + "/device"); err == nil {
			return true
		}
	}
	return false
}

// perfTakeRawSample reads every raw source once, producing a coherent sample.
// Must be called with perfDeepSampler.mu held when used as prev/cur state.
func perfTakeRawSample() perfRawSample {
	var s perfRawSample
	s.softirqs = perfRawSoftirqs{}
	if raw, ok := readPerfFile("/proc/stat"); ok {
		s.stat, s.statOK = ParseProcStatAllCores(raw)
	}
	if raw, ok := readPerfFile("/proc/softirqs"); ok {
		s.softirqs = ParseProcSoftirqs(raw)
	}
	if raw, ok := readPerfFile("/proc/vmstat"); ok {
		s.vmIn, s.vmOut, _ = ParseProcVmstatSwap(raw)
	}
	if raw, ok := readPerfFile("/proc/net/snmp"); ok {
		s.retrans, s.outSegs, s.snmpOK = ParseProcNetSnmpTCP(raw)
	}
	if raw, ok := readPerfFile("/proc/net/dev"); ok {
		s.net = make(map[string]NetInterfaceStat, 8)
		for _, iface := range ParseProcNetDev(raw) {
			s.net[iface.Name] = iface
		}
	}
	s.blockKinds = listMonitoredBlockDevices()
	if raw, ok := readPerfFile("/proc/diskstats"); ok && len(s.blockKinds) > 0 {
		s.disk = ParseProcDiskstats(raw, s.blockKinds)
	}
	now := time.Now()
	s.proc, s.hasPhys = perfScanProcesses(now)
	return s
}

// ---- snapshot collection ----

// collectPerfSnapshot builds one deep snapshot from live procfs data, pairing
// it with the sampler's previous raw sample to derive all rates.
func collectPerfSnapshot(ctx context.Context) protocol.PerfSnapshot {
	perfDeepSampler.mu.Lock()
	defer perfDeepSampler.mu.Unlock()

	// First call on this sampler: store a baseline and sleep briefly so the
	// very first response already carries real percentages and rates instead
	// of all-zero deltas. The wait aborts promptly on ctx cancellation.
	if !perfDeepSampler.havePrev {
		perfDeepSampler.prev = perfTakeRawSample()
		perfDeepSampler.prevTime = time.Now()
		select {
		case <-time.After(perfInitInterval):
		case <-ctx.Done():
		}
		perfDeepSampler.havePrev = true
	}

	now := time.Now()
	snap := protocol.PerfSnapshot{
		PlatformSupported: true,
		CollectedAtUnix:   now.Unix(),
		PerCoreCPU:        []protocol.CoreCPUStat{},
		Disks:             []protocol.DiskPerfStat{},
		DStateProcesses:   []protocol.ProcessPerfItem{},
		TopCPUProcesses:   []protocol.ProcessPerfItem{},
		TopIOProcesses:    []protocol.ProcessPerfItem{},
	}

	// --- current raw samples (read together so prev/cur pair stays coherent) ---
	cur := perfTakeRawSample()
	prev := perfDeepSampler.prev
	var dtSec float64
	if now.After(perfDeepSampler.prevTime) {
		dtSec = now.Sub(perfDeepSampler.prevTime).Seconds()
	}

	// --- CPU percentages + anomaly tags ---
	if cur.statOK {
		aggregate, perCore := buildCoreCPUStats(prev.stat, cur.stat, dtSec)
		snap.AggregateCPU = aggregate
		snap.PerCoreCPU = perCore
		if dtSec > 0 {
			snap.ProcCounters = &protocol.ProcStatusCounters{
				CtxtPerSec:   perfRateDelta(prev.stat.ctxt, cur.stat.ctxt, dtSec),
				IntrPerSec:   perfRateDelta(prev.stat.intr, cur.stat.intr, dtSec),
				ProcsRunning: int(cur.stat.running),
				ProcsBlocked: int(cur.stat.blocked),
			}
		}
	} else {
		snap.Warnings = append(snap.Warnings, "unavailable: /proc/stat 缺失或不可读")
	}

	// --- softirq rates ---
	if s := buildSoftirqDelta(prev.softirqs, cur.softirqs, dtSec, snap.CollectedAtUnix); s != nil && len(s.PerCore) > 0 {
		snap.Softirqs = s
	} else if len(cur.softirqs) == 0 {
		snap.Warnings = append(snap.Warnings, "unavailable: /proc/softirqs 缺失或不可读")
	}

	// --- PSI (per-file graceful degradation; each file holds a "some" and a "full" line) ---
	var cpuSome, cpuFull, ioSome, ioFull, memSome, memFull string
	if raw, ok := readPerfFile("/proc/pressure/cpu"); ok {
		cpuSome, cpuFull = splitPSILines(raw)
	}
	if raw, ok := readPerfFile("/proc/pressure/io"); ok {
		ioSome, ioFull = splitPSILines(raw)
	}
	if raw, ok := readPerfFile("/proc/pressure/memory"); ok {
		memSome, memFull = splitPSILines(raw)
	}
	snap.PSI = ParsePSIStats(cpuSome, cpuFull, ioSome, ioFull, memSome, memFull)
	if !snap.PSI.Available {
		snap.Warnings = append(snap.Warnings, "unavailable: PSI 不可用（内核未开启 CONFIG_PSI 或 /proc/pressure 不可读）")
	}

	// --- memory / swap pressure ---
	if memRaw, ok := readPerfFile("/proc/meminfo"); ok {
		memInfo := ParseProcMeminfoAll(memRaw)
		if memInfo.ok {
			snap.MemoryPressure = buildMemPressureStats(memInfo,
				prev.vmIn, cur.vmIn, prev.vmOut, cur.vmOut, dtSec)
		} else {
			snap.Warnings = append(snap.Warnings, "unavailable: /proc/meminfo 缺少 MemTotal")
		}
	} else {
		snap.Warnings = append(snap.Warnings, "unavailable: /proc/meminfo 缺失或不可读")
	}

	// --- network perf ---
	tcp4, _ := readPerfFile("/proc/net/tcp")
	tcp6, _ := readPerfFile("/proc/net/tcp6")
	established, timeWait, closeWait := ParseProcNetTCPStates(tcp4, tcp6)
	netPrev := prev.net
	if netPrev == nil {
		netPrev = map[string]NetInterfaceStat{}
	}
	if cur.net != nil {
		snap.NetworkPerf = buildNetworkPerfCounters(
			prev.retrans, cur.retrans, prev.outSegs, cur.outSegs, cur.snmpOK,
			established, timeWait, closeWait,
			netPrev, cur.net, cur.hasPhys, dtSec)
	} else {
		snap.Warnings = append(snap.Warnings, "unavailable: /proc/net/dev 缺失或不可读")
	}

	// --- disks (reuse frozen buildDiskIOStats; never fabricate a device list) ---
	if len(cur.disk) > 0 {
		ioStats := buildDiskIOStats(prev.disk, cur.disk, cur.blockKinds, dtSec)
		snap.Disks = buildDiskPerfStats(ioStats)
	}

	// --- processes: D-state (wchan), top CPU, top IO ---
	if len(cur.proc) > 0 {
		sysDelta := uint64(0)
		if cur.statOK && prev.statOK {
			sysDelta = cur.stat.cores["cpu"].total() - prev.stat.cores["cpu"].total()
		}
		cpuPct := perfProcessCPUPct(prev.proc, cur.proc, sysDelta, currentNumCPU())
		dState, topCPU, topIO := buildPerfProcessItems(prev.proc, cur.proc, cpuPct, dtSec)
		snap.DStateProcesses = dState
		snap.TopCPUProcesses = topCPU
		snap.TopIOProcesses = topIO
	} else {
		snap.Warnings = append(snap.Warnings, "unavailable: 无法枚举 /proc 进程（权限受限？）")
	}

	// --- advance sampler state for the next call ---
	perfDeepSampler.prev = cur
	perfDeepSampler.prevTime = now
	return snap
}

// perfRateDelta converts a monotonically increasing counter pair into a
// per-second rate, guarding against wraps/reset (returns 0, never a spike).
func perfRateDelta(prev, cur uint64, dtSec float64) float64 {
	if dtSec <= 0 || cur < prev {
		return 0
	}
	return round1(float64(cur-prev) / dtSec)
}

// perfProcessCPUPct adapts the frozen ComputeProcessCPUPct (which operates on
// rawProcCPUCounter) to perfPIDSnapshot maps.
func perfProcessCPUPct(prev, cur map[int]perfPIDSnapshot, sysTotalDelta uint64, numCPU int) map[int]float64 {
	prevAdapted := make(map[int]rawProcCPUCounter, len(prev))
	for pid, s := range prev {
		prevAdapted[pid] = rawProcCPUCounter{ticks: s.cpuTick(), startTime: s.startTime}
	}
	curAdapted := make(map[int]rawProcCPUCounter, len(cur))
	for pid, s := range cur {
		curAdapted[pid] = rawProcCPUCounter{ticks: s.cpuTick(), startTime: s.startTime}
	}
	return ComputeProcessCPUPct(prevAdapted, curAdapted, sysTotalDelta, numCPU)
}

// ---- process enumeration ----

// perfScanProcesses reads /proc/<pid>/{stat,io,statm,cmdline,status,wchan} for
// every process and returns the parsed snapshots plus whether a physical NIC
// exists (the check piggybacks here to avoid a second /sys walk).
func perfScanProcesses(now time.Time) (map[int]perfPIDSnapshot, bool) {
	snapshots := make(map[int]perfPIDSnapshot, 256)
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return snapshots, false
	}
	hasPhys := hasPhysicalNetDevice()
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		base := "/proc/" + entry.Name()
		statRaw, ok := readPerfFile(base + "/stat")
		if !ok {
			continue // process exited mid-scan
		}
		st, ok := ParseProcPidStatWchan(statRaw)
		if !ok {
			continue
		}
		s := perfPIDSnapshot{
			ppid:      st.ppid,
			state:     st.state,
			utime:     st.utime,
			stime:     st.stime,
			startTime: st.startTime,
		}
		if raw, ok := readPerfFile(base + "/io"); ok {
			if io, ok := ParseProcIO(raw); ok {
				s.readBytes = io.readBytes
				s.writeBytes = io.writeBytes
			}
		}
		if raw, ok := readPerfFile(base + "/statm"); ok {
			s.rssBytes = parsePerfStatmRSS(raw)
		}
		if raw, ok := readPerfFile(base + "/cmdline"); ok {
			s.command = ParseProcPIDCmdline(raw, "")
		}
		if s.command == "" || s.command == "unknown" {
			// Kernel threads (empty cmdline): fall back to the Name field.
			if raw, ok := readPerfFile(base + "/status"); ok {
				s.command = ParseProcPIDCmdline("", perfStatusName(raw))
			}
		}
		if raw, ok := readPerfFile(base + "/wchan"); ok {
			s.wchan = strings.TrimSpace(raw)
			if s.wchan == "0" { // running tasks report "0" — not a real wait channel
				s.wchan = ""
			}
		}
		snapshots[pid] = s
	}
	return snapshots, hasPhys
}

// parsePerfStatmRSS extracts resident set size from /proc/<pid>/statm
// (field 2 = resident pages; page size assumed 4 KiB, the only value in
// practice on x86_64/arm64 Linux) and returns bytes.
func parsePerfStatmRSS(content string) uint64 {
	fields := strings.Fields(content)
	if len(fields) < 2 {
		return 0
	}
	return parseUint64Safe(fields[1]) * 4096
}

// perfStatusName extracts the Name field ("Name:\tcomm") from /proc/<pid>/status.
func perfStatusName(content string) string {
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, "Name:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "Name:"))
		}
	}
	return ""
}

// splitPSILines separates a PSI file into its "some" and "full" line content
// (missing lines come back as "").
func splitPSILines(content string) (some, full string) {
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "some":
			some = line
		case "full":
			full = line
		}
	}
	return some, full
}

// ---- command handler ----

func handlePerfDeepSnapshot(ctx context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	if ctx.Err() != nil {
		return protocol.CommandResponse{OK: false, Error: "上下文已取消: " + ctx.Err().Error()}
	}
	snap := collectPerfSnapshot(ctx)
	var summary []string
	if snap.AggregateCPU != nil {
		summary = append(summary, fmt.Sprintf("整机CPU busy %.1f%%", snap.AggregateCPU.BusyPct))
	}
	summary = append(summary,
		fmt.Sprintf("磁盘 %d 块", len(snap.Disks)),
		fmt.Sprintf("D状态进程 %d 个", len(snap.DStateProcesses)),
	)
	return protocol.CommandResponse{
		OK:     true,
		Output: "性能深度快照采集成功（" + strings.Join(summary, "，") + "）",
		Data:   map[string]any{"snapshot": snap},
	}
}
