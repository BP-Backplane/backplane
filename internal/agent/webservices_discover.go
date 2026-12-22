package agent

// Web-service discovery, shared helpers, and (on Linux) the /proc-based
// process/listener scan. On non-Linux platforms DiscoverWebServices degrades
// to an empty list via procMetricsSupported(); nothing panics and no
// discovery is ever fabricated.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// webSvcKindMatch is one per-kind cmdline matcher, evaluated in order.
type webSvcKindMatch struct {
	kind    string
	matches func(comm string, cmdline string) bool
}

var webSvcLinuxMatchers = []webSvcKindMatch{
	{protocol.WebSvcKindNginx, func(comm, cmdline string) bool {
		// master process style "nginx: master process ..." + plain comm
		return comm == "nginx" || strings.HasPrefix(cmdline, "nginx:") || strings.HasPrefix(cmdline, "nginx -")
	}},
	{protocol.WebSvcKindApache, func(comm, cmdline string) bool {
		// Debian apache2 and RHEL httpd masters
		return comm == "httpd" || comm == "apache2" ||
			strings.HasPrefix(cmdline, "/usr/sbin/apache2") ||
			strings.HasPrefix(cmdline, "/usr/sbin/httpd")
	}},
	{protocol.WebSvcKindPHPFPM, func(comm, cmdline string) bool {
		// comm is truncated to 15 chars: "php-fpm: pool www"
		return strings.HasPrefix(comm, "php-fpm") || strings.HasPrefix(comm, "phpfpm") ||
			strings.HasPrefix(cmdline, "php-fpm:")
	}},
	{protocol.WebSvcKindMySQL, func(comm, cmdline string) bool {
		return comm == "mysqld" || comm == "mariadbd" ||
			strings.HasPrefix(cmdline, "mysqld ") || strings.HasPrefix(cmdline, "mariadbd ")
	}},
	{protocol.WebSvcKindTomcat, func(comm, cmdline string) bool {
		// Java process hosting Tomcat bootstrap
		return strings.Contains(cmdline, "org.apache.catalina.startup.Bootstrap")
	}},
}

// DiscoverWebServices scans the local process table for web-service workloads
// and returns deduplicated discovery candidates ordered by kind. Non-Linux
// platforms (no /proc) degrade to an empty list — never fabricated entries.
func DiscoverWebServices(ctx context.Context) []protocol.WebSvcDiscovery {
	if !procMetricsSupported() {
		return []protocol.WebSvcDiscovery{}
	}
	return discoverWebServicesLinux(ctx)
}

// discoverWebServicesLinux is the Linux /proc scan, extracted so tests can
// exercise the aggregation steps with injected per-process data.
func discoverWebServicesLinux(ctx context.Context) []protocol.WebSvcDiscovery {
	pids := listWebSvcLinuxPids()
	if len(pids) == 0 {
		return []protocol.WebSvcDiscovery{}
	}
	listeners := webSvcListenPortOwners()

	type acc struct {
		d   protocol.WebSvcDiscovery
		set map[string]bool
	}
	byKey := map[string]*acc{}
	var order []string

	getAcc := func(kind, name string) *acc {
		key := kind + "|" + name
		if a, ok := byKey[key]; ok {
			return a
		}
		a := &acc{
			d: protocol.WebSvcDiscovery{
				ID:     "proc:" + kind + ":" + name,
				Kind:   kind,
				Name:   name,
				PIDs:   []int{},
				Status: "running",
			},
			set: map[string]bool{},
		}
		byKey[key] = a
		order = append(order, key)
		return a
	}

	for _, pid := range pids {
		if ctx.Err() != nil {
			break
		}
		comm, cmdline, ok := webSvcReadProcExeAndCmdline(pid)
		if !ok {
			continue
		}
		var kind string
		for _, m := range webSvcLinuxMatchers {
			if m.matches(comm, cmdline) {
				kind = m.kind
				break
			}
		}
		if kind == "" {
			continue
		}
		name := webSvcNameFromCmdline(kind, comm)
		a := getAcc(kind, name)
		pidKey := "pid:" + strconv.Itoa(pid)
		if !a.set[pidKey] {
			a.set[pidKey] = true
			a.d.PIDs = append(a.d.PIDs, pid)
		}
		if a.d.UnitName == "" {
			a.d.UnitName = lookupProcessCgroupUnit(pid)
		}
		for _, port := range webSvcPortsOwnedBy(listeners, pid) {
			portKey := "port:" + strconv.Itoa(port)
			if !a.set[portKey] {
				a.set[portKey] = true
				a.d.ListenPorts = append(a.d.ListenPorts, port)
			}
		}
	}

	out := make([]protocol.WebSvcDiscovery, 0, len(order))
	for _, key := range order {
		a := byKey[key]
		a.set = nil
		sort.Ints(a.d.ListenPorts)
		a.d.Endpoints = webSvcDefaultEndpoints(a.d.Kind)
		out = append(out, a.d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return webSvcKindRank(out[i].Kind) < webSvcKindRank(out[j].Kind)
		}
		return out[i].Name < out[j].Name
	})
	return webSvcAttachUnits(ctx, out)
}

