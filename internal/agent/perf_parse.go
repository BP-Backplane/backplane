package agent

// Platform-independent perf parsers (P2 task 2). None of these functions depend
// on build tags, so all parsing logic is unit-testable on every GOOS (CI runs
// Linux, but contributors on macOS/Windows must be able to run the same tests).
//
// Frozen helpers (ParseProcDiskstats / listMonitoredBlockDevices /
// buildDiskIOStats / ParseProcNetDev / ComputeProcessCPUPct / rawProcCPUCounter)
// live in metrics.go and services.go and are reused here without modification.

import (
	"sort"
	"strconv"
	"strings"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// procUserHz is the kernel USER_HZ tick rate: on all mainstream Linux
// architectures (x86_64, arm64, ...) /proc/stat and /proc/<pid>/stat report
// time in ticks at 100 Hz.
const procUserHz = 100

// Anomaly tag values agreed with the master (frozen contract).
const (
	perfAnomalyHighIOWait  = "high_iowait"
	perfAnomalyHighSoftirq = "high_softirq"
	perfAnomalyHighSteal   = "high_steal"
	perfAnomalySaturated   = "single_core_saturated"
	perfAnomalyHighUserSys = "high_user_or_sys"
)

// Anomaly thresholds (percentage points, frozen contract).
const (
	perfIowaitPctThreshold  = 20
	perfSoftirqPctThreshold = 15
	perfStealPctThreshold   = 10
	perfSaturatedBusyPct    = 90
	perfHighUserSysPct      = 85
)

// Disk saturation level values (frozen contract).
const (
	perfDiskSatNone     = "none"
	perfDiskSatHigh     = "high"
	perfDiskSatCritical = "critical"
)

// ---- /proc/stat ----

// perfRawCPUCounters holds one raw /proc/stat CPU line before rate conversion.
// guestN is ignored because Linux already folds guest time into user.
type perfRawCPUCounters struct {
	user, nice, system, idle, iowait, irq, softirq, steal uint64
}

// total returns the sum of all counted time slices.
func (c perfRawCPUCounters) total() uint64 {
	return c.user + c.nice + c.system + c.idle + c.iowait + c.irq + c.softirq + c.steal
}

// perfRawStat bundles everything ParseProcStatAllCores extracts from /proc/stat.
type perfRawStat struct {
	cores   map[string]perfRawCPUCounters // "cpu" + "cpu0".."cpuN"
	ctxt    uint64
	intr    uint64
	running uint64
	blocked uint64
}

// ParseProcStatAllCores parses the full /proc/stat content: the aggregate
// `cpu` line, every per-core `cpuN` line, and the ctxt/intr/procs_running/
// procs_blocked globals. Malformed lines are skipped; when no `cpu ` line
// exists the result reports ok=false (never fabricate a zero snapshot).
func ParseProcStatAllCores(content string) (stats perfRawStat, ok bool) {
	stats.cores = make(map[string]perfRawCPUCounters)
	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		switch {
		case fields[0] == "cpu":
			if len(fields) < 5 {
				continue
			}
			stats.cores["cpu"] = parseCPUCounterFields(fields[1:])
			ok = true
		case isCPUNumberLine(fields[0]):
			if len(fields) < 5 {
				continue
			}
			stats.cores[fields[0]] = parseCPUCounterFields(fields[1:])
		case fields[0] == "ctxt":
			stats.ctxt = counterLineValue(fields)
		case fields[0] == "intr":
			stats.intr = counterLineValue(fields)
		case fields[0] == "procs_running":
			stats.running = counterLineValue(fields)
		case fields[0] == "procs_blocked":
			stats.blocked = counterLineValue(fields)
		}
	}
	return stats, ok
}

