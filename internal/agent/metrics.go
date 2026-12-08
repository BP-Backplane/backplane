package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DiskIOStat captures live throughput, IOPS, queue depth, and utilization for a block device or md array.
type DiskIOStat struct {
	Name      string  `json:"name"`
	Kind      string  `json:"kind,omitempty"` // "disk" or "raid"
	Model     string  `json:"model,omitempty"`
	SizeBytes uint64  `json:"size_bytes,omitempty"`
	ReadBps   uint64  `json:"read_bps"`
	WriteBps  uint64  `json:"write_bps"`
	ReadIOPS  float64 `json:"read_iops"`
	WriteIOPS float64 `json:"write_iops"`
	InFlight  uint64  `json:"in_flight"`
	UtilPct   float64 `json:"util_pct"`
	AwaitMs   float64 `json:"await_ms,omitempty"`
}

type rawCPUStat struct {
	total uint64
	idle  uint64
}

type rawDiskCounter struct {
	readsComp  uint64
	readSec    uint64
	readMs     uint64
	writesComp uint64
	writeSec   uint64
	writeMs    uint64
	inFlight   uint64
	ioTicksMs  uint64
}

type rawProcIOCounter struct {
	readBytes  uint64
	writeBytes uint64
}

type rawProcCPUCounter struct {
	ticks     uint64 // utime + stime in kernel USER_HZ clock ticks
	startTime uint64 // field 22 in /proc/<pid>/stat, guards against PID reuse
}

type rawSocketCounter struct {
	pid  int
	sent uint64
	recv uint64
}

type sysMetricsTracker struct {
	mu sync.Mutex

	// Lightweight heartbeat delta state for disk throughput reporting
	prevDiskTime time.Time
	prevHBDisk   map[string]rawDiskCounter

	// On-demand snapshot delta state (for per-service / per-process / detailed device rates)
	prevSnapTime    time.Time
	prevSnapSysCPU  rawCPUStat
	prevSnapNet     map[string]NetInterfaceStat
	prevSnapDisk    map[string]rawDiskCounter
	prevSnapProcIO  map[int]rawProcIOCounter
	prevSnapProcCPU map[int]rawProcCPUCounter
	prevSnapSockets map[string]rawSocketCounter
}

var defaultMetricsTracker = &sysMetricsTracker{}

// CollectDiskThroughputDelta samples /proc/diskstats and computes physical read/write B/s and IOPS since last heartbeat.
func CollectDiskThroughputDelta() (readBps, writeBps uint64, iops float64) {
	if !procMetricsSupported() {
		// Non-Linux GOOS has no /proc/diskstats; report zero instead of reading
		// (or fabricating) nonexistent procfs data.
		return 0, 0, 0
	}
	now := time.Now()
	diskRaw, _ := os.ReadFile("/proc/diskstats")
	blockDevs := listMonitoredBlockDevices()
	diskMap := ParseProcDiskstats(string(diskRaw), blockDevs)

	defaultMetricsTracker.mu.Lock()
	defer defaultMetricsTracker.mu.Unlock()

	if !defaultMetricsTracker.prevDiskTime.IsZero() {
		dtSec := now.Sub(defaultMetricsTracker.prevDiskTime).Seconds()
		if dtSec > 0.1 {
			readBps, writeBps, iops = sumPhysicalDiskRateDelta(defaultMetricsTracker.prevHBDisk, diskMap, blockDevs, dtSec)
		}
	}
	defaultMetricsTracker.prevDiskTime = now
	defaultMetricsTracker.prevHBDisk = diskMap
	return readBps, writeBps, round1(iops)
}

func readProcCPUStat() (rawCPUStat, bool) {
	if !procMetricsSupported() {
		return rawCPUStat{}, false
	}
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return rawCPUStat{}, false
	}
	return ParseProcStatCPU(string(data))
}

// ParseProcStatCPU parses the aggregate `cpu` line of /proc/stat.
func ParseProcStatCPU(content string) (rawCPUStat, bool) {
	for _, line := range strings.Split(content, "\n") {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			return rawCPUStat{}, false
		}
		var total, idle uint64
		for i := 1; i < len(fields); i++ {
			v := parseUint64Safe(fields[i])
			total += v
			if i == 4 || i == 5 { // idle + iowait
				idle += v
			}
		}
		return rawCPUStat{total: total, idle: idle}, true
	}
	return rawCPUStat{}, false
}

