package agent

// Shared, platform-independent models and pure-text parsers for the web-service
// discovery / metrics module. Platform probing lives in webservices_discover*.go
// (discovery) and webservices_collect.go (metrics), and the master commands are
// registered in command_webservices.go. Nothing in this file touches /proc or
// external processes, which keeps the whole module cross-compile safe.

import (
	"encoding/json"
	"encoding/xml"
	"net/url"
	"strconv"
	"strings"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// Default per-kind status endpoints probed when the target config provides no
// explicit status_url. MySQL has no HTTP endpoint (it uses credentials).
var webSvcDefaultStatusPaths = map[string][]string{
	protocol.WebSvcKindNginx:  {"/nginx_status", "/stub_status"},
	protocol.WebSvcKindApache: {"/server-status?auto"},
	protocol.WebSvcKindPHPFPM: {"/status?json", "/status"},
	protocol.WebSvcKindTomcat: {"/manager/status?XML=true"},
}

// webSvcDefaultPorts lists common listen ports per kind, used by the
// platform-safe fallback discovery to flag candidate listeners.
var webSvcDefaultPorts = map[string][]int{
	protocol.WebSvcKindNginx:  {80, 443, 8080},
	protocol.WebSvcKindApache: {80, 443, 8080},
	protocol.WebSvcKindPHPFPM: {9000},
	protocol.WebSvcKindMySQL:  {3306},
	protocol.WebSvcKindTomcat: {8080, 8005, 8009},
}

// webSvcKnownKinds returns all known kinds in stable order.
func webSvcKnownKinds() []string {
	return []string{
		protocol.WebSvcKindNginx,
		protocol.WebSvcKindApache,
		protocol.WebSvcKindPHPFPM,
		protocol.WebSvcKindMySQL,
		protocol.WebSvcKindTomcat,
	}
}

// webSvcIsKnownKind reports whether kind is one of the supported service kinds.
func webSvcIsKnownKind(kind string) bool {
	for _, k := range webSvcKnownKinds() {
		if k == kind {
			return true
		}
	}
	return false
}

// webSvcTarget is the normalized per-target probing input, decoded from
// protocol.WebSvcTargetConfig received in req.Params["targets"].
type webSvcTarget struct {
	ID        string
	Kind     string
	Name     string
	StatusURL string
	SocketPath string
	Host     string
	Port     int
	Username string
	Password string
	APIKey   string
	Enabled  bool
}

func webSvcTargetFromProto(cfg protocol.WebSvcTargetConfig) webSvcTarget {
	return webSvcTarget{
		ID:        cfg.ID,
		Kind:     cfg.Kind,
		Name:     cfg.Name,
		StatusURL: cfg.StatusURL,
		SocketPath: cfg.SocketPath,
		Host:     cfg.Host,
		Port:     cfg.Port,
		Username: cfg.Username,
		Password: cfg.Password,
		APIKey:   cfg.APIKey,
		Enabled:  cfg.Enabled,
	}
}

func (t webSvcTarget) displayName() string {
	if t.Name != "" {
		return t.Name
	}
	if t.ID != "" {
		return t.ID
	}
	return t.Kind
}

// statusCandidateURLs returns probe URLs to try for this target: first the
// explicitly configured status_url (if any), then per-kind default paths on the
// host/port implied by the target (defaulting to localhost).
func (t webSvcTarget) statusCandidateURLs() []string {
	var urls []string
	if t.StatusURL != "" {
		urls = append(urls, t.StatusURL)
	}
	host := t.Host
	if host == "" || host == "0.0.0.0" || host == "::" || host == "*" {
		host = "127.0.0.1"
	}
	// When an explicit status_url is configured it defines reachability too:
	// defaults derive from the same host:port instead of hardcoded localhost.
	if t.StatusURL != "" {
		if u, err := url.Parse(t.StatusURL); err == nil && u.Host != "" {
			host = u.Hostname()
			if p := u.Port(); p != "" {
				if n, err := strconv.Atoi(p); err == nil {
					t.Port = n
				}
			}
		}
	}
	port := t.Port
	if port == 0 {
		port = 80
		if t.Kind == protocol.WebSvcKindPHPFPM {
			port = 9000
		}
	}
	for _, p := range webSvcDefaultStatusPaths[t.Kind] {
		urls = append(urls, "http://"+host+":"+strconv.Itoa(port)+p)
	}
	return urls
}

// ---------------------------------------------------------------------------
// Process base probe helpers (Linux; guarded by procMetricsSupported at call
// sites so this file stays cross-platform)
// ---------------------------------------------------------------------------

// webSvcProcBase is the aggregated per-process footprint collected from /proc
// for the process_probe fallback path.
type webSvcProcBase struct {
	WorkerCount int
	RSSBytes    uint64
	Threads     int
	OpenFds     int // -1 when unavailable
	ActiveConns int // -1 when unavailable
}

// parseProcStatusMem parses VmRSS from /proc/<pid>/status content (kB units).
func parseProcStatusMem(content string) uint64 {
	for _, line := range strings.Split(content, "\n") {
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "VmRSS:"))
		if len(fields) >= 1 {
			kb, err := strconv.ParseUint(fields[0], 10, 64)
			if err == nil {
				return kb * 1024
			}
		}
	}
	return 0
}