// isCPUNumberLine reports whether name is exactly "cpu" followed by digits
// (per-core line), excluding anything else (softirq rows, "btime", etc.).
func isCPUNumberLine(name string) bool {
	if !strings.HasPrefix(name, "cpu") {
		return false
	}
	digits := name[len("cpu"):]
	if digits == "" {
		return false
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func parseCPUCounterFields(fields []string) perfRawCPUCounters {
	var c perfRawCPUCounters
	if len(fields) > 0 {
		c.user = parseUint64Safe(fields[0])
	}
	if len(fields) > 1 {
		c.nice = parseUint64Safe(fields[1])
	}
	if len(fields) > 2 {
		c.system = parseUint64Safe(fields[2])
	}
	if len(fields) > 3 {
		c.idle = parseUint64Safe(fields[3])
	}
	if len(fields) > 4 {
		c.iowait = parseUint64Safe(fields[4])
	}
	if len(fields) > 5 {
		c.irq = parseUint64Safe(fields[5])
	}
	if len(fields) > 6 {
		c.softirq = parseUint64Safe(fields[6])
	}
	if len(fields) > 7 {
		c.steal = parseUint64Safe(fields[7])
	}
	return c
}

func counterLineValue(fields []string) uint64 {
	if len(fields) < 2 {
		return 0
	}
	return parseUint64Safe(fields[1])
}

// buildCoreCPUStats converts a previous/current raw /proc/stat snapshot pair
// into percentage CoreCPUStat values (aggregate first, then per-core sorted by
// numeric suffix), appending anomaly tags per the frozen thresholds:
// high_iowait >= 20, high_softirq >= 15, high_steal >= 10,
// single_core_saturated (single cores only) busy >= 90.
func buildCoreCPUStats(prev, cur perfRawStat, dtSec float64) (aggregate *protocol.CoreCPUStat, perCore []protocol.CoreCPUStat) {
	if dtSec <= 0 || len(cur.cores) == 0 {
		return nil, nil
	}
	collect := func(id string) *protocol.CoreCPUStat {
		p, hasPrev := prev.cores[id]
		c, hasCur := cur.cores[id]
		if !hasCur || !hasPrev {
			return nil
		}
		total := c.total() - p.total()
		if total == 0 { // idle interval or counter reset: no meaningful percentages
			return nil
		}
		diff := func(cv, pv uint64) float64 {
			if cv < pv { // counter wrap mid-interval: report 0 rather than a negative spike
				return 0
			}
			return float64(cv-pv) / float64(total) * 100
		}
		st := &protocol.CoreCPUStat{CoreID: id}
		st.UserPct = round1(diff(c.user, p.user))
		st.NicePct = round1(diff(c.nice, p.nice))
		st.SystemPct = round1(diff(c.system, p.system))
		st.IdlePct = round1(diff(c.idle, p.idle))
		st.IowaitPct = round1(diff(c.iowait, p.iowait))
		st.IrqPct = round1(diff(c.irq, p.irq))
		st.SoftirqPct = round1(diff(c.softirq, p.softirq))
		st.StealPct = round1(diff(c.steal, p.steal))
		st.BusyPct = round1(100 - st.IdlePct - st.IowaitPct)
		if st.BusyPct < 0 {
			st.BusyPct = 0
		}
		st.Anomalies = coreCPUAnomalies(id, st)
		return st
	}
	aggregate = collect("cpu")
	names := make([]string, 0, len(cur.cores))
	for id := range cur.cores {
		if id != "cpu" {
			names = append(names, id)
		}
	}
	sort.Slice(names, func(i, j int) bool { return cpuCoreSortKey(names[i]) < cpuCoreSortKey(names[j]) })
	for _, id := range names {
		if st := collect(id); st != nil {
			perCore = append(perCore, *st)
		}
	}
	return aggregate, perCore
}

// cpuCoreSortKey orders "cpu0".."cpu10" (and "/proc/softirqs" "CPU0".."CPU10") numerically instead of lexicographically.
func cpuCoreSortKey(id string) uint64 {
	return parseUint64Safe(strings.TrimPrefix(strings.ToLower(id), "cpu"))
}

// coreCPUAnomalies applies the frozen anomaly thresholds to one CPU stat.
// "single_core_saturated" only applies to non-aggregate cores.
func coreCPUAnomalies(coreID string, st *protocol.CoreCPUStat) []string {
	var out []string
	if st.IowaitPct >= perfIowaitPctThreshold {
		out = append(out, perfAnomalyHighIOWait)
	}
	if st.SoftirqPct >= perfSoftirqPctThreshold {
		out = append(out, perfAnomalyHighSoftirq)
	}
	if st.StealPct >= perfStealPctThreshold {
		out = append(out, perfAnomalyHighSteal)
	}
	if coreID != "cpu" && st.BusyPct >= perfSaturatedBusyPct {
		out = append(out, perfAnomalySaturated)
	}
	if st.UserPct+st.SystemPct >= perfHighUserSysPct {
		out = append(out, perfAnomalyHighUserSys)
	}
	return out
}

// ---- /proc/softirqs ----

// perfRawSoftirqs maps softirq kind -> per-core cumulative counts, keyed
// "cpu0".."cpuN" exactly like /proc/softirqs column headers.
type perfRawSoftirqs map[string]map[string]uint64

// softirqKindNames lists the /proc/softirqs rows surfaced in SoftirqCoreStat,
// in protocol field order.
var softirqKindNames = []string{"NET_RX", "NET_TX", "BLOCK", "TIMER", "TASKLET", "RCU", "SCHED"}

// ParseProcSoftirqs parses /proc/softirqs content. The first line names the
// columns ("CPU0 CPU1 ..." on some kernels, lowercase on others); the
// remaining lines are "KIND count0 count1 ...". Rows for kinds we do not
// surface (HIFI, etc.) are kept in the raw map so callers can ignore them.
func ParseProcSoftirqs(content string) perfRawSoftirqs {
	out := make(perfRawSoftirqs)
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if len(lines) == 0 {
		return out
	}
	header := strings.Fields(strings.ToUpper(lines[0]))
	if len(header) < 2 {
		return out
	}
	for _, rawLine := range lines[1:] {
		fields := strings.Fields(rawLine)
		if len(fields) < 2 {
			continue
		}
		counts := make(map[string]uint64, len(header))
		for i, name := range header {
			if i+1 >= len(fields) {
				break
			}
			counts[name] = parseUint64Safe(fields[i+1])
		}
		out[fields[0]] = counts
	}
	return out
}

// buildSoftirqDelta converts a prev/cur /proc/softirqs pair into per-core
// per-second rates. dtSec is the wall-clock interval between the two reads.
func buildSoftirqDelta(prev, cur perfRawSoftirqs, dtSec float64, collectedAt int64) *protocol.SoftirqDelta {
	if len(cur) == 0 || dtSec <= 0 {
		return nil
	}
	// Column core names come from any parsed row (all rows share the header).
	var coreNames []string
	for _, counts := range cur {
		for c := range counts {
			coreNames = append(coreNames, c)
		}
		break
	}
	sort.Slice(coreNames, func(i, j int) bool { return cpuCoreSortKey(coreNames[i]) < cpuCoreSortKey(coreNames[j]) })
	delta := &protocol.SoftirqDelta{CollectedAtUnix: collectedAt}
	for _, core := range coreNames {
		st := protocol.SoftirqCoreStat{CoreID: core}
		rate := func(kind string, into *float64) {
			curCounts, ok := cur[kind]
			if !ok {
				return
			}
			cv, hasCur := curCounts[core]
			pv, hasPrev := prev[kind][core]
			if !hasCur || !hasPrev || cv < pv {
				return
			}
			*into = round1(float64(cv-pv) / dtSec)
			st.TotalPerSec += round1(float64(cv-pv) / dtSec)
		}
		rate("NET_RX", &st.NetRxPerSec)
		rate("NET_TX", &st.NetTxPerSec)
		rate("BLOCK", &st.BlockPerSec)
		rate("TIMER", &st.TimerPerSec)
		rate("TASKLET", &st.TaskletPerSec)
		rate("RCU", &st.RcuPerSec)
		rate("SCHED", &st.SchedPerSec)
		delta.PerCore = append(delta.PerCore, st)
	}
	return delta
}

// ---- /proc/pressure (PSI) ----

// ParsePSIContent parses one PSI file's content ("/proc/pressure/{cpu,io,memory}").
// Lines look like: "some avg10=0.00 avg60=0.01 avg300=0.02 total=123456".
// Returns ok=false when no recognizable "some"/"full" line exists — callers
// must then keep the metric pointer nil rather than fabricate zeros.
func ParsePSIContent(content string) (metric protocol.PSIMetric, ok bool) {
	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "some", "full":
		default:
			continue
		}
		for _, kv := range fields[1:] {
			k, v, hasEq := strings.Cut(kv, "=")
			if !hasEq {
				continue
			}
			ok = true
			switch k {
			case "avg10":
				metric.Avg10 = parsePerfFloat(v)
			case "avg60":
				metric.Avg60 = parsePerfFloat(v)
			case "avg300":
				metric.Avg300 = parsePerfFloat(v)
			case "total":
				metric.TotalUs = float64(parseUint64Safe(v))
			}
		}
	}
	return metric, ok
}