func readProcMemStats() (usedBytes, totalBytes uint64, usedPct float64) {
	if !procMetricsSupported() {
		return 0, 0, 0
	}
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, 0
	}
	var availKB, freeKB, buffersKB, cachedKB uint64
	var hasAvail bool
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		valKB := parseUint64Safe(fields[1])
		switch fields[0] {
		case "MemTotal:":
			totalBytes = valKB * 1024
		case "MemAvailable:":
			availKB = valKB
			hasAvail = true
		case "MemFree:":
			freeKB = valKB
		case "Buffers:":
			buffersKB = valKB
		case "Cached:":
			cachedKB = valKB
		}
	}
	if totalBytes == 0 {
		return 0, 0, 0
	}
	var freeBytes uint64
	if hasAvail {
		freeBytes = availKB * 1024
	} else {
		freeBytes = (freeKB + buffersKB + cachedKB) * 1024
	}
	if totalBytes > freeBytes {
		usedBytes = totalBytes - freeBytes
	}
	usedPct = (float64(usedBytes) / float64(totalBytes)) * 100
	return usedBytes, totalBytes, usedPct
}

func listMonitoredBlockDevices() map[string]string {
	devs := make(map[string]string)
	if !procMetricsSupported() {
		return devs
	}
	entries, err := os.ReadDir("/sys/block")
	if err != nil {
		return devs
	}
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case strings.HasPrefix(name, "loop"),
			strings.HasPrefix(name, "ram"),
			strings.HasPrefix(name, "sr"),
			strings.HasPrefix(name, "fd"),
			strings.HasPrefix(name, "zram"),
			strings.HasPrefix(name, "dm-"):
			continue
		case strings.HasPrefix(name, "md"):
			devs[name] = "raid"
		default:
			devs[name] = "disk"
		}
	}
	return devs
}

// ParseProcDiskstats parses /proc/diskstats entries present in allowedDevs.
func ParseProcDiskstats(content string, allowedDevs map[string]string) map[string]rawDiskCounter {
	out := make(map[string]rawDiskCounter)
	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		fields := strings.Fields(strings.TrimSpace(rawLine))
		if len(fields) < 14 {
			continue
		}
		name := fields[2]
		if _, ok := allowedDevs[name]; !ok {
			continue
		}
		out[name] = rawDiskCounter{
			readsComp:  parseUint64Safe(fields[3]),
			readSec:    parseUint64Safe(fields[5]),
			readMs:     parseUint64Safe(fields[6]),
			writesComp: parseUint64Safe(fields[7]),
			writeSec:   parseUint64Safe(fields[9]),
			writeMs:    parseUint64Safe(fields[10]),
			inFlight:   parseUint64Safe(fields[11]),
			ioTicksMs:  parseUint64Safe(fields[12]),
		}
	}
	return out
}

func readBlockMeta(dev string) (model string, sizeBytes uint64) {
	if m, err := os.ReadFile(filepath.Join("/sys/block", dev, "device/model")); err == nil {
		model = strings.TrimSpace(string(m))
	}
	if secRaw, err := os.ReadFile(filepath.Join("/sys/block", dev, "size")); err == nil {
		sec := parseUint64Safe(string(secRaw))
		sizeBytes = sec * 512
	}
	return model, sizeBytes
}

func sumNetRateDelta(prev, cur map[string]NetInterfaceStat, dtSec float64) (rxBps, txBps uint64) {
	if len(prev) == 0 || dtSec <= 0 {
		return 0, 0
	}
	hasPhys := false
	for name := range cur {
		if name == "lo" {
			continue
		}
		if _, err := os.Stat(filepath.Join("/sys/class/net", name, "device")); err == nil {
			hasPhys = true
			break
		}
	}
	for name, c := range cur {
		if name == "lo" {
			continue
		}
		if hasPhys {
			if _, err := os.Stat(filepath.Join("/sys/class/net", name, "device")); err != nil {
				continue
			}
		} else if isVirtualBridgeOrVeth(name) {
			continue
		}
		p, ok := prev[name]
		if !ok {
			continue
		}
		if c.RxBytes >= p.RxBytes {
			rxBps += uint64(float64(c.RxBytes-p.RxBytes) / dtSec)
		}
		if c.TxBytes >= p.TxBytes {
			txBps += uint64(float64(c.TxBytes-p.TxBytes) / dtSec)
		}
	}
	return rxBps, txBps
}