// parseProcStatusThreads parses the Threads counter from /proc/<pid>/status.
func parseProcStatusThreads(content string) int {
	for _, line := range strings.Split(content, "\n") {
		if !strings.HasPrefix(line, "Threads:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "Threads:"))
		if len(fields) >= 1 {
			n, _ := strconv.Atoi(fields[0])
			return n
		}
	}
	return 0
}

// parseProcNetTcpEstablished counts ESTABLISHED (state 01) sockets whose local
// port matches, from the content of /proc/net/tcp or /proc/net/tcp6 (the
// header line is skipped).
func parseProcNetTcpEstablished(content string, localPort int) int {
	count := 0
	lines := strings.Split(content, "\n")
	for i := 1; i < len(lines); i++ {
		fields := strings.Fields(lines[i])
		if len(fields) < 4 || fields[3] != "01" {
			continue
		}
		colon := strings.LastIndexByte(fields[1], ':')
		if colon < 0 {
			continue
		}
		port, err := strconv.ParseUint(fields[1][colon+1:], 16, 32)
		if err != nil || int(port) != localPort {
			continue
		}
		count++
	}
	return count
}

// ---------------------------------------------------------------------------
// Nginx stub_status parsing
// ---------------------------------------------------------------------------

// nginxStubStatus is the parsed result of nginx stub_status output:
//
//	Active connections: 2
//	server accepts handled requests
//	 11 10 24
//	Reading: 0 Writing: 1 Waiting: 1
type nginxStubStatus struct {
	ActiveConnections  int
	Accepted          uint64
	Handled           uint64
	RequestsTotal     uint64
	Reading            int
	Writing            int
	Waiting            int
	found             bool
}

// ParseNginxStubStatus parses nginx stub_status text. found stays false when
// the body is not a stub_status page (e.g. a proxy 404), so callers never
// fabricate metrics from unrelated HTML.
func ParseNginxStubStatus(body string) nginxStubStatus {
	var st nginxStubStatus
	var acceptsLine string
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if acceptsLine == "" {
			switch {
			case strings.HasPrefix(trimmed, "Active connections:"):
				st.ActiveConnections = parseLeadingInt(trimmed[len("Active connections:"):])
				st.found = true
			case strings.Contains(trimmed, "server accepts handled requests"):
				st.found = true
			case st.found && looksLikeCounterLine(trimmed):
				acceptsLine = trimmed
			}
		}
	}
	if acceptsLine == "" {
		return nginxStubStatus{} // not a stub_status body: report not-found, never partial data
	}
	fields := strings.Fields(acceptsLine)
	if len(fields) >= 3 {
		st.Accepted = parseLeadingUint(fields[0])
		st.Handled = parseLeadingUint(fields[1])
		st.RequestsTotal = parseLeadingUint(fields[2])
	}
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, "Reading:") && strings.Contains(line, "Waiting:") {
			st.Reading = parseAfterLabel(line, "Reading:")
			st.Writing = parseAfterLabel(line, "Writing:")
			st.Waiting = parseAfterLabel(line, "Waiting:")
			break
		}
	}
	return st
}