// ParsePSIStats assembles protocol.PSIStats from the six raw PSI file contents
// (pass "" when a file was missing or unreadable). An empty content keeps the
// corresponding pointer nil; Available is true only when at least one group
// parsed. Never fabricate values.
func ParsePSIStats(cpuSome, cpuFull, ioSome, ioFull, memSome, memFull string) protocol.PSIStats {
	var st protocol.PSIStats
	assign := func(dst **protocol.PSIMetric, content string) {
		if m, ok := ParsePSIContent(content); ok {
			*dst = &m
			st.Available = true
		}
	}
	assign(&st.CPUSome, cpuSome)
	assign(&st.CPUFull, cpuFull)
	assign(&st.IOSome, ioSome)
	assign(&st.IOFull, ioFull)
	assign(&st.MemSome, memSome)
	assign(&st.MemFull, memFull)
	return st
}

// ---- /proc/meminfo + /proc/vmstat ----

// perfMemInfo holds the memory/swap figures parsed from /proc/meminfo.
type perfMemInfo struct {
	memTotal, memAvailable uint64
	memUsedPct             float64
	swapTotal, swapFree    uint64
	hasSwap                bool
	ok                     bool
}

// ParseProcMeminfoAll extracts total/available bytes, used percentage, and swap
// total/free from /proc/meminfo content. MemAvailable is preferred; when the
// kernel predates it, MemFree+Buffers+Cached is used (mirroring metrics.go).
func ParseProcMeminfoAll(content string) perfMemInfo {
	var out perfMemInfo
	var freeKB, buffersKB, cachedKB uint64
	var hasAvail, sawTotal bool
	for _, line := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		valKB := parseUint64Safe(fields[1])
		switch strings.TrimSuffix(fields[0], ":") {
		case "MemTotal":
			out.memTotal = valKB * 1024
			sawTotal = true
		case "MemAvailable":
			out.memAvailable = valKB * 1024
			hasAvail = true
		case "MemFree":
			freeKB = valKB
		case "Buffers":
			buffersKB = valKB
		case "Cached":
			cachedKB = valKB
		case "SwapTotal":
			out.swapTotal = valKB * 1024
			out.hasSwap = true
		case "SwapFree":
			out.swapFree = valKB * 1024
			out.hasSwap = true
		}
	}
	if !sawTotal || out.memTotal == 0 {
		return out
	}
	free := out.memAvailable
	if !hasAvail {
		free = (freeKB + buffersKB + cachedKB) * 1024
		out.memAvailable = free
	}
	var used uint64
	if out.memTotal > free {
		used = out.memTotal - free
	}
	out.memUsedPct = round1(float64(used) / float64(out.memTotal) * 100)
	out.ok = true
	return out
}

