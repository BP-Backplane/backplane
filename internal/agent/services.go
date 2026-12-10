package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BP-Backplane/backplane/internal/topology"
	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// ServiceUnit describes the runtime health, autostart state, and resource counters of a systemd service.
type ServiceUnit struct {
	Name          string `json:"name"`
	Description   string `json:"description,omitempty"`
	LoadState     string `json:"load_state"`
	ActiveState   string `json:"active_state"`
	SubState      string `json:"sub_state"`
	UnitFileState string `json:"unit_file_state,omitempty"`
	MainPID       int    `json:"main_pid,omitempty"`
	MemoryBytes   uint64 `json:"memory_bytes,omitempty"`
	CPUUsageNSec  uint64 `json:"cpu_usage_nsec,omitempty"`
	Restarts      int    `json:"restarts,omitempty"`
	ActiveSince   string `json:"active_since,omitempty"`
	DiskReadBps   uint64 `json:"disk_read_bps,omitempty"`
	DiskWriteBps  uint64 `json:"disk_write_bps,omitempty"`
	NetRxBps      uint64 `json:"net_rx_bps,omitempty"`
	NetTxBps      uint64 `json:"net_tx_bps,omitempty"`
	TCPConns      int    `json:"tcp_conns,omitempty"`
	// DisplayStartMode is the frozen web contract compatibility field: unit start
	// mode (systemd UnitFileState, launchd Disabled=false, OpenRC boot default).
	DisplayStartMode string `json:"start_mode,omitempty"`
	// DisplayName is the frozen web contract compatibility field: human-readable service name.
	DisplayName string `json:"display_name,omitempty"`
}

// ProcessMetric captures a single running process sorted for resource inspection.
type ProcessMetric struct {
	PID          int     `json:"pid"`
	PPID         int     `json:"ppid"`
	Command      string  `json:"command"`
	CPUPct       float64 `json:"cpu_pct"`
	MemPct       float64 `json:"mem_pct"`
	RSSBytes     uint64  `json:"rss_bytes"`
	Stat         string  `json:"stat"`
	Unit         string  `json:"unit,omitempty"`
	DiskReadBps  uint64  `json:"disk_read_bps,omitempty"`
	DiskWriteBps uint64  `json:"disk_write_bps,omitempty"`
	NetRxBps     uint64  `json:"net_rx_bps,omitempty"`
	NetTxBps     uint64  `json:"net_tx_bps,omitempty"`
}

// NetInterfaceStat records cumulative interface counters and live throughput from /proc/net/dev.
type NetInterfaceStat struct {
	Name      string `json:"name"`
	RxBytes   uint64 `json:"rx_bytes"`
	RxPackets uint64 `json:"rx_packets"`
	RxErrs    uint64 `json:"rx_errs"`
	RxDrop    uint64 `json:"rx_drop"`
	TxBytes   uint64 `json:"tx_bytes"`
	TxPackets uint64 `json:"tx_packets"`
	TxErrs    uint64 `json:"tx_errs"`
	TxDrop    uint64 `json:"tx_drop"`
	RxBps     uint64 `json:"rx_bps,omitempty"`
	TxBps     uint64 `json:"tx_bps,omitempty"`
}

// ServiceLogEntry represents one structured journald log entry for a systemd unit.
type ServiceLogEntry struct {
	Time       string `json:"time,omitempty"`
	Level      string `json:"level"`
	PID        string `json:"pid,omitempty"`
	Identifier string `json:"identifier,omitempty"`
	Message    string `json:"message"`
}

var validUnitNamePattern = regexp.MustCompile(`^[A-Za-z0-9@_.:-]+$`)

func checkServiceControlPolicy(unit, op string) (asyncRestart bool, errMsg string) {
	if isCoreBackplaneUnit(unit) {
		if op == "stop" || op == "disable" {
			return false, fmt.Sprintf("禁止停止或禁用 Backplane 核心服务 (%s)，仅允许重启", unit)
		}
		if op == "restart" {
			return true, ""
		}
	}
	return false, ""
}