func looksLikeCounterLine(line string) bool {
	fields := strings.Fields(line)
	if len(fields) != 3 {
		return false
	}
	for _, f := range fields {
		if _, err := strconv.ParseUint(f, 10, 64); err != nil {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Apache mod_status (auto) parsing
// ---------------------------------------------------------------------------

// apacheModStatus is the parsed result of mod_status?auto key/value output.
type apacheModStatus struct {
	Version       string
	Server        string
	UptimeSec     uint64
	TotalAccesses uint64
	TotalBytes    uint64
	BusyWorkers   int
	IdleWorkers   int
	ReqPerSec     float64
	BytesPerSec   float64
	Found         bool
}

// ParseApacheModStatus parses the machine-readable mod_status output
// ("ServerUptimeSec=123" style). Found stays false when the endpoint did not
// return mod_status data (e.g. an HTML status page or an error body).
func ParseApacheModStatus(body string) apacheModStatus {
	st := apacheModStatus{}
	foundAny := false
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, "=")
		if !ok || k == "" {
			// Some builds emit "Key: value" in the auto output; accept ':'.
			if k2, v2, ok2 := strings.Cut(line, ":"); ok2 && looksLikeModStatusKey(k2) {
				k, v, ok = k2, v2, true
			}
		}
		if !ok || k == "" {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		// "Server: X" appears only in human-readable mod_status output; the
		// machine-readable auto format uses "ServerVersion=". A line starting
		// with "Server: " (no '=') must never count as found.
		case "ServerVersion":
			st.Version = v
		case "ServerUptimeSec":
			// uptime present confirms auto output
			st.UptimeSec = parseLeadingUint(v)
			foundAny = true
		case "Server":
			st.Server = v
		case "Total Accesses":
			st.TotalAccesses = parseLeadingUint(v)
			foundAny = true
		case "Total kBytes":
			st.TotalBytes = parseLeadingUint(v) * 1024
			foundAny = true
		case "BusyWorkers":
			st.BusyWorkers = parseLeadingInt(v)
			foundAny = true
		case "IdleWorkers":
			st.IdleWorkers = parseLeadingInt(v)
			foundAny = true
		case "ReqPerSec":
			st.ReqPerSec = parseLeadingFloat(v)
			foundAny = true
		case "BytesPerSec":
			st.BytesPerSec = parseLeadingFloat(v)
		case "SS":
			// "SS = busy|idle" combined form used by some builds
			if parts := strings.Split(v, "|"); len(parts) == 2 {
				st.BusyWorkers = parseLeadingInt(parts[0])
				st.IdleWorkers = parseLeadingInt(parts[1])
				foundAny = true
			}
		}
	}
	st.Found = foundAny
	return st
}

// ---------------------------------------------------------------------------
// PHP-FPM status parsing (JSON and plain text)
// ---------------------------------------------------------------------------

// phpFPMStatus is the parsed result of the php-fpm status endpoint.
type phpFPMStatus struct {
	AcceptedConn       uint64
	ListenQueue        int
	ListenQueueLen     int
	IdleProcesses     int
	IdleProcessMax     int
	ActiveProcesses   int
	MaxActiveProcesses int
	TotalProcessesFork uint64
	SlowRequests        uint64
	Found                 bool
}

// ParsePHPFPMStatusJSON parses the JSON form. Builds return either the pool
// object directly or a wrapper with a "pool" key.
func ParsePHPFPMStatusJSON(body string) phpFPMStatus {
	var st phpFPMStatus
	var pool map[string]any
	var wrap struct {
		Pool map[string]any `json:"pool"`
	}
	if err := json.Unmarshal([]byte(body), &wrap); err == nil && wrap.Pool != nil {
		pool = wrap.Pool
	} else if err := json.Unmarshal([]byte(body), &pool); err != nil || pool == nil {
		return st
	}
	// Require at least one php-fpm status signature key so generic JSON
	// health-check pages (e.g. {"status":"ok"}) are never misread as status data.
	signature := false
	for _, k := range []string{"accepted conn", "listen queue", "idle processes", "active processes", "slow requests", "max active processes", "total processes spawned"} {
		if _, ok := pool[k]; ok {
			signature = true
			break
		}
	}
	if !signature {
		return st
	}
	get := func(key string) any { return pool[key] }
	st.AcceptedConn = toUint(get("accepted conn"))
	st.ListenQueue = toInt(get("listen queue"))
	st.ListenQueueLen = toInt(get("listen queue len"))
	st.IdleProcesses = toInt(get("idle processes"))
	st.IdleProcessMax = toInt(get("idle process max"))
	st.ActiveProcesses = toInt(get("active processes"))
	st.MaxActiveProcesses = toInt(get("max active processes"))
	st.TotalProcessesFork = toUint(get("total processes spawned"))
	st.SlowRequests = toUint(get("slow requests"))
	st.Found = true
	return st
}

// ParsePHPFPMStatusText parses the plain-text form:
//
//	pool:                 www
//	process manager:     dynamic
//	listen queue:        0
//	listen queue len:    128
//	idle processes:     5 (max 10)
//	active processes:    2 (max 20)
//	total processes:     7
//	accepted conn:       12345
//	slow requests:       0
func ParsePHPFPMStatusText(body string) phpFPMStatus {
	var st phpFPMStatus
	for _, line := range strings.Split(body, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "accepted conn":
			st.AcceptedConn = parseLeadingUint(v)
			st.Found = true
		case "listen queue":
			st.ListenQueue = parseLeadingInt(v)
			st.Found = true
		case "listen queue len":
			st.ListenQueueLen = parseLeadingInt(v)
		case "idle processes":
			st.IdleProcesses = parseLeadingInt(v)
			if inner := strings.IndexByte(v, '('); inner >= 0 {
				st.IdleProcessMax = parseAfterLabel(v[inner:], "max")
			}
			st.Found = true
		case "active processes":
			st.ActiveProcesses = parseLeadingInt(v)
			if inner := strings.IndexByte(v, '('); inner >= 0 {
				st.MaxActiveProcesses = parseAfterLabel(v[inner:], "max")
			}
			st.Found = true
		case "total processes":
			st.TotalProcessesFork = parseLeadingUint(v)
		case "slow requests":
			st.SlowRequests = parseLeadingUint(v)
			st.Found = true
		}
	}
	return st
}