// ParseProcVmstatSwap extracts cumulative pswpin/pswpout page counts from
// /proc/vmstat. ok=false when neither counter line exists (minimal kernels may
// disable swap accounting entirely).
func ParseProcVmstatSwap(content string) (pswpin, pswpout uint64, ok bool) {
	for _, line := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		switch fields[0] {
		case "pswpin":
			pswpin = parseUint64Safe(fields[1])
			ok = true
		case "pswpout":
			pswpout = parseUint64Safe(fields[1])
			ok = true
		}
	}
	return pswpin, pswpout, ok
}

// buildMemPressureStats assembles protocol.MemPressureStats from parsed
// /proc/meminfo and /proc/vmstat pairs (swap rate via counter delta).
func buildMemPressureStats(info perfMemInfo, prevIn, curIn, prevOut, curOut uint64, dtSec float64) *protocol.MemPressureStats {
	st := &protocol.MemPressureStats{
		MemTotalBytes:     info.memTotal,
		MemAvailableBytes: info.memAvailable,
		MemUsedPct:        info.memUsedPct,
	}
	if info.hasSwap {
		st.SwapTotalBytes = info.swapTotal
		st.SwapFreeBytes = info.swapFree
	}
	if dtSec > 0 {
		if curIn >= prevIn {
			st.PswpinPerSec = round1(float64(curIn-prevIn) / dtSec)
		}
		if curOut >= prevOut {
			st.PswpoutPerSec = round1(float64(curOut-prevOut) / dtSec)
		}
	}
	return st
}

