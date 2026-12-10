package agent

// Platform-independent web-service metrics collection. The Linux process-base
// probe (worker_count / rss / threads / fds / active_conns from /proc) lives
// in webservices_discover.go (procMetricsSupported-guarded); this file contains
// only the HTTP / FastCGI / mysqladmin / tomcat probing logic, so it compiles
// on every GOOS. Every probe either fills real parsed values or leaves fields
// at zero with an explicit UnavailableReason — no metric is ever fabricated.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// Unavailable reasons surfaced in WebSvcMetric.UnavailableReason.
const (
	webSvcReasonStatusEndpointDisabled = "status_endpoint_not_enabled"
	webSvcReasonStatusEndpointNoAccess = "status_endpoint_not_accessible"
	webSvcReasonCredentialsRequired    = "credentials_required"
	webSvcReasonAuthFailed             = "authentication_failed"
	webSvcReasonServiceUnreachable     = "service_unreachable"
	webSvcReasonClientUnavailable      = "mysql_client_unavailable"
	webSvcReasonProcessProbeFailed     = "process_probe_unavailable"
	webSvcReasonFastCGIUnavailable     = "fastcgi_status_unavailable"
	webSvcReasonMySQLPartial           = "mysql_status_partial"
)

// CollectWebSvcMetrics probes each configured target and returns one metric
// per target. When targets is empty or fails to cover discovered instances,
// read-only default targets are synthesized from discoveries (first endpoint,
// first listen port, pids) so zero-config hosts still see results.
func CollectWebSvcMetrics(ctx context.Context, targets []webSvcTarget, discoveries []protocol.WebSvcDiscovery) []protocol.WebSvcMetric {
	effective := make([]webSvcTarget, 0, len(targets))
	covered := map[string]bool{}
	for _, t := range targets {
		effective = append(effective, t)
		covered["kind:"+t.Kind] = true
		if t.ID != "" {
			covered["id:"+t.ID] = true
		}
	}
	for _, d := range discoveries {
		if covered["kind:"+d.Kind] || covered["id:"+d.ID] {
			continue
		}
		covered["kind:"+d.Kind] = true
		effective = append(effective, webSvcTargetFromDiscovery(d))
	}

	now := time.Now().UTC().Unix()
	out := make([]protocol.WebSvcMetric, 0, len(effective))
	for _, t := range effective {
		m := protocol.WebSvcMetric{
			ID:              t.ID,
			Kind:            t.Kind,
			Name:            t.displayName(),
			Status:          "down",
			StatusSource:    "unavailable",
			CollectedAtUnix: now,
		}
		if !webSvcIsKnownKind(t.Kind) {
			m.UnavailableReason = "unknown_service_kind"
			out = append(out, m)
			continue
		}
		// 1. Zero-intrusion process base probe when the platform supports it.
		base := webSvcProbeProcessBase(ctx, t)
		if base.Available {
			applyBaseToMetric(&m, base)
			m.StatusSource = "process_probe"
			m.Status = "partial"
		} else {
			appendReason(&m, webSvcReasonProcessProbeFailed)
		}

		// 2. Deep status probes per kind; each probe merges into the existing
		// metric, preserving base fields it does not own.
		switch t.Kind {
		case protocol.WebSvcKindNginx:
			m = webSvcProbeNginx(ctx, t, m, base)
		case protocol.WebSvcKindApache:
			m = webSvcProbeApache(ctx, t, m, base)
		case protocol.WebSvcKindPHPFPM:
			m = webSvcProbePHPFPM(ctx, t, m, base)
		case protocol.WebSvcKindMySQL:
			m = webSvcProbeMySQL(ctx, t, m, base)
		case protocol.WebSvcKindTomcat:
			m = webSvcProbeTomcat(ctx, t, m, base)
		}
		m.CollectedAtUnix = now
		out = append(out, m)
	}
	return out
}