// ---------------------------------------------------------------------------
// MySQL status parsing (mysqladmin status / extended-status / SHOW VARIABLES)
// ---------------------------------------------------------------------------

// mysqlStatus is the parsed result of mysqladmin status + extended-status.
type mysqlStatus struct {
	Uptime             uint64
	Questions          uint64
	SlowQueries        uint64
	ThreadsConnected   int
	ThreadsRunning     int
	OpenConnections    uint64
	AbortedConnects    uint64
	InnodbReadRequests uint64
	InnodbReads        uint64
	MaxConnections     int
	HasMaxConnections  bool
	HasExtendedStatus  bool
	Found             bool
	raw               map[string]string

	threadsWithRunningRaw string
}

// ParseMysqladminStatus parses `mysqladmin status` output (optionally wrapped
// in a MySQL 8-style table with +---+ borders):
//
//	Uptime: 3600  Threads: 4 (4 running)  Questions: 123  Slow queries: 0  Opens: 56
func ParseMysqladminStatus(output string) mysqlStatus {
	var st mysqlStatus
	clean := stripTableBorders(output)
	for _, line := range strings.Split(clean, "\n") {
		if !strings.Contains(line, "Uptime:") {
			continue
		}
		st.Uptime = uint64(parseAfterLabel(line, "Uptime:"))
		if v, ok := parseAfterLabelOk(line, "Threads:"); ok {
			st.threadsWithRunningRaw = v
			st.Found = true
		}
		if v, ok := parseAfterLabelOk(line, "Questions:"); ok {
			st.Questions = parseLeadingUint(v)
		}
		if v, ok := parseAfterLabelOk(line, "Slow queries:"); ok {
			st.SlowQueries = parseLeadingUint(v)
		}
		if v, ok := parseAfterLabelOk(line, "Opens:"); ok {
			st.OpenConnections = parseLeadingUint(v)
		}
		break
	}
	if st.threadsWithRunningRaw != "" {
		st.ThreadsConnected, st.ThreadsRunning = ParseThreadsWithRunning(st.threadsWithRunningRaw)
	}
	if idx := strings.Index(clean, "Aborted"); idx >= 0 {
		st.AbortedConnects = uint64(parseAfterLabel(clean[idx:], "Aborted clients:"))
	}
	return st
}