func normalizeAndValidateUnitName(raw string) (string, error) {
	unit := strings.TrimSpace(raw)
	if unit == "" {
		return "", fmt.Errorf("请指定服务单元名称")
	}
	if len(unit) > 160 {
		return "", fmt.Errorf("服务单元名称过长")
	}
	if strings.HasPrefix(unit, "-") || strings.Contains(unit, "..") || strings.ContainsAny(unit, "/ \t\r\n") {
		return "", fmt.Errorf("无效的服务单元名称: %q", unit)
	}
	if !strings.HasSuffix(unit, ".service") {
		if strings.Contains(unit, ".") {
			return "", fmt.Errorf("仅支持 .service 类型的系统服务: %q", unit)
		}
		unit += ".service"
	}
	if !validUnitNamePattern.MatchString(unit) {
		return "", fmt.Errorf("服务单元名称包含非法字符: %q", unit)
	}
	return unit, nil
}

type snapFlight struct {
	done chan struct{}
	res  map[string]any
}

var (
	snapFlightMu sync.Mutex
	snapInFlight *snapFlight
	snapCached   map[string]any
	snapCachedAt time.Time
)

func collectServicesSnapshot(ctx context.Context) map[string]any {
	if !procMetricsSupported() {
		// Non-Linux GOOS: never read /proc. services.go is compiled everywhere
		// (the real per-platform snapshot backends live in tagged files); report
		// the platform as unsupported instead of pretending an empty list.
		return unsupportedSnapshot()
	}
	snapFlightMu.Lock()
	if snapCached != nil && time.Since(snapCachedAt) < 1500*time.Millisecond {
		cached := snapCached
		snapFlightMu.Unlock()
		return cached
	}
	if snapInFlight != nil {
		f := snapInFlight
		snapFlightMu.Unlock()
		select {
		case <-f.done:
			return f.res
		case <-ctx.Done():
			return map[string]any{}
		}
	}
	f := &snapFlight{done: make(chan struct{})}
	snapInFlight = f
	snapFlightMu.Unlock()

	res := collectServicesSnapshotOnce(ctx)

	snapFlightMu.Lock()
	f.res = res
	snapCached = res
	snapCachedAt = time.Now()
	snapInFlight = nil
	close(f.done)
	snapFlightMu.Unlock()
	return res
}

