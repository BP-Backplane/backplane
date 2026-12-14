package agent

import (
	"regexp"
	"sort"
	"strconv"
	"strings"

	"git.itouc.cn/Backplane/backplane/internal/hostinfo"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

var (
	darwinSwapFieldRE = regexp.MustCompile(`(?i)(total|used|free)\s*=\s*(\d+(?:\.\d+)?)\s*([KMGT])`)
	darwinUIntWordRE  = regexp.MustCompile(`(\d+)`)
)

// ParseDarwinSwapUsage parses `sysctl -n vm.swapusage` output
// (e.g. "total = 2048.00M  used = 512.00M  free = 1536.00M  (encrypted)").
func ParseDarwinSwapUsage(raw string) (totalBytes, usedBytes, freeBytes uint64) {
	for _, m := range darwinSwapFieldRE.FindAllStringSubmatch(raw, -1) {
		val, err := strconv.ParseFloat(m[2], 64)
		if err != nil || val < 0 {
			continue
		}
		mult := 1024.0 * 1024.0
		switch strings.ToUpper(m[3]) {
		case "K":
			mult = 1024.0
		case "M":
			mult = 1024.0 * 1024.0
		case "G":
			mult = 1024.0 * 1024.0 * 1024.0
		case "T":
			mult = 1024.0 * 1024.0 * 1024.0 * 1024.0
		}
		bytesVal := uint64(val * mult)
		switch strings.ToLower(m[1]) {
		case "total":
			totalBytes = bytesVal
		case "used":
			usedBytes = bytesVal
		case "free":
			freeBytes = bytesVal
		}
	}
	if totalBytes > 0 && freeBytes == 0 && usedBytes <= totalBytes {
		freeBytes = totalBytes - usedBytes
	}
	return totalBytes, usedBytes, freeBytes
}

// ParseDarwinNetstatTCPSummary parses `netstat -s -p tcp` output for transmitted and retransmitted packets.
func ParseDarwinNetstatTCPSummary(raw string) (outSegs, retransSegs uint64, ok bool) {
	for _, rawLine := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(rawLine)
		lower := strings.ToLower(trimmed)
		if trimmed == "" {
			continue
		}
		m := darwinUIntWordRE.FindStringSubmatch(trimmed)
		if len(m) != 2 {
			continue
		}
		v, err := strconv.ParseUint(m[1], 10, 64)
		if err != nil {
			continue
		}
		switch {
		case strings.Contains(lower, "packets sent") && !strings.Contains(lower, "keepalive") && !strings.Contains(lower, "probe"):
			if outSegs == 0 {
				outSegs = v
				ok = true
			}
		case strings.Contains(lower, "retransmitted"):
			// Capture data packets retransmitted lines ("N data packets (M bytes) retransmitted") or total retransmitted.
			if strings.Contains(lower, "data packet") || strings.Contains(lower, "packet") {
				retransSegs += v
				ok = true
			}
		}
	}
	return outSegs, retransSegs, ok
}

// ParseDarwinNetstatTCPStates counts ESTABLISHED, TIME_WAIT, and CLOSE_WAIT sockets from `netstat -an -p tcp`.
func ParseDarwinNetstatTCPStates(raw string) (established, timeWait, closeWait int) {
	for _, rawLine := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		fields := strings.Fields(strings.TrimSpace(rawLine))
		if len(fields) < 6 {
			continue
		}
		if !strings.HasPrefix(strings.ToLower(fields[0]), "tcp") {
			continue
		}
		switch strings.ToUpper(fields[len(fields)-1]) {
		case "ESTABLISHED":
			established++
		case "TIME_WAIT":
			timeWait++
		case "CLOSE_WAIT":
			closeWait++
		}
	}
	return established, timeWait, closeWait
}

// ParseDarwinNetstatIBErrors sums Ierrs and Oerrs across counted physical NICs from `netstat -ibn`.
func ParseDarwinNetstatIBErrors(raw string) (rxErrs, txErrs uint64, ok bool) {
	seen := make(map[string]bool)
	for _, rawLine := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		fields := strings.Fields(strings.TrimSpace(rawLine))
		if len(fields) < 10 || !strings.HasPrefix(fields[2], "<Link#") {
			continue
		}
		iface := fields[0]
		if seen[iface] || !hostinfo.IsCountedDarwinNetInterface(iface) {
			continue
		}
		n := len(fields)
		ierrs, err1 := strconv.ParseUint(fields[n-6], 10, 64)
		oerrs, err2 := strconv.ParseUint(fields[n-3], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		seen[iface] = true
		rxErrs += ierrs
		txErrs += oerrs
		ok = true
	}
	return rxErrs, txErrs, ok
}