// webSvcTargetFromDiscovery synthesizes a read-only default probe target from
// one auto-discovered instance (endpoints[0], listen port, pids).
func webSvcTargetFromDiscovery(d protocol.WebSvcDiscovery) webSvcTarget {
	t := webSvcTarget{
		ID:   d.ID,
		Kind: d.Kind,
		Name: d.Name,
	}
	if len(d.Endpoints) > 0 {
		t.StatusURL = d.Endpoints[0]
	}
	if len(d.ListenPorts) > 0 {
		t.Port = d.ListenPorts[0]
	}
	if len(d.PIDs) > 0 {
		t.Host = "127.0.0.1"
	}
	return t
}

// applyBaseToMetric copies process_probe base fields onto the metric.
func applyBaseToMetric(m *protocol.WebSvcMetric, base webSvcProcessBaseResult) {
	m.WorkerCount = base.WorkerCount
	m.RSSBytes = base.RSSBytes
	m.Threads = base.Threads
	if base.OpenFds >= 0 {
		m.OpenFds = base.OpenFds
	}
	if base.ActiveConns >= 0 {
		m.ActiveConns = base.ActiveConns
	}
}

// ---------------------------------------------------------------------------
// Generic helpers
// ---------------------------------------------------------------------------

// webSvcHTTPGet performs a Basic-Auth-aware GET with a bounded body read.
func webSvcHTTPGet(ctx context.Context, url, username, password string, timeout time.Duration) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if username != "" || password != "" {
		req.Header.Set("Authorization", "Basic "+basicAuth(username, password))
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		// Transport failure (refused/timeout/DNS): classify as not-accessible.
		return nil, fmt.Errorf("%w: %s", errWebSvcUnreachable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		// HTTP-layer rejection: 401/403 -> credentials_required, else not-accessible.
		return nil, fmt.Errorf("%w: status endpoint %s returned HTTP %d", errWebSvcHTTPErr, url, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

// Classification sentinels for probe errors. Using wrapped sentinel errors
// (instead of string-prefix matching) keeps reason classification robust
// across all probe kinds.
var (
	// errWebSvcUnreachable marks connection/transport failures.
	errWebSvcUnreachable = errors.New("web service status endpoint unreachable")
	// errWebSvcHTTPErr marks non-200 HTTP responses.
	errWebSvcHTTPErr = errors.New("web service status endpoint HTTP error")
	// errWebSvcStatusParse marks HTTP-200 responses whose body is not a status page.
	errWebSvcStatusParse = errors.New("web service status body not parseable")
)

func basicAuth(user, pass string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
}

// webSvcProbeFirstStatus fetches the first candidate URL whose body parses
// into a non-empty result via parse; returns parsed value and last error.
func webSvcProbeFirstStatus[T any](ctx context.Context, t webSvcTarget, parse func(string) (T, bool)) (T, error) {
	var zero T
	lastErr := fmt.Errorf("no status endpoint configured")
	for _, u := range t.statusCandidateURLs() {
		body, err := webSvcHTTPGet(ctx, u, t.Username, t.Password, 5*time.Second)
		if err != nil {
			lastErr = err
			continue
		}
		if v, ok := parse(string(body)); ok {
			return v, nil
		}
		lastErr = fmt.Errorf("%w: status endpoint %s did not return %s data", errWebSvcStatusParse, u, t.Kind)
	}
	return zero, lastErr
}

// appendReason appends an unavailable reason, avoiding duplicates.
func appendReason(m *protocol.WebSvcMetric, reason string) {
	if m.UnavailableReason == "" {
		m.UnavailableReason = reason
		return
	}
	for _, r := range strings.Split(m.UnavailableReason, ";") {
		if r == reason {
			return
		}
	}
	m.UnavailableReason = m.UnavailableReason + ";" + reason
}

// markUnavailable records the failure reason on the metric. Status follows the
// contract enum: base process data present => "partial", otherwise "down".
// StatusSource stays the single canonical primary source: "process_probe"
// whenever base data exists, else "unavailable".
func markUnavailable(m *protocol.WebSvcMetric, reason string, base webSvcProcessBaseResult) *protocol.WebSvcMetric {
	appendReason(m, reason)
	if base.Available {
		applyBaseToMetric(m, base)
		m.StatusSource = "process_probe"
		m.Status = "partial"
	} else {
		m.Status = "down"
		m.StatusSource = "unavailable"
	}
	return m
}

// ---------------------------------------------------------------------------
// Nginx stub_status
// ---------------------------------------------------------------------------

func webSvcProbeNginx(ctx context.Context, t webSvcTarget, m protocol.WebSvcMetric, base webSvcProcessBaseResult) protocol.WebSvcMetric {
	parse := func(body string) (nginxStubStatus, bool) {
		st := ParseNginxStubStatus(body)
		return st, st.found
	}
	st, err := webSvcProbeFirstStatus(ctx, t, parse)
	if err != nil {
		return *markUnavailable(&m, classifyHTTPErr(err), base)
	}
	m.StatusSource = "stub_status"
	m.Status = "healthy"
	m.ActiveConns = st.ActiveConnections
	m.RequestsTotal = st.RequestsTotal
	m.Reading = st.Reading
	m.Writing = st.Writing
	m.Waiting = st.Waiting
	m.UnavailableReason = ""
	if m.RawDetails == nil {
		m.RawDetails = map[string]string{}
	}
	m.RawDetails["active_connections"] = strconv.Itoa(st.ActiveConnections)
	m.RawDetails["accepted"] = strconv.FormatUint(st.Accepted, 10)
	m.RawDetails["handled"] = strconv.FormatUint(st.Handled, 10)
	m.RawDetails["requests"] = strconv.FormatUint(st.RequestsTotal, 10)
	return m
}

// ---------------------------------------------------------------------------
// Apache mod_status
// ---------------------------------------------------------------------------

func webSvcProbeApache(ctx context.Context, t webSvcTarget, m protocol.WebSvcMetric, base webSvcProcessBaseResult) protocol.WebSvcMetric {
	parse := func(body string) (apacheModStatus, bool) {
		st := ParseApacheModStatus(body)
		return st, st.Found
	}
	st, err := webSvcProbeFirstStatus(ctx, t, parse)
	if err != nil {
		return *markUnavailable(&m, classifyHTTPErr(err), base)
	}
	m.StatusSource = "mod_status"
	m.Status = "healthy"
	// Worker-slot fields own Busy/IdleWorkers only; ActiveConns keeps the base
	// socket probe value (never estimated from BusyWorkers).
	m.BusyWorkers = st.BusyWorkers
	m.IdleWorkers = st.IdleWorkers
	m.RequestsTotal = st.TotalAccesses
	m.RequestsPerSec = st.ReqPerSec
	m.UnavailableReason = ""
	if m.RawDetails == nil {
		m.RawDetails = map[string]string{}
	}
	m.RawDetails["busy_workers"] = strconv.Itoa(st.BusyWorkers)
	m.RawDetails["idle_workers"] = strconv.Itoa(st.IdleWorkers)
	return m
}

// ---------------------------------------------------------------------------
// PHP-FPM (HTTP status page or FastCGI unix socket)
// ---------------------------------------------------------------------------

func webSvcProbePHPFPM(ctx context.Context, t webSvcTarget, m protocol.WebSvcMetric, base webSvcProcessBaseResult) protocol.WebSvcMetric {
	// 1. HTTP status endpoint (json or plain text).
	parseAny := func(body string) (phpFPMStatus, bool) {
		if st := ParsePHPFPMStatusJSON(body); st.Found {
			return st, true
		}
		st := ParsePHPFPMStatusText(body)
		return st, st.Found
	}
	st, err := webSvcProbeFirstStatus(ctx, t, parseAny)
	if err == nil {
		return applyPHPFPM(&m, st)
	}
	// 2. FastCGI unix socket fallback.
	if t.SocketPath != "" {
		fcst, ferr := webSvcFastCGIStatus(t.SocketPath)
		if ferr == nil {
			return applyPHPFPM(&m, fcst)
		}
		return *markUnavailable(&m, webSvcReasonFastCGIUnavailable, base)
	}
	return *markUnavailable(&m, webSvcReasonStatusEndpointDisabled, base)
}

func applyPHPFPM(m *protocol.WebSvcMetric, st phpFPMStatus) protocol.WebSvcMetric {
	m.StatusSource = "php_fpm_status"
	m.Status = "healthy"
	m.UnavailableReason = ""
	m.RequestsTotal = st.AcceptedConn
	m.ListenQueue = st.ListenQueue
	// worker_count semantics for php-fpm = running children (active+idle),
	// which is the status endpoint's own authoritative figure.
	m.WorkerCount = st.ActiveProcesses + st.IdleProcesses
	m.SlowQueries = st.SlowRequests
	m.RawDetails = map[string]string{
		"accepted_conn":    strconv.FormatUint(st.AcceptedConn, 10),
		"listen_queue":     strconv.Itoa(st.ListenQueue),
		"idle_processes":   strconv.Itoa(st.IdleProcesses),
		"active_processes": strconv.Itoa(st.ActiveProcesses),
		"slow_requests":    strconv.FormatUint(st.SlowRequests, 10),
		"total_forked":     strconv.FormatUint(st.TotalProcessesFork, 10),
	}
	return *m
}

// webSvcFastCGIStatus queries the php-fpm STATUS ping over a unix socket FastCGI
// connection using only stdlib encoding. The php-fpm status response is a list
// of name/value records serialized as PHP-serialized values.
func webSvcFastCGIStatus(socketPath string) (phpFPMStatus, error) {
	conn, err := net.DialTimeout("unix", socketPath, 3*time.Second)
	if err != nil {
		return phpFPMStatus{}, err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return phpFPMStatus{}, err
	}
	req := webSvcFCGIRequest()
	if _, err := conn.Write(req); err != nil {
		return phpFPMStatus{}, err
	}
	stdout := webSvcFCGIReadStdout(conn, 1<<20)
	if len(stdout) == 0 {
		return phpFPMStatus{}, fmt.Errorf("empty fastcgi status response")
	}
	return webSvcParseFastCGIStatusResponse(stdout), nil
}

// webSvcParseFastCGIStatusResponse extracts the known key/value records from a
// php-fpm STATUS response (PHP-serialized string pairs).
func webSvcParseFastCGIStatusResponse(resp []byte) phpFPMStatus {
	var st phpFPMStatus
	for i := 0; i+1 < len(resp); {
		key, n1, ok1 := webSvcUnserializePHPString(resp[i:])
		if !ok1 {
			break
		}
		i += n1
		val, n2, ok2 := webSvcUnserializePHPString(resp[i:])
		if !ok2 {
			break
		}
		i += n2
		switch key {
		case "accepted conn":
			st.AcceptedConn = parseLeadingUint(val)
			st.Found = true
		case "listen queue":
			st.ListenQueue = parseLeadingInt(val)
			st.Found = true
		case "idle processes":
			st.IdleProcesses = parseLeadingInt(val)
			st.Found = true
		case "active processes":
			st.ActiveProcesses = parseLeadingInt(val)
			st.Found = true
		case "slow requests":
			st.SlowRequests = parseLeadingUint(val)
			st.Found = true
		case "max active processes":
			st.MaxActiveProcesses = parseLeadingInt(val)
		case "listen queue len":
			st.ListenQueueLen = parseLeadingInt(val)
		}
	}
	if !st.Found {
		return phpFPMStatus{}
	}
	return st
}

// webSvcUnserializePHPString parses the minimal PHP serialization format for
// strings: "s:<len>:\"<value>\";". Returns the value and bytes consumed.
func webSvcUnserializePHPString(b []byte) (string, int, bool) {
	if len(b) < 4 || b[0] != 's' || b[1] != ':' {
		return "", 0, false
	}
	colon := strings.IndexByte(string(b[2:]), ':')
	if colon < 0 {
		return "", 0, false
	}
	n, err := strconv.Atoi(string(b[2 : 2+colon]))
	if err != nil || n < 0 {
		return "", 0, false
	}
	start := 2 + colon + 1
	if start >= len(b) || b[start] != '"' {
		return "", 0, false
	}
	end := start + 1 + n
	if end >= len(b) || b[end] != '"' || end+1 >= len(b) || b[end+1] != ';' {
		return "", 0, false
	}
	return string(b[start+1 : end]), end + 2, true
}

// ---------------------------------------------------------------------------
// MySQL / MariaDB via mysqladmin / mysql CLI (password via MYSQL_PWD only)
// ---------------------------------------------------------------------------

func webSvcProbeMySQL(ctx context.Context, t webSvcTarget, m protocol.WebSvcMetric, base webSvcProcessBaseResult) protocol.WebSvcMetric {
	bin, ok := webSvcMySQLClientFn()
	if !ok {
		return *markUnavailable(&m, webSvcReasonClientUnavailable, base)
	}
	credsProvided := t.Username != "" || t.Password != ""
	host := t.Host
	if host == "" {
		host = "127.0.0.1"
	}
	port := t.Port
	if port == 0 {
		port = 3306
	}

	// Password is passed exclusively through the MYSQL_PWD environment
	// variable — never as a plaintext command-line argument.
	env := append(os.Environ(), "MYSQL_PWD="+t.Password, "LC_ALL=C")

	// 1. mysqladmin status (uptime/questions/slow/threads).
	out, err := webSvcRunMySQLAdmin(ctx, env, bin, host, port, t, "status")
	var statusErrReason string
	if err == nil {
		st := ParseMysqladminStatus(out)
		if st.Found {
			m.StatusSource = "mysql_status"
			m.Status = "healthy"
			m.UnavailableReason = ""
			m.RequestsTotal = st.Questions
			m.SlowQueries = st.SlowQueries
			m.ThreadsRunning = st.ThreadsRunning
			// Threads_connected is the server's own authoritative current-connection
			// count; only fill ActiveConns when the base socket probe found nothing.
			if base.ActiveConns <= 0 && st.ThreadsConnected > 0 {
				m.ActiveConns = st.ThreadsConnected
			}
			// 2. extended-status + max_connections for usage/hit-rate metrics.
			// Failures here downgrade to partial with an explicit reason —
			// never silently swallowed.
			m = webSvcEnrichMySQLExtended(ctx, env, bin, host, port, t, m, credsProvided)
			return m
		}
	} else {
		statusErrReason = webSvcMySQLErrReason(err, credsProvided)
		// Auth failure or unreachable server is already definitive; avoid running
		// a fallback invocation that may mask ERROR 1045 / ERROR 2002 with a
		// generic CLI error (e.g. mysqladmin rejecting -e).
		if statusErrReason == webSvcReasonAuthFailed || statusErrReason == webSvcReasonServiceUnreachable {
			return *markUnavailable(&m, statusErrReason, base)
		}
	}

	// 2. Fallback: mysqladmin -e "SHOW GLOBAL STATUS" (mysqladmin supports -e).
	out2, err2 := webSvcRunMySQLAdmin(ctx, env, bin, host, port, t, "-e", "SHOW GLOBAL STATUS;")
	if err2 != nil {
		reason := webSvcMySQLErrReason(err2, credsProvided)
		if reason == "mysql_status_probe_failed" && statusErrReason != "" {
			reason = statusErrReason
		}
		return *markUnavailable(&m, reason, base)
	}
	ext := ParseMySQLExtendedStatus(out2)
	varsReason := ""
	maxOut, err3 := webSvcRunMySQLAdmin(ctx, env, bin, host, port, t, "-e", "SHOW VARIABLES LIKE 'max_connections';")
	if err3 == nil {
		if n, ok := ParseMySQLMaxConnections(maxOut); ok {
			ext.MaxConnections = n
			ext.HasMaxConnections = true
		} else {
			varsReason = webSvcReasonMySQLPartial
		}
	} else {
		varsReason = webSvcMySQLErrReason(err3, credsProvided)
	}
	if !ext.Found {
		// Connected but nothing parseable: fixed partial reason, and drop any
		// stale/misleading base-probe reason from the final metric.
		m.UnavailableReason = webSvcReasonMySQLPartial
		return *markUnavailable(&m, webSvcReasonMySQLPartial, base)
	}
	m.StatusSource = "mysql_status"
	m.Status = "partial"
	m.UnavailableReason = varsReason
	m.RequestsTotal = ext.Questions
	m.SlowQueries = ext.SlowQueries
	m.ThreadsRunning = ext.ThreadsRunning
	if base.ActiveConns <= 0 && ext.ThreadsConnected > 0 {
		m.ActiveConns = ext.ThreadsConnected
	}
	m.MaxConnections = ext.MaxConnections
	m = applyMySQLDerived(&m, ext)
	return m
}

// webSvcEnrichMySQLExtended adds extended-status / max_connections derived
// metrics on top of a successful `mysqladmin status`. Any sub-probe failure
// downgrades Status to "partial" and records the concrete reason (replacing
// any stale reason such as process_probe_unavailable) — never silent.
func webSvcEnrichMySQLExtended(ctx context.Context, env []string, bin, host string, port int, t webSvcTarget, m protocol.WebSvcMetric, credsProvided bool) protocol.WebSvcMetric {
	var reasons []string

	extOut, err := webSvcRunMySQLAdmin(ctx, env, bin, host, port, t, "extended-status")
	if err != nil {
		reasons = append(reasons, webSvcMySQLErrReason(err, credsProvided))
	} else {
		ext := ParseMySQLExtendedStatus(extOut)
		if ext.Found {
			m.ThreadsRunning = ext.ThreadsRunning
			m.SlowQueries = ext.SlowQueries
			if pct, ok := MysqlBufferPoolHitPct(ext.InnodbReadRequests, ext.InnodbReads); ok {
				m.BufferPoolHitPct = pct
			}
		} else {
			reasons = append(reasons, webSvcReasonMySQLPartial)
		}
	}

	vout, verr := webSvcRunMySQLAdmin(ctx, env, bin, host, port, t, "-e", "SHOW VARIABLES LIKE 'max_connections';")
	if verr != nil {
		reasons = append(reasons, webSvcMySQLErrReason(verr, credsProvided))
	} else if n, ok := ParseMySQLMaxConnections(vout); ok {
		m.MaxConnections = n
	} else {
		reasons = append(reasons, webSvcReasonMySQLPartial)
	}

	if m.MaxConnections > 0 && m.ActiveConns > 0 {
		if pct, ok := MysqlConnectionUsagePct(m.ActiveConns, m.MaxConnections); ok {
			m.ConnectionUsagePct = pct
		}
	}

	if len(reasons) > 0 {
		m.Status = "partial"
		m.UnavailableReason = strings.Join(reasons, ";")
	}
	return m
}

// webSvcMySQLClientFn is a package hook so unit tests can deterministically
// exercise missing-client degradation even on CI hosts with mysqladmin installed.
var webSvcMySQLClientFn = webSvcMySQLClient

// webSvcMySQLClient locates mysqladmin (both subcommands and the SHOW fallback
// go through mysqladmin, which supports `-e "..."`). Returns ok=false when no
// client exists (graceful degradation, never fabricates).
func webSvcMySQLClient() (string, bool) {
	for _, candidate := range []string{"mysqladmin", "/usr/bin/mysqladmin", "/usr/local/bin/mysqladmin"} {
		if p, err := exec.LookPath(candidate); err == nil && p != "" {
			return p, true
		}
	}
	return "", false
}

// webSvcRunMySQLAdmin runs mysqladmin with extra args (e.g. "-e", stmt) using
// the MYSQL_PWD-only credential channel; respects ctx cancellation.
func webSvcRunMySQLAdmin(ctx context.Context, env []string, bin, host string, port int, t webSvcTarget, extra ...string) (string, error) {
	args := append([]string{
		"--no-defaults",
		fmt.Sprintf("--host=%s", host),
		fmt.Sprintf("--port=%d", port),
		fmt.Sprintf("--user=%s", t.Username),
	}, extra...)
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(qctx, bin, args...)
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		// Surface the client's stderr in the error text so error classifiers
		// (webSvcMySQLErrReason) can distinguish auth failure (ERROR 1045),
		// unreachable service (ERROR 2002), etc. from plain exits.
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
	}
	return string(out), err
}

// webSvcMySQLErrReason maps a mysqladmin failure to an honest unavailable
// reason: auth errors vs unreachable service vs plain failure. Never reports
// credentials_required when credentials were actually supplied.
func webSvcMySQLErrReason(err error, credsProvided bool) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	switch {
	case strings.Contains(s, "ERROR 1045") || strings.Contains(s, "Access denied"):
		return webSvcReasonAuthFailed
	case strings.Contains(s, "ERROR 2002") || strings.Contains(s, "Can't connect") || strings.Contains(s, "Connection refused"):
		return webSvcReasonServiceUnreachable
	}
	if !credsProvided {
		return webSvcReasonCredentialsRequired
	}
	return "mysql_status_probe_failed"
}

func applyMySQLDerived(m *protocol.WebSvcMetric, ext mysqlStatus) protocol.WebSvcMetric {
	if pct, ok := MysqlBufferPoolHitPct(ext.InnodbReadRequests, ext.InnodbReads); ok {
		m.BufferPoolHitPct = pct
	}
	if m.MaxConnections > 0 && ext.ThreadsConnected > 0 {
		if pct, ok := MysqlConnectionUsagePct(ext.ThreadsConnected, m.MaxConnections); ok {
			m.ConnectionUsagePct = pct
		}
	}
	return *m
}

// ---------------------------------------------------------------------------
// Tomcat manager status (XML + Basic Auth)
// ---------------------------------------------------------------------------

func webSvcProbeTomcat(ctx context.Context, t webSvcTarget, m protocol.WebSvcMetric, base webSvcProcessBaseResult) protocol.WebSvcMetric {
	st, err := webSvcProbeFirstStatus(ctx, t, ParseTomcatManagerStatusXML)
	if err != nil {
		// Classify by the actual error only: credentials_required is reserved
		// for explicit 401/403 responses, never inferred from empty credentials.
		return *markUnavailable(&m, classifyHTTPErr(err), base)
	}
	m.StatusSource = "tomcat_manager"
	m.Status = "healthy"
	m.UnavailableReason = ""
	if st.ThreadsCurrent > 0 {
		// Manager's own thread pool figure is authoritative for JVM threads.
		m.Threads = st.ThreadsCurrent
	}
	// requestCount is cumulative processed requests: it belongs to RequestsTotal,
	// never to ActiveConns (which keeps the base socket probe value).
	m.RequestsTotal = uint64(st.RequestProcessed)
	if m.RawDetails == nil {
		m.RawDetails = map[string]string{}
	}
	m.RawDetails["requests_processed"] = strconv.Itoa(st.RequestProcessed)
	m.RawDetails["threads_busy"] = strconv.Itoa(st.ThreadsBusy)
	m.RawDetails["threads_current"] = strconv.Itoa(st.ThreadsCurrent)
	return m
}

// ---------------------------------------------------------------------------
// Minimal FastCGI client (stdlib only) for php-fpm STATUS over unix socket
// ---------------------------------------------------------------------------

// classifyHTTPErr maps a probe error to an honest unavailable reason based on
// the *actual* failure, never on credential-presence heuristics:
//   - HTTP 401/403      -> credentials_required (endpoint exists but is gated)
//   - HTTP 404/other non-200 / transport errors -> status_endpoint_not_accessible
//   - HTTP 200 but body is not a status page (parse failure) or no endpoint
//     configured -> status_endpoint_not_enabled
//
// All kinds sharing this classifier (nginx/apache/tomcat) report the same
// reason for the same scenario.
func classifyHTTPErr(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errWebSvcUnreachable) {
		// Connection refused / timeout / DNS failure: endpoint not accessible.
		return webSvcReasonStatusEndpointNoAccess
	}
	if errors.Is(err, errWebSvcHTTPErr) {
		if code := webSvcHTTPStatusCode(err.Error()); code == 401 || code == 403 {
			return webSvcReasonCredentialsRequired
		}
		return webSvcReasonStatusEndpointNoAccess
	}
	// HTTP 200 with a non-status body (parse failure) or no endpoint configured:
	// the endpoint exists but is not enabled for status output.
	return webSvcReasonStatusEndpointDisabled
}