func collectServicesSnapshotOnce(ctx context.Context) map[string]any {
	blockDevs := listMonitoredBlockDevices()

	defaultMetricsTracker.mu.Lock()
	needsWarmup := defaultMetricsTracker.prevSnapTime.IsZero() || time.Since(defaultMetricsTracker.prevSnapTime) > 120*time.Second
	defaultMetricsTracker.mu.Unlock()

	if needsWarmup {
		t0 := time.Now()
		sysCPU0, _ := readProcCPUStat()
		netRaw0, _ := os.ReadFile("/proc/net/dev")
		net0 := make(map[string]NetInterfaceStat)
		for _, n := range ParseProcNetDev(string(netRaw0)) {
			net0[n.Name] = n
		}
		diskRaw0, _ := os.ReadFile("/proc/diskstats")
		disk0 := ParseProcDiskstats(string(diskRaw0), blockDevs)
		procIO0, procCPU0 := scanAllProcStats()
		sock0 := collectTCPSocketCounters(ctx)

		defaultMetricsTracker.mu.Lock()
		defaultMetricsTracker.prevSnapTime = t0
		defaultMetricsTracker.prevSnapSysCPU = sysCPU0
		defaultMetricsTracker.prevSnapNet = net0
		defaultMetricsTracker.prevSnapDisk = disk0
		defaultMetricsTracker.prevSnapProcIO = procIO0
		defaultMetricsTracker.prevSnapProcCPU = procCPU0
		defaultMetricsTracker.prevSnapSockets = sock0
		defaultMetricsTracker.mu.Unlock()
	}

	unitStatesCmd := exec.CommandContext(
		ctx,
		"systemctl",
		"list-unit-files",
		"--type=service",
		"--no-pager",
		"--no-legend",
		"--plain",
	)
	unitStatesCmd.Env = append(os.Environ(), "LC_ALL=C")
	unitStatesOut, _ := unitStatesCmd.Output()
	unitFileStates := ParseSystemctlUnitFiles(string(unitStatesOut))

	showCmd := exec.CommandContext(
		ctx,
		"systemctl",
		"show",
		"*.service",
		"--all",
		"--property=Id,Description,LoadState,ActiveState,SubState,UnitFileState,MainPID,MemoryCurrent,CPUUsageNSec,NRestarts,ActiveEnterTimestamp",
		"--no-pager",
	)
	showCmd.Env = append(os.Environ(), "LC_ALL=C")
	showOut, _ := showCmd.Output()
	services := MergeSystemdServices(ParseSystemctlShow(string(showOut)), unitFileStates)

	mainPIDToUnit := make(map[int]string, len(services))
	for _, svc := range services {
		if svc.MainPID > 0 {
			mainPIDToUnit[svc.MainPID] = svc.Name
		}
	}

	psCmd := exec.CommandContext(
		ctx,
		"ps",
		"-eo",
		"pid=,ppid=,comm=,%cpu=,%mem=,rss=,stat=",
	)
	psCmd.Env = append(os.Environ(), "LC_ALL=C")
	psOut, _ := psCmd.Output()

	if needsWarmup {
		defaultMetricsTracker.mu.Lock()
		elapsed := time.Since(defaultMetricsTracker.prevSnapTime)
		defaultMetricsTracker.mu.Unlock()
		if elapsed < 350*time.Millisecond {
			select {
			case <-ctx.Done():
			case <-time.After(350*time.Millisecond - elapsed):
			}
		}
	}

	now := time.Now()
	sysCPUCur, hasSysCPU := readProcCPUStat()
	netDevRaw, _ := os.ReadFile("/proc/net/dev")
	interfaces := ParseProcNetDev(string(netDevRaw))
	netCur := make(map[string]NetInterfaceStat, len(interfaces))
	for _, n := range interfaces {
		netCur[n.Name] = n
	}

	diskRaw, _ := os.ReadFile("/proc/diskstats")
	diskCur := ParseProcDiskstats(string(diskRaw), blockDevs)
	procIOCur, procCPUCur := scanAllProcStats()
	sockCur := collectTCPSocketCounters(ctx)

	defaultMetricsTracker.mu.Lock()
	prevTime := defaultMetricsTracker.prevSnapTime
	prevSysCPU := defaultMetricsTracker.prevSnapSysCPU
	prevNet := defaultMetricsTracker.prevSnapNet
	prevDisk := defaultMetricsTracker.prevSnapDisk
	prevProcIO := defaultMetricsTracker.prevSnapProcIO
	prevProcCPU := defaultMetricsTracker.prevSnapProcCPU
	prevSockets := defaultMetricsTracker.prevSnapSockets

	dtSec := now.Sub(prevTime).Seconds()
	defaultMetricsTracker.prevSnapTime = now
	defaultMetricsTracker.prevSnapSysCPU = sysCPUCur
	defaultMetricsTracker.prevSnapNet = netCur
	defaultMetricsTracker.prevSnapDisk = diskCur
	defaultMetricsTracker.prevSnapProcIO = procIOCur
	defaultMetricsTracker.prevSnapProcCPU = procCPUCur
	defaultMetricsTracker.prevSnapSockets = sockCur
	defaultMetricsTracker.mu.Unlock()

	var pidCPUPct map[int]float64
	if dtSec > 0.05 && hasSysCPU && sysCPUCur.total > prevSysCPU.total {
		pidCPUPct = ComputeProcessCPUPct(prevProcCPU, procCPUCur, sysCPUCur.total-prevSysCPU.total, currentNumCPU())
	}

	if dtSec <= 0.05 {
		dtSec = 0
	}

	// Calculate per-NIC RX/TX rates
	if dtSec > 0 {
		for i := range interfaces {
			if p, ok := prevNet[interfaces[i].Name]; ok {
				if interfaces[i].RxBytes >= p.RxBytes {
					interfaces[i].RxBps = uint64(float64(interfaces[i].RxBytes-p.RxBytes) / dtSec)
				}
				if interfaces[i].TxBytes >= p.TxBytes {
					interfaces[i].TxBps = uint64(float64(interfaces[i].TxBytes-p.TxBytes) / dtSec)
				}
			}
		}
	}

	disks := buildDiskIOStats(prevDisk, diskCur, blockDevs, dtSec)

	// Per-PID disk IO and socket network rates
	pidDiskReadBps := make(map[int]uint64)
	pidDiskWriteBps := make(map[int]uint64)
	if dtSec > 0 {
		for pid, cur := range procIOCur {
			p, ok := prevProcIO[pid]
			if !ok {
				continue
			}
			if cur.readBytes > p.readBytes {
				pidDiskReadBps[pid] = uint64(float64(cur.readBytes-p.readBytes) / dtSec)
			}
			if cur.writeBytes > p.writeBytes {
				pidDiskWriteBps[pid] = uint64(float64(cur.writeBytes-p.writeBytes) / dtSec)
			}
		}
	}

	pidNetRxBps := make(map[int]uint64)
	pidNetTxBps := make(map[int]uint64)
	pidTCPConns := make(map[int]int)
	for key, cur := range sockCur {
		pidTCPConns[cur.pid]++
		if dtSec <= 0 {
			continue
		}
		p, ok := prevSockets[key]
		if !ok {
			continue
		}
		if cur.recv > p.recv {
			pidNetRxBps[cur.pid] += uint64(float64(cur.recv-p.recv) / dtSec)
		}
		if cur.sent > p.sent {
			pidNetTxBps[cur.pid] += uint64(float64(cur.sent-p.sent) / dtSec)
		}
	}

	// Cache PID -> systemd unit resolution across processes, disk IO, and network sockets
	pidUnitCache := make(map[int]string, len(mainPIDToUnit)+64)
	for pid, unit := range mainPIDToUnit {
		pidUnitCache[pid] = unit
	}
	resolveUnit := func(pid int) string {
		if u, ok := pidUnitCache[pid]; ok {
			return u
		}
		u := lookupProcessCgroupUnit(pid)
		pidUnitCache[pid] = u
		return u
	}

	unitDiskRead := make(map[string]uint64)
	unitDiskWrite := make(map[string]uint64)
	for pid, rbps := range pidDiskReadBps {
		if rbps == 0 && pidDiskWriteBps[pid] == 0 {
			continue
		}
		if u := resolveUnit(pid); u != "" {
			unitDiskRead[u] += rbps
			unitDiskWrite[u] += pidDiskWriteBps[pid]
		}
	}
	for pid, wbps := range pidDiskWriteBps {
		if pidDiskReadBps[pid] > 0 || wbps == 0 {
			continue
		}
		if u := resolveUnit(pid); u != "" {
			unitDiskWrite[u] += wbps
		}
	}

	unitNetRx := make(map[string]uint64)
	unitNetTx := make(map[string]uint64)
	unitTCPConns := make(map[string]int)
	for pid, conns := range pidTCPConns {
		if u := resolveUnit(pid); u != "" {
			unitTCPConns[u] += conns
			unitNetRx[u] += pidNetRxBps[pid]
			unitNetTx[u] += pidNetTxBps[pid]
		}
	}

	for i := range services {
		name := services[i].Name
		services[i].DiskReadBps = unitDiskRead[name]
		services[i].DiskWriteBps = unitDiskWrite[name]
		services[i].NetRxBps = unitNetRx[name]
		services[i].NetTxBps = unitNetTx[name]
		services[i].TCPConns = unitTCPConns[name]
	}

	// Replace lifetime-average `ps %cpu` with real-time /proc/<pid>/stat delta BEFORE ranking top processes.
	rawProcs := ParsePSOutput(string(psOut))
	if len(pidCPUPct) > 0 {
		for i := range rawProcs {
			if livePct, ok := pidCPUPct[rawProcs[i].PID]; ok {
				rawProcs[i].CPUPct = livePct
			}
		}
	}
	processes := SelectTopProcesses(rawProcs, 60)
	for i := range processes {
		pid := processes[i].PID
		processes[i].Unit = resolveUnit(pid)
		processes[i].DiskReadBps = pidDiskReadBps[pid]
		processes[i].DiskWriteBps = pidDiskWriteBps[pid]
		processes[i].NetRxBps = pidNetRxBps[pid]
		processes[i].NetTxBps = pidNetTxBps[pid]
	}

	ports := topology.CollectListeningPorts()
	if ports == nil {
		ports = []protocol.PortBinding{}
	}

	return map[string]any{
		"services":           services,
		"processes":          processes,
		"ports":              ports,
		"interfaces":         interfaces,
		"disks":              disks,
		"service_manager":    "systemd",
		"platform_supported": true,
		"capabilities":       systemdCapabilities(),
	}
}