// webSvcDefaultEndpoints lists candidate status URLs for a kind.
func webSvcDefaultEndpoints(kind string) []string {
	var eps []string
	for _, p := range webSvcDefaultStatusPaths[kind] {
		eps = append(eps, "http://127.0.0.1"+p)
	}
	return eps
}

func webSvcKindRank(kind string) int {
	for i, k := range webSvcKnownKinds() {
		if k == kind {
			return i
		}
	}
	return len(webSvcKnownKinds())
}

// webSvcNameFromCmdline derives a display name per kind (cmdline currently
// unused, kept as caller context — name comes from comm or kind).
func webSvcNameFromCmdline(kind, comm string) string {
	if kind == protocol.WebSvcKindTomcat {
		return "tomcat"
	}
	if comm != "" {
		return comm
	}
	return kind
}

// webSvcReadProcExeAndCmdline reads /proc/<pid>/comm and /proc/<pid>/cmdline;
// ok=false when the process vanished.
func webSvcReadProcExeAndCmdline(pid int) (comm string, cmdline string, ok bool) {
	commBytes, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "comm"))
	if err != nil {
		return "", "", false
	}
	comm = strings.TrimSpace(string(commBytes))
	cmdBytes, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err == nil && len(cmdBytes) > 0 {
		// cmdline is NUL-separated; normalize to space-separated for matching.
		cmdline = strings.TrimSpace(strings.ReplaceAll(string(cmdBytes), "\x00", " "))
	}
	return comm, cmdline, true
}

type webSvcSocketOwner struct {
	inode string
	pid   int
	port  int
}

// webSvcListenPortOwners maps listening socket inode -> (pid, port) by
// intersecting /proc/net/tcp{,6} LISTEN entries with /proc/<pid>/fd symlink
// targets. Returns nil when neither table is readable.
func webSvcListenPortOwners() map[string]webSvcSocketOwner {
	inoToPort := webSvcListenInodes()
	if len(inoToPort) == 0 {
		return nil
	}
	owners := map[string]webSvcSocketOwner{}
	for _, pid := range listWebSvcLinuxPids() {
		fdDir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
		entries, err := os.ReadDir(fdDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			target, err := os.Readlink(filepath.Join(fdDir, e.Name()))
			if err != nil || !strings.HasPrefix(target, "socket:[") {
				continue
			}
			ino := strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]")
			if port, ok := inoToPort[ino]; ok {
				owners[ino] = webSvcSocketOwner{inode: ino, pid: pid, port: port}
			}
		}
	}
	return owners
}

// webSvcListenInodes parses /proc/net/tcp and /proc/net/tcp6 LISTEN rows into
// inode -> port.
func webSvcListenInodes() map[string]int {
	inoToPort := map[string]int{}
	for _, file := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		lines := strings.Split(string(data), "\n")
		for i := 1; i < len(lines); i++ {
			fields := strings.Fields(lines[i])
			if len(fields) < 10 || fields[3] != "0A" { // 0A = TCP LISTEN
				continue
			}
			colon := strings.LastIndexByte(fields[1], ':')
			if colon < 0 {
				continue
			}
			port, err := strconv.ParseUint(fields[1][colon+1:], 16, 32)
			if err != nil {
				continue
			}
			if _, dup := inoToPort[fields[9]]; !dup {
				inoToPort[fields[9]] = int(port)
			}
		}
	}
	return inoToPort
}

func webSvcPortsOwnedBy(owners map[string]webSvcSocketOwner, pid int) []int {
	var ports []int
	for _, o := range owners {
		if o.pid == pid {
			ports = append(ports, o.port)
		}
	}
	sort.Ints(ports)
	return ports
}

// listWebSvcLinuxPids lists numeric /proc pid directories.
func listWebSvcLinuxPids() []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

// webSvcAttachUnits links active systemd units of known kinds into the
// discovery list: fills missing unit_name on process matches and appends
// running units whose processes were not matched. Gracefully no-ops when
// systemctl is unavailable (non-systemd hosts, non-Linux).
func webSvcAttachUnits(ctx context.Context, discoveries []protocol.WebSvcDiscovery) []protocol.WebSvcDiscovery {
	for _, kind := range webSvcKnownKinds() {
		unit := webSvcSystemdUnitForKind(ctx, kind)
		if unit == "" {
			continue
		}
		linked := false
		for i := range discoveries {
			if discoveries[i].Kind == kind {
				if discoveries[i].UnitName == "" {
					discoveries[i].UnitName = unit
				}
				linked = true
			}
		}
		if !linked {
			discoveries = append(discoveries, protocol.WebSvcDiscovery{
				ID:        "unit:" + kind + ":" + strings.TrimSuffix(unit, ".service"),
				Kind:      kind,
				Name:      strings.TrimSuffix(unit, ".service"),
				UnitName:  unit,
				PIDs:      []int{},
				Endpoints: webSvcDefaultEndpoints(kind),
				Status:    "running",
			})
		}
	}
	return discoveries
}