// ParseThreadsWithRunning parses "4" or "4 (4 running)" into
// (connectedTotal, runningCount).
func ParseThreadsWithRunning(raw string) (connected int, running int) {
	raw = strings.TrimSpace(raw)
	if idx := strings.Index(raw, "("); idx > 0 {
		connected = parseLeadingInt(raw[:idx])
		inner := raw[idx+1:]
		if r := strings.Index(inner, "running"); r >= 0 {
			running = parseLeadingInt(inner[:r])
		}
		return connected, running
	}
	return parseLeadingInt(raw), 0
}

// ParseMySQLExtendedStatus parses `mysqladmin extended-status` or
// "SHOW GLOBAL STATUS" output: "Variable_name Value" rows (with optional table
// borders). Non-numeric values (headers) are skipped.
func ParseMySQLExtendedStatus(output string) mysqlStatus {
	st := mysqlStatus{raw: map[string]string{}, HasExtendedStatus: true}
	clean := stripTableBorders(output)
	for _, line := range strings.Split(clean, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		k, v := fields[0], fields[1]
		if _, err := strconv.ParseFloat(v, 64); err != nil {
			continue
		}
		st.raw[k] = v
		switch k {
		case "Threads_connected":
			st.ThreadsConnected = parseLeadingInt(v)
			st.Found = true
		case "Threads_running":
			st.ThreadsRunning = parseLeadingInt(v)
		case "Questions":
			st.Questions = parseLeadingUint(v)
			st.Found = true
		case "Slow_queries":
			st.SlowQueries = parseLeadingUint(v)
			st.Found = true
		case "Aborted_connects":
			st.AbortedConnects = parseLeadingUint(v)
		case "Innodb_buffer_pool_read_requests":
			st.InnodbReadRequests = parseLeadingUint(v)
		case "Innodb_buffer_pool_reads":
			st.InnodbReads = parseLeadingUint(v)
		}
	}
	return st
}

// ParseMySQLMaxConnections parses `mysql -e "SHOW VARIABLES LIKE 'max_connections'"`
// table output. ok=false when the variable is absent.
func ParseMySQLMaxConnections(output string) (int, bool) {
	clean := stripTableBorders(output)
	for _, line := range strings.Split(clean, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.EqualFold(fields[0], "max_connections") {
			if n := parseLeadingInt(fields[1]); n > 0 {
				return n, true
			}
		}
	}
	return 0, false
}

// MysqlBufferPoolHitPct computes the InnoDB buffer pool read hit rate percent;
// ok=false when either counter is missing or implausible (never fabricated).
func MysqlBufferPoolHitPct(readRequests, reads uint64) (float64, bool) {
	if readRequests == 0 || reads == 0 || reads > readRequests {
		return 0, false
	}
	return float64(readRequests-reads) / float64(readRequests) * 100.0, true
}

// MysqlConnectionUsagePct computes Threads_connected / max_connections;
// ok=false when the limit is unknown.
func MysqlConnectionUsagePct(connected, maxConn int) (float64, bool) {
	if connected < 0 || maxConn <= 0 {
		return 0, false
	}
	return float64(connected) / float64(maxConn) * 100.0, true
}