// procMetricsSupported guards every /proc-reading helper in services.go /
// metrics.go: only Linux exposes procfs. Callers on other GOOS bail out before
// touching /proc.
func procMetricsSupported() bool { return runtime.GOOS == "linux" }

// unsupportedSnapshot builds the explicit "platform not supported" snapshot
// (never a silently empty list) for platforms without a service backend.
func unsupportedSnapshot() map[string]any {
	return map[string]any{
		"services":           []ServiceUnit{},
		"processes":          []ProcessMetric{},
		"ports":              []protocol.PortBinding{},
		"interfaces":         []NetInterfaceStat{},
		"disks":              []DiskIOStat{},
		"service_manager":    "unsupported",
		"platform_supported": false,
		"capabilities":       map[string]bool{},
	}
}

// serviceSnapshotBase assembles the frozen top-level ServicesSnapshot fields
// (service_manager / platform_supported / capabilities) shared by every
// per-platform snapshot backend (Linux systemd/OpenRC, macOS launchd).
func serviceSnapshotBase(manager string, capabilities map[string]bool) map[string]any {
	return map[string]any{
		"service_manager":    manager,
		"platform_supported": true,
		"capabilities":       capabilities,
	}
}

// ParseSystemctlUnitFiles parses `systemctl list-unit-files --type=service --no-legend --plain`.
func ParseSystemctlUnitFiles(output string) map[string]string {
	states := make(map[string]string)
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		fields := strings.Fields(strings.TrimSpace(rawLine))
		if len(fields) < 2 {
			continue
		}
		name := fields[0]
		state := fields[1]
		if !strings.HasSuffix(name, ".service") || strings.HasSuffix(name, "@.service") {
			continue
		}
		states[name] = state
	}
	return states
}