// ---- /proc/net/snmp + /proc/net/tcp{,6} ----

// ParseProcNetSnmpTCP parses /proc/net/snmp, returning cumulative RetransSegs
// and OutSegs from the paired "Tcp:" header/value lines. The header line
// defines column order, so no hardcoded index assumption is needed.
func ParseProcNetSnmpTCP(content string) (retransSegs, outSegs uint64, ok bool) {
	var hdr []string
	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "Tcp:") {
			continue
		}
		fields := strings.Fields(line)
		if hdr == nil {
			hdr = fields[1:] // header row
			continue
		}
		vals := fields[1:] // value row (may appear twice per interval on some kernels)
		if i, found := perfSNMPIndex(hdr, "RetransSegs"); found && i < len(vals) {
			retransSegs = parseUint64Safe(vals[i])
			ok = true
		}
		if i, found := perfSNMPIndex(hdr, "OutSegs"); found && i < len(vals) {
			outSegs = parseUint64Safe(vals[i])
			ok = true
		}
		break
	}
	return retransSegs, outSegs, ok
}

func perfSNMPIndex(hdr []string, name string) (int, bool) {
	for i, h := range hdr {
		if h == name {
			return i, true
		}
	}
	return 0, false
}

// ParseProcNetTCPStates counts connection states from /proc/net/tcp and
// /proc/net/tcp6 content. Field 3 ("st") holds the hex state code: 01 =
// ESTABLISHED, 06 = TIME_WAIT, 08 = CLOSE_WAIT (kernel TCP enum).
func ParseProcNetTCPStates(v4, v6 string) (established, timeWait, closeWait int) {
	countFile := func(content string) {
		for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
			fields := strings.Fields(rawLine)
			if len(fields) < 4 || fields[0] == "sl" { // skip header row
				continue
			}
			switch strings.ToUpper(fields[3]) {
			case "01":
				established++
			case "06":
				timeWait++
			case "08":
				closeWait++
			}
		}
	}
	countFile(v4)
	countFile(v6)
	return established, timeWait, closeWait
}

// buildNetworkPerfCounters assembles protocol.NetworkPerfCounters from the snmp
// TCP counter deltas, connection state counts, and /proc/net/dev error/drop
// counter deltas. Drop/err rates only accumulate over physical interfaces
// when at least one physical device exists (mirroring sumNetRateDelta's
// hasPhys filtering); loopback is always excluded.
func buildNetworkPerfCounters(prevRetrans, curRetrans, prevOut, curOut uint64, snmpOK bool,
	established, timeWait, closeWait int,
	prevNet, curNet map[string]NetInterfaceStat, hasPhys bool, dtSec float64) *protocol.NetworkPerfCounters {
	st := &protocol.NetworkPerfCounters{
		TcpEstablished: established,
		TcpTimeWait:    timeWait,
		TcpCloseWait:   closeWait,
	}
	if snmpOK && dtSec > 0 {
		if curOut >= prevOut {
			st.OutSegsPerSec = round1(float64(curOut-prevOut) / dtSec)
		}
		if curRetrans >= prevRetrans {
			st.RetransSegsPerSec = round1(float64(curRetrans-prevRetrans) / dtSec)
			if curOut > prevOut {
				st.RetransPct = round2(float64(curRetrans-prevRetrans) / float64(curOut-prevOut) * 100)
			}
		}
	}
	if dtSec > 0 {
		for name, c := range curNet {
			if name == "lo" {
				continue
			}
			if !hasPhys {
				continue
			}
			p, ok := prevNet[name]
			if !ok {
				continue
			}
			if c.RxDrop >= p.RxDrop {
				st.RxDropPerSec = round2(st.RxDropPerSec + float64(c.RxDrop-p.RxDrop)/dtSec)
			}
			if c.TxDrop >= p.TxDrop {
				st.TxDropPerSec = round2(st.TxDropPerSec + float64(c.TxDrop-p.TxDrop)/dtSec)
			}
			if c.RxErrs >= p.RxErrs {
				st.RxErrPerSec = round2(st.RxErrPerSec + float64(c.RxErrs-p.RxErrs)/dtSec)
			}
			if c.TxErrs >= p.TxErrs {
				st.TxErrPerSec = round2(st.TxErrPerSec + float64(c.TxErrs-p.TxErrs)/dtSec)
			}
		}
	}
	return st
}