// webSvcSystemdUnitForKind returns the active systemd unit whose name matches a
// kind, or "" when systemd is unavailable or no matching unit is active.
func webSvcSystemdUnitForKind(ctx context.Context, kind string) string {
	if !procMetricsSupported() {
		return ""
	}
	cmd := exec.CommandContext(ctx, "systemctl", "show", "*.service",
		"--all", "--property=Id,ActiveState", "--no-pager")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "" // canceled before/while systemctl ran
	}
	if err != nil && len(out) == 0 {
		return ""
	}
	for _, u := range ParseSystemctlShow(string(out)) {
		if u.ActiveState != "active" {
			continue
		}
		base := strings.TrimSuffix(u.Name, ".service")
		for _, pat := range webSvcUnitNamePatterns(kind) {
			if strings.Contains(base, pat) {
				return u.Name
			}
		}
	}
	return ""
}

// webSvcUnitNamePatterns lists systemd unit name substrings per kind.
func webSvcUnitNamePatterns(kind string) []string {
	switch kind {
	case protocol.WebSvcKindNginx:
		return []string{"nginx"}
	case protocol.WebSvcKindApache:
		return []string{"apache2", "httpd"}
	case protocol.WebSvcKindPHPFPM:
		return []string{"php-fpm", "phpfpm"}
	case protocol.WebSvcKindMySQL:
		return []string{"mysql", "mariadb"}
	case protocol.WebSvcKindTomcat:
		return []string{"tomcat"}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Process base probe (platform-guarded)
// ---------------------------------------------------------------------------

// webSvcProcessBaseResult is the zero-intrusion process footprint collected
// from /proc; Available=false on non-Linux or when no process matched.
type webSvcProcessBaseResult struct {
	Available   bool
	WorkerCount int
	RSSBytes    uint64
	Threads     int
	OpenFds     int // -1 when unavailable
	ActiveConns int // -1 when unavailable
}

// webSvcProbeProcessBase collects the process footprint for one target.
// Non-Linux platforms always return Available=false (graceful degradation).
func webSvcProbeProcessBase(ctx context.Context, t webSvcTarget) webSvcProcessBaseResult {
	if !procMetricsSupported() {
		return webSvcProcessBaseResult{OpenFds: -1, ActiveConns: -1}
	}
	pids := webSvcTargetPids(ctx, t)
	if len(pids) == 0 {
		return webSvcProcessBaseResult{OpenFds: -1, ActiveConns: -1}
	}
	var agg webSvcProcessBaseResult
	agg.Available = true
	agg.OpenFds = -1
	agg.ActiveConns = -1
	conns := map[int]bool{}
	fdSum := 0
	fdOK := false
	for _, pid := range pids {
		status, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
		if err != nil {
			continue
		}
		content := string(status)
		agg.WorkerCount++
		agg.RSSBytes += parseProcStatusMem(content)
		agg.Threads += parseProcStatusThreads(content)
		if n := countProcFds(pid); n >= 0 {
			fdSum += n
			fdOK = true
		}
		for _, port := range webSvcListenPortsOfPid(pid) {
			conns[port] = true
		}
	}
	if fdOK {
		agg.OpenFds = fdSum
	}
	// active_conns: established sockets on any of the target's listen ports.
	if len(conns) > 0 {
		total := 0
		for _, file := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
			data, err := os.ReadFile(file)
			if err != nil {
				continue
			}
			for port := range conns {
				total += parseProcNetTcpEstablished(string(data), port)
			}
		}
		agg.ActiveConns = total
	}
	return agg
}

// webSvcTargetPids resolves target pids: explicit discovery PIDs when the
// target id matches a discovery entry, otherwise a kind-based process scan.
func webSvcTargetPids(ctx context.Context, t webSvcTarget) []int {
	if !procMetricsSupported() || !webSvcIsKnownKind(t.Kind) {
		return nil
	}
	var pids []int
	for _, pid := range listWebSvcLinuxPids() {
		if ctx.Err() != nil {
			break // respect cancellation so the 30s command timeout is real
		}
		comm, cmdline, ok := webSvcReadProcExeAndCmdline(pid)
		if !ok {
			continue
		}
		for _, m := range webSvcLinuxMatchers {
			if m.kind == t.Kind && m.matches(comm, cmdline) {
				pids = append(pids, pid)
				break
			}
		}
	}
	return pids
}

// webSvcListenPortsOfPid lists TCP LISTEN ports owned by a pid via /proc fd
// socket inodes.
func webSvcListenPortsOfPid(pid int) []int {
	inoToPort := webSvcListenInodes()
	var ports []int
	fdDir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		target, err := os.Readlink(filepath.Join(fdDir, e.Name()))
		if err != nil || !strings.HasPrefix(target, "socket:[") {
			continue
		}
		ino := strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]")
		if port, ok := inoToPort[ino]; ok {
			ports = append(ports, port)
		}
	}
	return ports
}

// countProcFds counts readable entries in /proc/<pid>/fd; -1 when unreadable.
func countProcFds(pid int) int {
	entries, err := os.ReadDir(filepath.Join("/proc", strconv.Itoa(pid), "fd"))
	if err != nil {
		return -1
	}
	return len(entries)
}