// ParseSystemctlShow parses blank-line-separated `systemctl show` property stanzas.
func ParseSystemctlShow(output string) []ServiceUnit {
	var units []ServiceUnit
	blocks := strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n\n")
	for _, block := range blocks {
		if strings.TrimSpace(block) == "" {
			continue
		}
		var unit ServiceUnit
		for _, line := range strings.Split(block, "\n") {
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			v = strings.TrimSpace(v)
			switch k {
			case "Id":
				unit.Name = v
			case "Description":
				unit.Description = v
			case "LoadState":
				unit.LoadState = v
			case "ActiveState":
				unit.ActiveState = v
			case "SubState":
				unit.SubState = v
			case "UnitFileState":
				unit.UnitFileState = v
			case "MainPID":
				unit.MainPID, _ = strconv.Atoi(v)
			case "MemoryCurrent":
				unit.MemoryBytes = parseSystemdCounter(v)
			case "CPUUsageNSec":
				unit.CPUUsageNSec = parseSystemdCounter(v)
			case "NRestarts":
				unit.Restarts, _ = strconv.Atoi(v)
			case "ActiveEnterTimestamp":
				if v != "" && !strings.EqualFold(v, "[not set]") {
					unit.ActiveSince = v
				}
			}
		}
		if unit.Name == "" || unit.LoadState == "not-found" {
			continue
		}
		units = append(units, unit)
	}
	return units
}