// webSvcHTTPStatusCode extracts the HTTP status code from an errWebSvcHTTPErr
// error message; 0 when absent.
func webSvcHTTPStatusCode(msg string) int {
	idx := strings.Index(msg, "returned HTTP ")
	if idx < 0 {
		return 0
	}
	rest := msg[idx+len("returned HTTP "):]
	if end := strings.IndexByte(rest, ' '); end > 0 {
		rest = rest[:end]
	}
	code, err := strconv.Atoi(strings.TrimSpace(rest))
	if err != nil {
		return 0
	}
	return code
}

// FastCGI record types.
const (
	webSvcFCGIBeginReq  = 1
	webSvcFCGIAbortReq  = 2
	webSvcFCGIParams    = 4
	webSvcFCGIStdin     = 5
	webSvcFCGIStdout    = 6
	webSvcFCGIEndReq    = 3
	webSvcFCGIGetValues = 10 // FCGI_GET_VALUES
	webSvcFCGIRespOK    = 11 // FCGI_RESPONDER status is not used; keep readable names
)

// webSvcFCGIRequest builds a FCGI_BEGIN_REQUEST + PARAMS(known=) request for
// the php-fpm STATUS ping, followed by FCGI_END_REQUEST.
func webSvcFCGIRequest() []byte {
	var buf bytes.Buffer
	// BEGIN_REQUEST: role=FCGI_RESponder(1)? php-fpm expects FCGI_PARAMS with
	// "known" only; role RESPONDER (1) is the documented requirement.
	writeFCGIRecord(&buf, webSvcFCGIBeginReq, 1, []byte{0, 1, 0, 0, 0, 0, 0}) // requestId=1, role=1
	writeFCGIParams(&buf, 1, "known", "")
	writeFCGIRecord(&buf, webSvcFCGIEndReq, 1, append([]byte{0, 0, 0, 0}, 0)) // appStatus=0, protocolStatus=FCGI_END_REQUEST
	return buf.Bytes()
}