func isVirtualBridgeOrVeth(name string) bool {
	for _, prefix := range []string{"veth", "docker", "br-", "virbr", "fwbr", "fwpr", "fwln", "tap"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func sumPhysicalDiskRateDelta(prev, cur map[string]rawDiskCounter, kinds map[string]string, dtSec float64) (readBps, writeBps uint64, iops float64) {
	if len(prev) == 0 || dtSec <= 0 {
		return 0, 0, 0
	}
	hasPhysicalDisk := false
	for name, kind := range kinds {
		if kind == "disk" {
			if _, ok := cur[name]; ok {
				hasPhysicalDisk = true
				break
			}
		}
	}
	for name, c := range cur {
		if hasPhysicalDisk && kinds[name] != "disk" {
			continue
		}
		p, ok := prev[name]
		if !ok {
			continue
		}
		if c.readSec >= p.readSec {
			readBps += uint64(float64((c.readSec-p.readSec)*512) / dtSec)
		}
		if c.writeSec >= p.writeSec {
			writeBps += uint64(float64((c.writeSec-p.writeSec)*512) / dtSec)
		}
		if c.readsComp >= p.readsComp {
			iops += float64(c.readsComp-p.readsComp) / dtSec
		}
		if c.writesComp >= p.writesComp {
			iops += float64(c.writesComp-p.writesComp) / dtSec
		}
	}
	return readBps, writeBps, iops
}

func buildDiskIOStats(prev, cur map[string]rawDiskCounter, kinds map[string]string, dtSec float64) []DiskIOStat {
	out := make([]DiskIOStat, 0, len(cur))
	for name, c := range cur {
		model, sizeBytes := readBlockMeta(name)
		st := DiskIOStat{
			Name:      name,
			Kind:      kinds[name],
			Model:     model,
			SizeBytes: sizeBytes,
			InFlight:  c.inFlight,
		}
		if p, ok := prev[name]; ok && dtSec > 0 {
			if c.readSec >= p.readSec {
				st.ReadBps = uint64(float64((c.readSec-p.readSec)*512) / dtSec)
			}
			if c.writeSec >= p.writeSec {
				st.WriteBps = uint64(float64((c.writeSec-p.writeSec)*512) / dtSec)
			}
			var dr, dw uint64
			if c.readsComp >= p.readsComp {
				dr = c.readsComp - p.readsComp
				st.ReadIOPS = round1(float64(dr) / dtSec)
			}
			if c.writesComp >= p.writesComp {
				dw = c.writesComp - p.writesComp
				st.WriteIOPS = round1(float64(dw) / dtSec)
			}
			if c.ioTicksMs >= p.ioTicksMs {
				util := (float64(c.ioTicksMs-p.ioTicksMs) / (dtSec * 1000)) * 100
				if util > 100 {
					util = 100
				}
				st.UtilPct = round1(util)
			}
			if dr+dw > 0 && c.readMs >= p.readMs && c.writeMs >= p.writeMs {
				st.AwaitMs = round1(float64((c.readMs-p.readMs)+(c.writeMs-p.writeMs)) / float64(dr+dw))
			}
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool {
		ti := out[i].ReadBps + out[i].WriteBps
		tj := out[j].ReadBps + out[j].WriteBps
		if ti != tj {
			return ti > tj
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func scanAllProcStats() (map[int]rawProcIOCounter, map[int]rawProcCPUCounter) {
	if !procMetricsSupported() {
		return nil, nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, nil
	}
	ioOut := make(map[int]rawProcIOCounter, 256)
	cpuOut := make(map[int]rawProcCPUCounter, 256)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/io", pid)); err == nil {
			if c, ok := ParseProcIO(string(data)); ok {
				ioOut[pid] = c
			}
		}
		if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
			if c, ok := ParseProcPIDStat(string(data)); ok {
				cpuOut[pid] = c
			}
		}
	}
	return ioOut, cpuOut
}

// ParseProcPIDStat extracts (utime+stime, starttime) from /proc/<pid>/stat, handling
// process comm names that contain spaces or parentheses by locating the last ')'.
func ParseProcPIDStat(content string) (rawProcCPUCounter, bool) {
	rp := strings.LastIndexByte(content, ')')
	if rp < 0 || rp+2 >= len(content) {
		return rawProcCPUCounter{}, false
	}
	// Fields after ") ": index 0 is state (field 3), so utime (14) = 11, stime (15) = 12, starttime (22) = 19.
	fields := strings.Fields(content[rp+2:])
	if len(fields) < 20 {
		return rawProcCPUCounter{}, false
	}
	utime := parseUint64Safe(fields[11])
	stime := parseUint64Safe(fields[12])
	startTime := parseUint64Safe(fields[19])
	return rawProcCPUCounter{
		ticks:     utime + stime,
		startTime: startTime,
	}, true
}

// ComputeProcessCPUPct computes real-time per-core CPU% (100% = 1 full core, matching `top`)
// from two /proc/<pid>/stat snapshots and the corresponding aggregate /proc/stat total delta.
func ComputeProcessCPUPct(prev, cur map[int]rawProcCPUCounter, sysTotalDelta uint64, numCPU int) map[int]float64 {
	out := make(map[int]float64, len(cur))
	if sysTotalDelta == 0 || numCPU <= 0 {
		return out
	}
	scale := float64(numCPU) * 100.0 / float64(sysTotalDelta)
	for pid, c := range cur {
		p, ok := prev[pid]
		if !ok || c.startTime != p.startTime {
			continue
		}
		if c.ticks >= p.ticks {
			pct := float64(c.ticks-p.ticks) * scale
			maxPct := float64(numCPU) * 100.0
			if pct > maxPct {
				pct = maxPct
			}
			out[pid] = round1(pct)
		} else {
			out[pid] = 0
		}
	}
	return out
}

func currentNumCPU() int {
	n := runtime.NumCPU()
	if n < 1 {
		return 1
	}
	return n
}

// ParseProcIO parses read_bytes and write_bytes from /proc/<pid>/io.
func ParseProcIO(content string) (rawProcIOCounter, bool) {
	var c rawProcIOCounter
	var seen int
	for _, line := range strings.Split(content, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "read_bytes":
			c.readBytes = parseUint64Safe(v)
			seen++
		case "write_bytes":
			c.writeBytes = parseUint64Safe(v)
			seen++
		}
	}
	return c, seen == 2
}

var (
	ssSocketPIDRe     = regexp.MustCompile(`pid=(\d+)`)
	ssBytesSentRe     = regexp.MustCompile(`\bbytes_sent:(\d+)`)
	ssBytesReceivedRe = regexp.MustCompile(`\bbytes_received:(\d+)`)
)

func collectTCPSocketCounters(ctx context.Context) map[string]rawSocketCounter {
	// Avoid `-H` for compatibility with CentOS/RHEL 7 iproute2 (< 4.17); ParseSSTinpOutput skips the header line.
	cmd := exec.CommandContext(ctx, "ss", "-tinp")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return ParseSSTinpOutput(string(out))
}

// ParseSSTinpOutput parses `ss -tinpH` two-line socket entries into per-socket counters keyed by tuple+pid.
func ParseSSTinpOutput(output string) map[string]rawSocketCounter {
	sockets := make(map[string]rawSocketCounter)
	lines := strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n")

	var curKey string
	var curPID int
	for _, rawLine := range lines {
		if rawLine == "" {
			continue
		}
		if rawLine[0] != ' ' && rawLine[0] != '\t' {
			fields := strings.Fields(rawLine)
			curKey = ""
			curPID = 0
			if len(fields) >= 6 {
				if m := ssSocketPIDRe.FindStringSubmatch(rawLine); len(m) == 2 {
					curPID, _ = strconv.Atoi(m[1])
					if curPID > 0 {
						curKey = fields[3] + "|" + fields[4] + "|" + m[1]
					}
				}
			}
			continue
		}
		if curKey == "" || curPID <= 0 {
			continue
		}
		var sent, recv uint64
		if m := ssBytesSentRe.FindStringSubmatch(rawLine); len(m) == 2 {
			sent = parseUint64Safe(m[1])
		}
		if m := ssBytesReceivedRe.FindStringSubmatch(rawLine); len(m) == 2 {
			recv = parseUint64Safe(m[1])
		}
		sockets[curKey] = rawSocketCounter{
			pid:  curPID,
			sent: sent,
			recv: recv,
		}
		curKey = ""
		curPID = 0
	}
	return sockets
}

func round1(v float64) float64 {
	return float64(int(v*10+0.5)) / 10
}