func parseSystemdCounter(v string) uint64 {
	if v == "" || v == "[not set]" || v == "infinity" {
		return 0
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil || n >= (1<<60) {
		return 0
	}
	return n
}

// MergeSystemdServices merges loaded service properties with unit-file enablement states and sorts them.
func MergeSystemdServices(loaded []ServiceUnit, unitFiles map[string]string) []ServiceUnit {
	byName := make(map[string]ServiceUnit, len(loaded)+len(unitFiles))
	for _, u := range loaded {
		if u.UnitFileState == "" {
			if fs, ok := unitFiles[u.Name]; ok {
				u.UnitFileState = fs
			}
		}
		byName[u.Name] = u
	}
	for name, state := range unitFiles {
		if _, exists := byName[name]; exists {
			continue
		}
		loadState := "unloaded"
		switch strings.ToLower(strings.TrimSpace(state)) {
		case "masked", "masked-runtime":
			loadState = "masked"
		case "bad", "invalid":
			loadState = "error"
		}
		byName[name] = ServiceUnit{
			Name:          name,
			LoadState:     loadState,
			ActiveState:   "inactive",
			SubState:      "dead",
			UnitFileState: state,
		}
	}

	out := make([]ServiceUnit, 0, len(byName))
	for _, u := range byName {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := serviceSortRank(out[i]), serviceSortRank(out[j])
		if ri != rj {
			return ri < rj
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func serviceSortRank(u ServiceUnit) int {
	switch {
	case u.ActiveState == "failed":
		return 0
	case u.ActiveState == "active" && u.SubState == "running":
		return 1
	case u.ActiveState == "active":
		return 2
	case u.UnitFileState == "enabled":
		return 3
	default:
		return 4
	}
}

// ParsePSOutput parses `ps -eo pid=,ppid=,comm=,%cpu=,%mem=,rss=,stat=` lines.
func ParsePSOutput(output string) []ProcessMetric {
	var procs []ProcessMetric
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		fields := strings.Fields(strings.TrimSpace(rawLine))
		if len(fields) < 7 {
			continue
		}
		n := len(fields)
		stat := fields[n-1]
		rssKB, err1 := strconv.ParseUint(fields[n-2], 10, 64)
		memPct, err2 := strconv.ParseFloat(fields[n-3], 64)
		cpuPct, err3 := strconv.ParseFloat(fields[n-4], 64)
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		pid, err4 := strconv.Atoi(fields[0])
		ppid, err5 := strconv.Atoi(fields[1])
		if err4 != nil || err5 != nil {
			continue
		}
		cmd := strings.Join(fields[2:n-4], " ")
		procs = append(procs, ProcessMetric{
			PID:      pid,
			PPID:     ppid,
			Command:  cmd,
			CPUPct:   cpuPct,
			MemPct:   memPct,
			RSSBytes: rssKB * 1024,
			Stat:     stat,
		})
	}
	return procs
}

// SelectTopProcesses returns the union of top CPU and top memory processes, sorted by CPU desc then RSS desc.
func SelectTopProcesses(all []ProcessMetric, limit int) []ProcessMetric {
	if len(all) == 0 {
		return []ProcessMetric{}
	}
	byCPU := append([]ProcessMetric(nil), all...)
	sort.Slice(byCPU, func(i, j int) bool {
		if byCPU[i].CPUPct != byCPU[j].CPUPct {
			return byCPU[i].CPUPct > byCPU[j].CPUPct
		}
		return byCPU[i].RSSBytes > byCPU[j].RSSBytes
	})
	byMem := append([]ProcessMetric(nil), all...)
	sort.Slice(byMem, func(i, j int) bool {
		if byMem[i].RSSBytes != byMem[j].RSSBytes {
			return byMem[i].RSSBytes > byMem[j].RSSBytes
		}
		return byMem[i].CPUPct > byMem[j].CPUPct
	})

	half := limit / 2
	if half < 15 {
		half = 15
	}
	seen := make(map[int]struct{}, limit)
	var picked []ProcessMetric
	for i := 0; i < len(byCPU) && i < limit; i++ {
		if _, ok := seen[byCPU[i].PID]; ok {
			continue
		}
		seen[byCPU[i].PID] = struct{}{}
		picked = append(picked, byCPU[i])
	}
	for i := 0; i < len(byMem) && i < half; i++ {
		if _, ok := seen[byMem[i].PID]; ok {
			continue
		}
		seen[byMem[i].PID] = struct{}{}
		picked = append(picked, byMem[i])
	}
	sort.Slice(picked, func(i, j int) bool {
		if picked[i].CPUPct != picked[j].CPUPct {
			return picked[i].CPUPct > picked[j].CPUPct
		}
		return picked[i].RSSBytes > picked[j].RSSBytes
	})
	if limit > 0 && len(picked) > limit {
		picked = picked[:limit]
	}
	return picked
}

func lookupProcessCgroupUnit(pid int) string {
	if !procMetricsSupported() {
		return ""
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return ""
	}
	return parseCgroupServiceUnit(string(data))
}

func parseCgroupServiceUnit(content string) string {
	for _, line := range strings.Split(content, "\n") {
		idx := strings.LastIndexByte(line, ':')
		if idx < 0 {
			continue
		}
		path := strings.TrimSpace(line[idx+1:])
		for _, seg := range strings.Split(path, "/") {
			if strings.HasSuffix(seg, ".service") {
				return seg
			}
		}
	}
	return ""
}

// ParseProcNetDev parses /proc/net/dev interface byte, packet, error, and drop statistics.
func ParseProcNetDev(content string) []NetInterfaceStat {
	var stats []NetInterfaceStat
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	for _, rawLine := range lines {
		colon := strings.IndexByte(rawLine, ':')
		if colon <= 0 {
			continue
		}
		name := strings.TrimSpace(rawLine[:colon])
		if name == "" || name == "face" {
			continue
		}
		fields := strings.Fields(rawLine[colon+1:])
		if len(fields) < 12 {
			continue
		}
		stats = append(stats, NetInterfaceStat{
			Name:      name,
			RxBytes:   parseUint64Safe(fields[0]),
			RxPackets: parseUint64Safe(fields[1]),
			RxErrs:    parseUint64Safe(fields[2]),
			RxDrop:    parseUint64Safe(fields[3]),
			TxBytes:   parseUint64Safe(fields[8]),
			TxPackets: parseUint64Safe(fields[9]),
			TxErrs:    parseUint64Safe(fields[10]),
			TxDrop:    parseUint64Safe(fields[11]),
		})
	}
	return stats
}

func parseUint64Safe(s string) uint64 {
	v, _ := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	return v
}

var syslogPriorityLabels = map[string]string{
	"0": "emerg",
	"1": "alert",
	"2": "crit",
	"3": "err",
	"4": "warn",
	"5": "notice",
	"6": "info",
	"7": "debug",
}

// ParseJournalctlJSONOutput parses NDJSON lines produced by `journalctl -o json`.
func ParseJournalctlJSONOutput(output string) []ServiceLogEntry {
	var entries []ServiceLogEntry
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(line), &doc); err != nil {
			continue
		}
		msg := extractJournalMessage(doc["MESSAGE"])
		if msg == "" {
			continue
		}
		prio, _ := doc["PRIORITY"].(string)
		lvl := syslogPriorityLabels[strings.TrimSpace(prio)]
		if lvl == "" {
			lvl = "info"
		}
		ts := ""
		if rawUS, ok := doc["__REALTIME_TIMESTAMP"].(string); ok {
			if us, err := strconv.ParseInt(rawUS, 10, 64); err == nil && us > 0 {
				ts = time.UnixMicro(us).Local().Format("2006-01-02 15:04:05")
			}
		}
		pid, _ := doc["_PID"].(string)
		ident, _ := doc["SYSLOG_IDENTIFIER"].(string)
		if ident == "" {
			ident, _ = doc["_COMM"].(string)
		}
		entries = append(entries, ServiceLogEntry{
			Time:       ts,
			Level:      lvl,
			PID:        pid,
			Identifier: ident,
			Message:    msg,
		})
	}
	return entries
}

func extractJournalMessage(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case []any:
		buf := make([]byte, 0, len(val))
		for _, item := range val {
			if f, ok := item.(float64); ok && f >= 0 && f <= 255 {
				buf = append(buf, byte(f))
			}
		}
		return string(buf)
	default:
		return ""
	}
}

// ParseJournalctlTextOutput serves as a fallback parser when `journalctl -o json` is unavailable.
func ParseJournalctlTextOutput(output string) []ServiceLogEntry {
	var entries []ServiceLogEntry
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "-- ") {
			continue
		}
		// short-iso output carries no priority field; don't guess one from keywords.
		lvl := "unknown"
		entries = append(entries, ServiceLogEntry{
			Level:   lvl,
			Message: line,
		})
	}
	return entries
}