// ---- disk saturation ----

// perfDiskSaturationLevel classifies one device per the frozen thresholds:
// critical when UtilPct >= 95 or (InFlight >= 32 and AwaitMs >= 50);
// high when UtilPct >= 80 or AwaitMs >= 20; otherwise "none".
func perfDiskSaturationLevel(utilPct float64, inFlight uint64, awaitMs float64) string {
	switch {
	case utilPct >= 95 || (inFlight >= 32 && awaitMs >= 50):
		return perfDiskSatCritical
	case utilPct >= 80 || awaitMs >= 20:
		return perfDiskSatHigh
	default:
		return perfDiskSatNone
	}
}

// buildDiskPerfStats converts the shared buildDiskIOStats output into
// protocol.DiskPerfStat with saturation levels applied.
func buildDiskPerfStats(ioStats []DiskIOStat) []protocol.DiskPerfStat {
	out := make([]protocol.DiskPerfStat, 0, len(ioStats))
	for _, s := range ioStats {
		out = append(out, protocol.DiskPerfStat{
			Name:            s.Name,
			Kind:            s.Kind,
			Model:           s.Model,
			SizeBytes:       s.SizeBytes,
			ReadBps:         s.ReadBps,
			WriteBps:        s.WriteBps,
			ReadIOPS:        s.ReadIOPS,
			WriteIOPS:       s.WriteIOPS,
			InFlight:        s.InFlight,
			UtilPct:         s.UtilPct,
			AwaitMs:         s.AwaitMs,
			SaturationLevel: perfDiskSaturationLevel(s.UtilPct, s.InFlight, s.AwaitMs),
		})
	}
	return out
}

// ---- /proc/<pid>/stat, wchan, cmdline ----

// perfRawPIDStat holds the fields of /proc/<pid>/stat used by the perf module.
// Kept separate from metrics.go's rawProcCPUCounter (frozen file) so we can
// also carry ppid/state without touching that type.
type perfRawPIDStat struct {
	ppid      uint64
	state     byte
	utime     uint64
	stime     uint64
	startTime uint64
}

// ParseProcPidStatWchan extracts (ppid, state, utime, stime, starttime) from
// one /proc/<pid>/stat content, correctly handling comm fields containing
// spaces/parentheses (same technique as ParseProcPIDStat).
func ParseProcPidStatWchan(content string) (perfRawPIDStat, bool) {
	rp := strings.LastIndexByte(content, ')')
	if rp < 0 || rp+2 >= len(content) {
		return perfRawPIDStat{}, false
	}
	// After ") ": field 3 (state) = index 0, ppid (4) = 1, utime (14) = 11,
	// stime (15) = 12, starttime (22) = 19.
	fields := strings.Fields(content[rp+2:])
	if len(fields) < 20 || fields[0] == "" {
		return perfRawPIDStat{}, false
	}
	ppid, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return perfRawPIDStat{}, false
	}
	return perfRawPIDStat{
		ppid:      ppid,
		state:     fields[0][0],
		utime:     parseUint64Safe(fields[11]),
		stime:     parseUint64Safe(fields[12]),
		startTime: parseUint64Safe(fields[19]),
	}, true
}