func writeFCGIRecord(buf *bytes.Buffer, rtype byte, reqID uint16, content []byte) {
	padLen := (8 - len(content)%8) % 8
	hdr := []byte{
		1, // version 1
		rtype,
		byte(reqID >> 8), byte(reqID),
		byte(len(content) >> 8), byte(len(content)),
		byte(padLen),
		0, 0, // reserved
	}
	buf.Write(hdr)
	buf.Write(content)
	if padLen > 0 {
		buf.Write(make([]byte, padLen))
	}
}

// writeFCGIParams emits one FCGI_PARAM record: nameLen and valueLen encoded
// in the 4-byte high-bit format when >= 128.
func writeFCGIParams(buf *bytes.Buffer, reqID uint16, name, value string) {
	nameLen := len(name)
	valLen := len(value)
	var content bytes.Buffer
	if nameLen < 128 {
		content.WriteByte(byte(nameLen))
	} else {
		content.Write([]byte{byte(nameLen>>24) | 0x80, byte(nameLen >> 16), byte(nameLen >> 8), byte(nameLen)})
	}
	if valLen < 128 {
		content.WriteByte(byte(valLen))
	} else {
		content.Write([]byte{byte(valLen>>24) | 0x80, byte(valLen >> 16), byte(valLen >> 8), byte(valLen)})
	}
	content.WriteString(name)
	content.WriteString(value)
	writeFCGIRecord(buf, webSvcFCGIParams, reqID, content.Bytes())
}

// webSvcFCGIReadStdout reads records until END_REQUEST, concatenating STDOUT
// stream content (bounded by maxBytes).
func webSvcFCGIReadStdout(conn net.Conn, maxBytes int) []byte {
	br := bufio.NewReaderSize(conn, 8192)
	var out bytes.Buffer
	for out.Len() < maxBytes {
		var hdr [8]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			break
		}
		if hdr[0] != 1 {
			break
		}
		rtype := hdr[1]
		contentLen := int(hdr[6])<<8 | int(hdr[7])
		padLen := int(hdr[5])
		content := make([]byte, contentLen+padLen)
		if contentLen > 0 || padLen > 0 {
			if _, err := io.ReadFull(br, content); err != nil {
				break
			}
		}
		switch rtype {
		case webSvcFCGIStdout:
			out.Write(content[:contentLen])
		case webSvcFCGIEndReq:
			return out.Bytes()
		}
	}
	return out.Bytes()
}