// ParseDarwinPSProcesses parses `ps -axo pid=,ppid=,state=,%cpu=,rss=,comm=` output into
// running/blocked task counts, uninterruptible sleep ('U' -> 'D') items, and Top 10 CPU items.
func ParseDarwinPSProcesses(raw string) (running, blocked int, dState, topCPU []protocol.ProcessPerfItem) {
	dState = []protocol.ProcessPerfItem{}
	topCPU = []protocol.ProcessPerfItem{}

	var all []protocol.ProcessPerfItem
	for _, rawLine := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		fields := strings.Fields(strings.TrimSpace(rawLine))
		if len(fields) < 6 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil || pid <= 0 {
			continue
		}
		rawState := strings.TrimSpace(fields[2])
		cpuPct, _ := strconv.ParseFloat(fields[3], 64)
		rssKB, _ := strconv.ParseUint(fields[4], 10, 64)
		comm := strings.Join(fields[5:], " ")

		mappedState := "S"
		wchan := ""
		if len(rawState) > 0 {
			switch rawState[0] {
			case 'R':
				mappedState = "R"
				running++
			case 'U':
				// BSD/macOS marks uninterruptible sleep (e.g. disk/NFS wait) as 'U'.
				mappedState = "D"
				blocked++
				wchan = rawState
			case 'T':
				mappedState = "T"
			case 'Z':
				mappedState = "Z"
			}
		}

		item := protocol.ProcessPerfItem{
			Pid:      pid,
			Ppid:     ppid,
			Command:  comm,
			State:    mappedState,
			CPUPct:   round1(cpuPct),
			RSSBytes: rssKB * 1024,
			Wchan:    wchan,
		}
		if mappedState == "D" {
			dState = append(dState, item)
		}
		all = append(all, item)
	}

	sort.Slice(dState, func(i, j int) bool { return dState[i].Pid < dState[j].Pid })
	sort.Slice(all, func(i, j int) bool {
		if all[i].CPUPct != all[j].CPUPct {
			return all[i].CPUPct > all[j].CPUPct
		}
		return all[i].Pid < all[j].Pid
	})
	const perfTopN = 10
	if len(all) > perfTopN {
		all = all[:perfTopN]
	}
	topCPU = all
	return running, blocked, dState, topCPU
}

// BuildDarwinDiskPerfStats derives per-disk throughput, IOPS, and latency from paired `ioreg` counters.
func BuildDarwinDiskPerfStats(prev, cur map[string]darwinDiskByteCounter, dtSec float64) []protocol.DiskPerfStat {
	if len(cur) == 0 {
		return []protocol.DiskPerfStat{}
	}
	names := make([]string, 0, len(cur))
	for k := range cur {
		names = append(names, k)
	}
	sort.Strings(names)

	out := make([]protocol.DiskPerfStat, 0, len(names))
	for _, name := range names {
		c := cur[name]
		p, hasPrev := prev[name]
		var (
			readBps, writeBps   uint64
			readIOPS, writeIOPS float64
			awaitMs             float64
		)
		if hasPrev && dtSec > 0 {
			if c.bytesRead >= p.bytesRead {
				readBps = uint64(float64(c.bytesRead-p.bytesRead) / dtSec)
			}
			if c.bytesWrite >= p.bytesWrite {
				writeBps = uint64(float64(c.bytesWrite-p.bytesWrite) / dtSec)
			}
			var dReadOps, dWriteOps uint64
			if c.opsRead >= p.opsRead {
				dReadOps = c.opsRead - p.opsRead
				readIOPS = round1(float64(dReadOps) / dtSec)
			}
			if c.opsWrite >= p.opsWrite {
				dWriteOps = c.opsWrite - p.opsWrite
				writeIOPS = round1(float64(dWriteOps) / dtSec)
			}
			totalOps := dReadOps + dWriteOps
			if totalOps > 0 && c.nsRead >= p.nsRead && c.nsWrite >= p.nsWrite {
				totalNs := (c.nsRead - p.nsRead) + (c.nsWrite - p.nsWrite)
				awaitMs = round2(float64(totalNs) / 1e6 / float64(totalOps))
			}
		}
		sat := perfDiskSatNone
		switch {
		case awaitMs >= 50:
			sat = perfDiskSatCritical
		case awaitMs >= 15:
			sat = perfDiskSatHigh
		}

		out = append(out, protocol.DiskPerfStat{
			Name:            name,
			Kind:            "disk",
			ReadBps:         readBps,
			WriteBps:        writeBps,
			ReadIOPS:        readIOPS,
			WriteIOPS:       writeIOPS,
			AwaitMs:         awaitMs,
			SaturationLevel: sat,
		})
	}
	return out
}

type darwinPerfRawSample struct {
	vmStat     hostinfo.DarwinVMStat
	vmOK       bool
	disks      map[string]darwinDiskByteCounter
	outSegs    uint64
	retransSeg uint64
	tcpSumOK   bool
	rxErrs     uint64
	txErrs     uint64
	ifErrOK    bool
}

type darwinPerfInput struct {
	CollectedAtUnix int64
	DtSec           float64
	TopCPUOut       string
	TotalMemBytes   uint64
	SwapUsageOut    string
	TCPStatesOut    string
	PSOut           string
	Prev            darwinPerfRawSample
	Cur             darwinPerfRawSample
}