// ParseProcPIDCmdline parses /proc/<pid>/cmdline (NUL-separated) into a
// space-joined command string, falling back to the comm name when the cmdline
// is empty (kernel threads report an empty cmdline). comm arrives either bare
// or wrapped in parentheses (Name field of /proc/<pid>/status).
func ParseProcPIDCmdline(raw, comm string) string {
	if raw != "" {
		parts := strings.Split(strings.TrimRight(raw, "\x00"), "\x00")
		var kept []string
		for _, p := range parts {
			if p != "" {
				kept = append(kept, p)
			}
		}
		if len(kept) > 0 {
			return strings.Join(kept, " ")
		}
	}
	comm = strings.TrimSpace(comm)
	comm = strings.TrimPrefix(comm, "(")
	comm = strings.TrimSuffix(comm, ")")
	if comm == "" {
		return "unknown"
	}
	return "[" + comm + "]"
}

// perfPIDSnapshot holds one per-process sample for delta computation.
type perfPIDSnapshot struct {
	ppid, utime, stime, startTime uint64
	state                         byte
	rssBytes                      uint64
	readBytes, writeBytes         uint64
	wchan                         string
	command                       string
}

// cpuTick returns the process CPU tick total (utime+stime).
func (s perfPIDSnapshot) cpuTick() uint64 { return s.utime + s.stime }

// buildPerfProcessItems converts prev/cur per-PID snapshot maps into ranked
// protocol.ProcessPerfItem lists:
//   - dState: processes currently in state 'D' (uninterruptible IO wait), with
//     wchan when the kernel exposes it;
//   - topCPU: top 10 by measured CPU% (top-like, 100% = one full core);
//   - topIO: top 10 by read+write B/s from /proc/<pid>/io deltas.
//
// Processes whose PID was reused between samples (startTime mismatch) get no
// rate fields — never fabricate rates for a different incarnation of a PID.
func buildPerfProcessItems(prev, cur map[int]perfPIDSnapshot, cpuPct map[int]float64, dtSec float64) (dState, topCPU, topIO []protocol.ProcessPerfItem) {
	dState = []protocol.ProcessPerfItem{}
	topCPU = []protocol.ProcessPerfItem{}
	topIO = []protocol.ProcessPerfItem{}
	for pid, c := range cur {
		it := protocol.ProcessPerfItem{
			Pid:      pid,
			Ppid:     int(c.ppid),
			Command:  c.command,
			State:    string(c.state),
			CPUPct:   cpuPct[pid],
			RSSBytes: c.rssBytes,
			Wchan:    c.wchan,
		}
		if p, ok := prev[pid]; ok && dtSec > 0 && p.startTime == c.startTime {
			if c.readBytes >= p.readBytes {
				it.ReadBps = uint64(float64(c.readBytes-p.readBytes) / dtSec)
			}
			if c.writeBytes >= p.writeBytes {
				it.WriteBps = uint64(float64(c.writeBytes-p.writeBytes) / dtSec)
			}
		}
		if c.state == 'D' {
			dState = append(dState, it)
		}
		topCPU = append(topCPU, it)
		if it.ReadBps > 0 || it.WriteBps > 0 {
			topIO = append(topIO, it)
		}
	}
	sort.Slice(dState, func(i, j int) bool { return dState[i].Pid < dState[j].Pid })
	sort.Slice(topCPU, func(i, j int) bool {
		if topCPU[i].CPUPct != topCPU[j].CPUPct {
			return topCPU[i].CPUPct > topCPU[j].CPUPct
		}
		return topCPU[i].Pid < topCPU[j].Pid
	})
	const perfTopN = 10
	if len(topCPU) > perfTopN {
		topCPU = topCPU[:perfTopN]
	}
	sort.Slice(topIO, func(i, j int) bool {
		ti, tj := topIO[i].ReadBps+topIO[i].WriteBps, topIO[j].ReadBps+topIO[j].WriteBps
		if ti != tj {
			return ti > tj
		}
		return topIO[i].Pid < topIO[j].Pid
	})
	if len(topIO) > perfTopN {
		topIO = topIO[:perfTopN]
	}
	return dState, topCPU, topIO
}

func parsePerfFloat(s string) float64 {
	f, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return f
}

func round2(v float64) float64 {
	return float64(int(v*100+0.5)) / 100
}