func stripTableBorders(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "+-") {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// ---------------------------------------------------------------------------
// Tomcat manager status XML parsing
// ---------------------------------------------------------------------------

// tomcatManagerStatus is the parsed result of /manager/status?XML=true.
type tomcatManagerStatus struct {
	RequestProcessed   int
	ThreadsBusy        int
	ThreadsCurrent     int
	Found             bool
}

// tomcatStatusXML is the raw decode model for the j2ee-manager status
// document; attributes may drift, so only the two blocks we need are mapped.
type tomcatStatusXML struct {
	XMLName xml.Name `xml:"status"`
	RequestProcessor *struct {
		ProcessRequestsProcessed int `xml:"processingTime,attr"`
		ErrorCount               int `xml:"errorCount,attr"`
		RequestCount             int `xml:"requestCount,attr"`
		MaxTime                  int `xml:"max,attr"`
	} `xml:"requestProcessor"`
	ThreadInfo *struct {
		CurrentThreadCount int `xml:"currentThreadCount,attr"`
		CurrentThreadsBusy int `xml:"currentThreadsBusy,attr"`
		MaxThreads         int `xml:"maxThreads,attr"`
	} `xml:"threadInfo"`
}

// ParseTomcatManagerStatusXML parses the manager status XML. ok=false when the
// document is not a Tomcat status response (e.g. an HTML login page or error).
func ParseTomcatManagerStatusXML(body string) (tomcatManagerStatus, bool) {
	var st tomcatManagerStatus
	var doc tomcatStatusXML
	if err := xml.Unmarshal([]byte(body), &doc); err != nil || doc.XMLName.Local == "" {
		return st, false
	}
	if doc.RequestProcessor == nil && doc.ThreadInfo == nil {
		return st, false
	}
	if doc.RequestProcessor != nil && doc.RequestProcessor.RequestCount > 0 {
		st.RequestProcessed = doc.RequestProcessor.RequestCount
	}
	if doc.ThreadInfo != nil {
		st.ThreadsBusy = doc.ThreadInfo.CurrentThreadsBusy
		st.ThreadsCurrent = doc.ThreadInfo.CurrentThreadCount
	}
	st.Found = true
	return st, true
}

// ---------------------------------------------------------------------------
// Small scalar helpers (tolerate trailing text / units / parentheses)
// ---------------------------------------------------------------------------

func parseAfterLabel(s, label string) int {
	v, _ := parseAfterLabelOk(s, label)
	return parseLeadingInt(v)
}

func parseAfterLabelOk(s, label string) (string, bool) {
	idx := strings.Index(s, label)
	if idx < 0 {
		return "", false
	}
	return strings.TrimSpace(s[idx+len(label):]), true
}

func parseLeadingInt(s string) int { return int(parseLeadingUint(s)) }

func parseLeadingUint(s string) uint64 {
	n, _ := parseLeadingUintOk(s)
	return n
}

func parseLeadingUintOk(s string) (uint64, bool) {
	s = strings.TrimSpace(s)
	end := 0
	for end < len(s) && (s[end] == '+' || s[end] == '-' || (s[end] >= '0' && s[end] <= '9')) {
		end++
	}
	if end == 0 {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(s[:end], "+"), 10, 64)
	if err != nil {
		return 0, false // negative / overflow counter: treat as unknown-zero, never fabricate
	}
	return n, true
}

func parseLeadingFloat(s string) float64 {
	s = strings.TrimSpace(s)
	end := 0
	for end < len(s) {
		c := s[end]
		if (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '+' || c == 'e' || c == 'E' {
			end++
		} else {
			break
		}
	}
	if end == 0 {
		return 0
	}
	f, _ := strconv.ParseFloat(s[:end], 64)
	return f
}

func toInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case string:
		return parseLeadingInt(n)
	}
	return 0
}

func toUint(v any) uint64 {
	switch n := v.(type) {
	case float64:
		if n < 0 {
			return 0
		}
		return uint64(n)
	case int:
		if n < 0 {
			return 0
		}
		return uint64(n)
	case string:
		return parseLeadingUint(n)
	}
	return 0
}

// looksLikeModStatusKey reports whether a colon-separated label is a known
// mod_status auto key (prevents HTML bodies like "<html>..." from parsing).
func looksLikeModStatusKey(k string) bool {
	switch strings.TrimSpace(k) {
	case "ServerVersion", "ServerUptimeSec", "Total Accesses", "Total kBytes",
		"BusyWorkers", "IdleWorkers", "ReqPerSec", "BytesPerSec", "SS",
		"ConnsTotal", "ConnsAsyncWriting", "ConnsAsyncKeepAlive", "ConnsAsyncClosing",
		"Uptime":
		return true
	}
	return false
}