// BuildDarwinPerfSnapshot constructs a null-safe PerfSnapshot from real macOS telemetry outputs.
func BuildDarwinPerfSnapshot(in darwinPerfInput) protocol.PerfSnapshot {
	snap := protocol.PerfSnapshot{
		PlatformSupported: true,
		CollectedAtUnix:   in.CollectedAtUnix,
		PerCoreCPU:        []protocol.CoreCPUStat{},
		Disks:             []protocol.DiskPerfStat{},
		DStateProcesses:   []protocol.ProcessPerfItem{},
		TopCPUProcesses:   []protocol.ProcessPerfItem{},
		TopIOProcesses:    []protocol.ProcessPerfItem{},
		Warnings: []string{
			"unavailable: macOS 不支持 Linux /proc/pressure (PSI) 与 /proc/softirqs",
			"unavailable: macOS 未提供免 CGO 的每核 CPU 占用与分进程磁盘 IO 计数器",
		},
	}

	if u, s, idle, busy, ok := hostinfo.ParseDarwinTopCPUBreakdown(in.TopCPUOut); ok {
		var anomalies []string
		if busy >= perfHighUserSysPct {
			anomalies = append(anomalies, perfAnomalyHighUserSys)
		}
		snap.AggregateCPU = &protocol.CoreCPUStat{
			CoreID:    "cpu",
			UserPct:   u,
			SystemPct: s,
			IdlePct:   idle,
			BusyPct:   busy,
			Anomalies: anomalies,
		}
	} else {
		snap.Warnings = append(snap.Warnings, "unavailable: top CPU 采样未就绪")
	}

	// Memory & Swap pressure
	if in.Cur.vmOK && in.TotalMemBytes > 0 {
		used := in.Cur.vmStat.UsedBytes(in.TotalMemBytes)
		var avail uint64
		if in.TotalMemBytes >= used {
			avail = in.TotalMemBytes - used
		}
		usedPct := round1(float64(used) * 100.0 / float64(in.TotalMemBytes))
		swapTotal, _, swapFree := ParseDarwinSwapUsage(in.SwapUsageOut)

		var pswpin, pswpout float64
		if in.DtSec > 0 && in.Prev.vmOK {
			if in.Cur.vmStat.Swapins >= in.Prev.vmStat.Swapins {
				pswpin = round1(float64(in.Cur.vmStat.Swapins-in.Prev.vmStat.Swapins) / in.DtSec)
			}
			if in.Cur.vmStat.Swapouts >= in.Prev.vmStat.Swapouts {
				pswpout = round1(float64(in.Cur.vmStat.Swapouts-in.Prev.vmStat.Swapouts) / in.DtSec)
			}
		}

		snap.MemoryPressure = &protocol.MemPressureStats{
			MemTotalBytes:     in.TotalMemBytes,
			MemAvailableBytes: avail,
			MemUsedPct:        usedPct,
			SwapTotalBytes:    swapTotal,
			SwapFreeBytes:     swapFree,
			PswpinPerSec:      pswpin,
			PswpoutPerSec:     pswpout,
		}
	}

	// Network TCP & interface errors
	est, tw, cw := ParseDarwinNetstatTCPStates(in.TCPStatesOut)
	var retransRate, outRate, retransPct, rxErrRate, txErrRate float64
	if in.DtSec > 0 && in.Cur.tcpSumOK && in.Prev.tcpSumOK {
		if in.Cur.outSegs >= in.Prev.outSegs {
			outRate = round1(float64(in.Cur.outSegs-in.Prev.outSegs) / in.DtSec)
		}
		if in.Cur.retransSeg >= in.Prev.retransSeg {
			retransRate = round1(float64(in.Cur.retransSeg-in.Prev.retransSeg) / in.DtSec)
		}
		if outRate > 0 {
			retransPct = round2(retransRate * 100.0 / outRate)
		}
	}
	if in.DtSec > 0 && in.Cur.ifErrOK && in.Prev.ifErrOK {
		if in.Cur.rxErrs >= in.Prev.rxErrs {
			rxErrRate = round1(float64(in.Cur.rxErrs-in.Prev.rxErrs) / in.DtSec)
		}
		if in.Cur.txErrs >= in.Prev.txErrs {
			txErrRate = round1(float64(in.Cur.txErrs-in.Prev.txErrs) / in.DtSec)
		}
	}
	snap.NetworkPerf = &protocol.NetworkPerfCounters{
		RetransSegsPerSec: retransRate,
		OutSegsPerSec:     outRate,
		RetransPct:        retransPct,
		TcpEstablished:    est,
		TcpTimeWait:       tw,
		TcpCloseWait:      cw,
		RxErrPerSec:       rxErrRate,
		TxErrPerSec:       txErrRate,
	}

	// Disk IO
	snap.Disks = BuildDarwinDiskPerfStats(in.Prev.disks, in.Cur.disks, in.DtSec)

	// Processes
	running, blocked, dState, topCPU := ParseDarwinPSProcesses(in.PSOut)
	snap.DStateProcesses = dState
	snap.TopCPUProcesses = topCPU
	snap.ProcCounters = &protocol.ProcStatusCounters{
		ProcsRunning: running,
		ProcsBlocked: blocked,
	}

	return snap
}
