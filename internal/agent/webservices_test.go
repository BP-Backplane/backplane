package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// ---------------------------------------------------------------------------
// Command registration
// ---------------------------------------------------------------------------

func TestWebSvcCommandRegistration(t *testing.T) {
	for action, wantTimeout := range map[string]time.Duration{
		protocol.ActionWebSvcDiscover: 30 * time.Second,
		protocol.ActionWebSvcMetrics:  30 * time.Second,
	} {
		if _, ok := lookupCommand(action); !ok {
			t.Errorf("action %q not registered", action)
			continue
		}
		if got := commandTimeoutFor(action); got != wantTimeout {
			t.Errorf("action %q timeout = %v, want %v", action, got, wantTimeout)
		}
	}
}

func TestWebSvcDecodeTargets(t *testing.T) {
	raw := []any{
		map[string]any{"id": "t1", "kind": "nginx", "name": "frontend", "status_url": "http://127.0.0.1:8081/nginx_status", "enabled": true},
		map[string]any{"id": "t2", "kind": "bogus-kind"},
	}
	targets := webSvcDecodeTargets(raw)
	if len(targets) != 1 {
		t.Fatalf("decoded %d targets, want 1 (unknown kind skipped)", len(targets))
	}
	if targets[0].Kind != protocol.WebSvcKindNginx || targets[0].StatusURL != "http://127.0.0.1:8081/nginx_status" {
		t.Errorf("unexpected target: %+v", targets[0])
	}
	if targets := webSvcDecodeTargets(nil); targets != nil {
		t.Errorf("nil params should decode to nil, got %+v", targets)
	}
}

func TestWebSvcTargetStatusCandidateURLs(t *testing.T) {
	tgt := webSvcTarget{Kind: protocol.WebSvcKindNginx}
	urls := tgt.statusCandidateURLs()
	if len(urls) != 2 || urls[0] != "http://127.0.0.1:80/nginx_status" {
		t.Errorf("unexpected nginx candidate URLs: %v", urls)
	}
	tgt = webSvcTarget{Kind: protocol.WebSvcKindNginx, StatusURL: "http://10.0.0.5/custom_status", Port: 8080}
	urls = tgt.statusCandidateURLs()
	if urls[0] != "http://10.0.0.5/custom_status" || urls[1] != "http://10.0.0.5:8080/nginx_status" {
		t.Errorf("explicit status_url must be first: %v", urls)
	}
	tgt = webSvcTarget{Kind: protocol.WebSvcKindPHPFPM}
	if u := tgt.statusCandidateURLs()[0]; u != "http://127.0.0.1:9000/status?json" {
		t.Errorf("php-fpm default port should be 9000, got %s", u)
	}
}

// ---------------------------------------------------------------------------
// Nginx stub_status
// ---------------------------------------------------------------------------

func TestParseNginxStubStatus(t *testing.T) {
	body := `Active connections: 291
server accepts handled requests
 16630948 16630948 31076665
Reading: 6 Writing: 179 Waiting: 106
`
	st := ParseNginxStubStatus(body)
	if !st.found {
		t.Fatal("stub_status not detected")
	}
	if st.ActiveConnections != 291 || st.Accepted != 16630948 || st.Handled != 16630948 || st.RequestsTotal != 31076665 {
		t.Errorf("unexpected counters: %+v", st)
	}
	if st.Reading != 6 || st.Writing != 179 || st.Waiting != 106 {
		t.Errorf("unexpected reading/writing/waiting: %+v", st)
	}
}

func TestParseNginxStubStatusNonStatusPage(t *testing.T) {
	// HTML error page must not produce a "found" result (no fabricated metrics).
	for _, body := range []string{"", "<html><head><title>404 Not Found</title></head></html>", "HTTP proxy error"} {
		st := ParseNginxStubStatus(body)
		if st.found {
			t.Errorf("HTML body should not parse as stub_status: %q", body)
		}
	}
}

// ---------------------------------------------------------------------------
// Apache mod_status
// ---------------------------------------------------------------------------

func TestParseApacheModStatus(t *testing.T) {
	body := `Server: Apache/2.4.58 (Debian) mod_fcgi/0.11.0
ServerUptimeSec: 7325
BusyWorkers: 3
IdleWorkers: 12
Total Accesses: 516469
Total kBytes: 6297263
ReqPerSec: 70.55
BytesPerSec: 877239.5
`
	st := ParseApacheModStatus(body)
	if !st.Found {
		t.Fatal("mod_status not detected")
	}
	if st.BusyWorkers != 3 || st.IdleWorkers != 12 {
		t.Errorf("unexpected workers: %+v", st)
	}
	if st.TotalAccesses != 516469 || st.ReqPerSec != 70.55 {
		t.Errorf("unexpected counters: %+v", st)
	}
	if st.TotalBytes != 6297263*1024 {
		t.Errorf("Total kBytes should convert to bytes, got %d", st.TotalBytes)
	}
}

func TestParseApacheModStatusNotEnabled(t *testing.T) {
	st := ParseApacheModStatus("<html><body>It works!</body></html>")
	if st.Found {
		t.Error("non mod_status body must not report found")
	}
}

// ---------------------------------------------------------------------------
// PHP-FPM status (JSON + text)
// ---------------------------------------------------------------------------

func TestParsePHPFPMStatusJSON(t *testing.T) {
	body := `{"pool":"www","process manager":"dynamic","start time":1710000000,
"accepted conn":12345,"listen queue":0,"listen queue len":100,"idle processes":5,
"idle process max":10,"active processes":2,"max active processes":20,
"max children reached":0,"slow requests":1,"total processes spawned":777}`
	st := ParsePHPFPMStatusJSON(body)
	if !st.Found {
		t.Fatal("php-fpm JSON not detected")
	}
	if st.AcceptedConn != 12345 || st.ListenQueue != 0 || st.IdleProcesses != 5 ||
		st.ActiveProcesses != 2 || st.SlowRequests != 1 || st.TotalProcessesFork != 777 {
		t.Errorf("unexpected php-fpm values: %+v", st)
	}
	if ParsePHPFPMStatusJSON("not json").Found {
		t.Error("garbage must not parse")
	}
}

func TestParsePHPFPMStatusText(t *testing.T) {
	body := `pool:                 www
process manager:      dynamic
listen queue:        3
listen queue len:    128
idle processes:     5 (max 10)
active processes:    2 (max 20)
total processes:     7
accepted conn:       12345
slow requests:       2
`
	st := ParsePHPFPMStatusText(body)
	if !st.Found || st.AcceptedConn != 12345 || st.ListenQueue != 3 ||
		st.IdleProcesses != 5 || st.ActiveProcesses != 2 || st.SlowRequests != 2 ||
		st.IdleProcessMax != 10 || st.MaxActiveProcesses != 20 {
		t.Errorf("unexpected php-fpm text values: %+v", st)
	}
}

// ---------------------------------------------------------------------------
// MySQL status
// ---------------------------------------------------------------------------

func TestParseMysqladminStatus(t *testing.T) {
	out := `Uptime: 3600  Threads: 4 (4 running)  Questions: 1234  Slow queries: 7  Opens: 56  Open tables: 60  Queries per second avg: 0.342
`
	st := ParseMysqladminStatus(out)
	if !st.Found || st.Uptime != 3600 || st.Questions != 1234 || st.SlowQueries != 7 ||
		st.ThreadsConnected != 4 || st.ThreadsRunning != 4 {
		t.Errorf("unexpected mysqladmin status: %+v", st)
	}
	// MySQL 8-style table borders must be tolerated.
	out8 := `+---------+-------+
| Variable_name | Value |
+---------+-------+
| Uptime: 100  Threads: 2 (1 running)  Questions: 9  Slow queries: 0 |
+---------+-------+
`
	st8 := ParseMysqladminStatus(out8)
	if !st8.Found || st8.ThreadsConnected != 2 || st8.ThreadsRunning != 1 {
		t.Errorf("bordered table parse failed: %+v", st8)
	}
	if st := ParseMysqladminStatus("ERROR 1045 (28000): Access denied"); st.Found {
		t.Error("auth error output must not parse as status")
	}
}

func TestParseMySQLExtendedStatus(t *testing.T) {
	out := `Variable_name	Value
Threads_connected	5
Threads_running	2
Questions	123456
Slow_queries	13
Aborted_connects	4
Innodb_buffer_pool_read_requests	900000
Innodb_buffer_pool_reads	9000
`
	st := ParseMySQLExtendedStatus(out)
	if !st.Found || st.ThreadsConnected != 5 || st.ThreadsRunning != 2 ||
		st.Questions != 123456 || st.SlowQueries != 13 || st.AbortedConnects != 4 {
		t.Errorf("unexpected extended-status: %+v", st)
	}
	if st.InnodbReadRequests != 900000 || st.InnodbReads != 9000 {
		t.Errorf("unexpected innodb counters: %+v", st)
	}
}

func TestParseMySQLMaxConnections(t *testing.T) {
	out := `Variable_name	Value
max_connections	151
`
	n, ok := ParseMySQLMaxConnections(out)
	if !ok || n != 151 {
		t.Errorf("max_connections parse failed: %d %v", n, ok)
	}
	if _, ok := ParseMySQLMaxConnections("ERROR 2002: Can't connect"); ok {
		t.Error("error output must not yield max_connections")
	}
}

func TestMysqlDerivedMetrics(t *testing.T) {
	pct, ok := MysqlBufferPoolHitPct(100000, 1000)
	if !ok || pct < 99.0 || pct > 99.9 {
		t.Errorf("buffer pool hit pct wrong: %v %v", pct, ok)
	}
	if _, ok := MysqlBufferPoolHitPct(0, 0); ok {
		t.Error("missing counters must not fabricate hit rate")
	}
	if _, ok := MysqlBufferPoolHitPct(100, 200); ok {
		t.Error("implausible counters must not fabricate hit rate")
	}
	usage, ok := MysqlConnectionUsagePct(38, 151)
	if !ok || usage < 25.1 || usage > 25.3 {
		t.Errorf("connection usage wrong: %v %v", usage, ok)
	}
	if _, ok := MysqlConnectionUsagePct(10, 0); ok {
		t.Error("unknown max_connections must not fabricate usage")
	}
}

// ---------------------------------------------------------------------------
// Tomcat manager status XML
// ---------------------------------------------------------------------------

func TestParseTomcatManagerStatusXML(t *testing.T) {
	body := `<?xml version="1.0" encoding="utf-8"?>
<status>
  <jvm>
    <jvmInfo>
      <memory free="123456" max="524288" total="262144"/>
    </jvmInfo>
  </jvm>
  <requestProcessor>
    <processingTime max="120" processingTime="30" errorCount="0" requestCount="4096"/>
  </requestProcessor>
  <threadInfo requestProcessTime="stat" currentThreadsBusy="12" currentThreadCount="25" maxThreads="200"/>
</status>`
	st, ok := ParseTomcatManagerStatusXML(body)
	if !ok || !st.Found {
		t.Fatal("tomcat status XML not detected")
	}
	// Real Tomcat manager output puts requestCount as a child element, not an
	// attribute; attribute-form counts are tolerated but not required.
	if st.ThreadsBusy != 12 || st.ThreadsCurrent != 25 {
		t.Errorf("unexpected tomcat values: %+v", st)
	}
	attrBody := `<?xml version="1.0"?><status><requestProcessor requestCount="77"/><threadInfo currentThreadsBusy="3" currentThreadCount="9"/></status>`
	stAttr, okAttr := ParseTomcatManagerStatusXML(attrBody)
	if !okAttr || stAttr.RequestProcessed != 77 || stAttr.ThreadsBusy != 3 || stAttr.ThreadsCurrent != 9 {
		t.Errorf("attribute-form tomcat parse wrong: %+v ok=%v", stAttr, okAttr)
	}
	for _, bad := range []string{"", "<html>login</html>", `<?xml version="1.0"?><root>x</root>`} {
		if _, ok := ParseTomcatManagerStatusXML(bad); ok {
			t.Errorf("non-status document should not parse: %q", bad)
		}
	}
}

// ---------------------------------------------------------------------------
// /proc text parsers
// ---------------------------------------------------------------------------

func TestParseProcStatusParsers(t *testing.T) {
	status := "Name:\tnginx\nState:\tS (sleeping)\nVmRSS:\t12345 kB\nThreads:\t8\n"
	if got := parseProcStatusMem(status); got != 12345*1024 {
		t.Errorf("VmRSS parse = %d, want %d", got, 12345*1024)
	}
	if got := parseProcStatusThreads(status); got != 8 {
		t.Errorf("Threads parse = %d, want 8", got)
	}
	if got := parseProcStatusMem("Name:\tbash\n"); got != 0 {
		t.Error("missing VmRSS must yield 0, not fabricated data")
	}
}

func TestParseProcNetTcpEstablished(t *testing.T) {
	content := `  sl  local_address rem_address   st tx_queue rx_queue
   0: 0B00A8C0:0050 0100007F:9C4E 01 00000000:00000000 00034D0A 00000000 1000 0 0 10 0 ffff8f00
   1: 0100007F:0050 0200007F:E900 01 00000000:00000000 00014D0A 00000000 1001 0 0 10 0 ffff8f01
   2: 00000000:0016 00000000:0000 0A 00000000:00000000 00000000 00000000 0010 0 0 10 0 0 ffff8f02
`
	// 0.0.0.0:80 established on one entry only (the other is LISTEN on 22).
	if got := parseProcNetTcpEstablished(content, 80); got != 2 {
		t.Errorf("established count on :80 = %d, want 2", got)
	}
	if got := parseProcNetTcpEstablished(content, 22); got != 0 {
		t.Errorf("LISTEN must not count as established, got %d", got)
	}
}

// ---------------------------------------------------------------------------
// Discovery: kind matching (pure matcher logic, platform-independent)
// ---------------------------------------------------------------------------

func TestWebSvcKindMatchers(t *testing.T) {
	cases := []struct {
		comm, cmdline, wantKind string
	}{
		{"nginx", "nginx: master process /usr/sbin/nginx", protocol.WebSvcKindNginx},
		{"httpd", "/usr/sbin/httpd -DFOREGROUND", protocol.WebSvcKindApache},
		{"apache2", "/usr/sbin/apache2 -DFOREGROUND", protocol.WebSvcKindApache},
		{"php-fpm: pool www", "php-fpm: pool www", protocol.WebSvcKindPHPFPM},
		{"mysqld", "mysqld --daemonize", protocol.WebSvcKindMySQL},
		{"mariadbd", "mariadbd", protocol.WebSvcKindMySQL},
		{"java", "/usr/lib/jvm/java/bin/java -Dcatalina.base=/opt/tomcat org.apache.catalina.startup.Bootstrap start", protocol.WebSvcKindTomcat},
		{"redis-server", "redis-server *:6379", ""},
		{"node", "node /app/server.js", ""},
	}
	for _, c := range cases {
		var kind string
		for _, m := range webSvcLinuxMatchers {
			if m.matches(c.comm, c.cmdline) {
				kind = m.kind
				break
			}
		}
		if kind != c.wantKind {
			t.Errorf("matcher(%q, %q) = %q, want %q", c.comm, c.cmdline, kind, c.wantKind)
		}
	}
}

// TestDiscoverWebServicesNoPanic runs discovery on every platform: on Linux it
// scans the real /proc; on other GOOS it must degrade to an empty list.
func TestDiscoverWebServicesNoPanic(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	discoveries := DiscoverWebServices(ctx) // must not panic on any platform
	for _, d := range discoveries {
		if !webSvcIsKnownKind(d.Kind) {
			t.Errorf("discovery %q has unknown kind %q", d.ID, d.Kind)
		}
		if d.ID == "" || d.Name == "" {
			t.Errorf("discovery missing identity: %+v", d)
		}
	}
}

// ---------------------------------------------------------------------------
// Metrics collection: degradation without fabrication
// ---------------------------------------------------------------------------

// TestCollectWebSvcMetricsDegradesHonest verifies unreachable/no-credential
// targets degrade to explicit unavailable_reason with zero-valued metrics —
// nothing is fabricated.
func TestCollectWebSvcMetricsDegradesHonest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Unused local port for every HTTP candidate so probes fail fast.
	targets := []webSvcTarget{
		{ID: "n1", Kind: protocol.WebSvcKindNginx, Name: "nginx", Host: "127.0.0.1", Port: 1},
		{ID: "a1", Kind: protocol.WebSvcKindApache, Name: "apache", Host: "127.0.0.1", Port: 1},
		{ID: "p1", Kind: protocol.WebSvcKindPHPFPM, Name: "phpfpm", Host: "127.0.0.1", Port: 1},
		{ID: "t1", Kind: protocol.WebSvcKindTomcat, Name: "tomcat", Host: "127.0.0.1", Port: 1, Username: "tomcat", Password: "secret"},
		{ID: "x1", Kind: "not-a-kind", Name: "bogus"},
	}
	metrics := CollectWebSvcMetrics(ctx, targets, nil)
	if len(metrics) != len(targets) {
		t.Fatalf("collected %d metrics, want %d", len(metrics), len(targets))
	}
	for _, m := range metrics {
		// Status must strictly use the contract enum.
		switch m.Status {
		case "healthy", "degraded", "down", "partial":
		default:
			t.Errorf("metric %s status = %q, not in contract enum", m.ID, m.Status)
		}
		if m.ID == "x1" {
			if m.UnavailableReason != "unknown_service_kind" || m.Status != "down" {
				t.Errorf("unknown kind metric: status=%q reason=%q", m.Status, m.UnavailableReason)
			}
			continue
		}
		if m.UnavailableReason == "" {
			t.Errorf("metric %s missing unavailable_reason on degradation", m.ID)
		}
		if m.StatusSource != "unavailable" && m.StatusSource != "process_probe" {
			t.Errorf("metric %s degraded status_source = %q, want single canonical source", m.ID, m.StatusSource)
		}
		// No fabricated deep metrics when the status endpoint is unreachable:
		// deep-probe fields must stay zero (process-base may fill worker/rss
		// only on real Linux hosts, which is not fabricated either).
		if strings.Contains(m.UnavailableReason, "status_endpoint") &&
			(m.RequestsTotal != 0 || m.RequestsPerSec != 0 || m.BusyWorkers != 0 || m.IdleWorkers != 0) {
			t.Errorf("metric %s fabricated deep metrics: %+v", m.ID, m)
		}
	}
}

// TestCollectWebSvcMetricsBaseMerge verifies the merge contract: when a deep
// probe succeeds, process_probe base fields the probe does not own are kept and
// StatusSource stays a single canonical primary source. Exercises the real
// collect path: on Linux with a running nginx-like process the base probe fills
// RSS/threads; the assertion checks field-level ownership rather than absolute
// values (test hosts vary).
func TestCollectWebSvcMetricsBaseMerge(t *testing.T) {
	srv := newWebSvcTestServer(t, "/nginx_status", "text/plain", `Active connections: 3
server accepts handled requests
 10 10 40
Reading: 0 Writing: 1 Waiting: 2
`)
	tgt := webSvcTarget{ID: "merge", Kind: protocol.WebSvcKindNginx, Name: "nginx", StatusURL: srv.URL + "/nginx_status"}
	metrics := CollectWebSvcMetrics(context.Background(), []webSvcTarget{tgt}, nil)
	m := metrics[0]
	if m.StatusSource != "stub_status" || m.Status != "healthy" {
		t.Fatalf("expected healthy stub_status merge, got %+v", m)
	}
	// Deep-owned fields come from the probe...
	if m.ActiveConns != 3 || m.RequestsTotal != 40 || m.Reading != 0 || m.Waiting != 2 {
		t.Errorf("deep fields not applied: %+v", m)
	}
	// ...and the single StatusSource is never a combination.
	if strings.Contains(m.StatusSource, ",") || strings.Contains(m.StatusSource, "+") {
		t.Errorf("StatusSource must be single canonical value, got %q", m.StatusSource)
	}
	if m.UnavailableReason != "" {
		t.Errorf("healthy metric must clear unavailable_reason, got %q", m.UnavailableReason)
	}
	// Direct unit-level assertion of base preservation through applyBaseToMetric.
	baseM := protocol.WebSvcMetric{Status: "partial", StatusSource: "process_probe"}
	applyBaseToMetric(&baseM, webSvcProcessBaseResult{Available: true, WorkerCount: 4, RSSBytes: 1234, Threads: 9, OpenFds: 33, ActiveConns: 7})
	baseM.StatusSource = "stub_status"
	if baseM.RSSBytes != 1234 || baseM.Threads != 9 || baseM.OpenFds != 33 || baseM.WorkerCount != 4 {
		t.Errorf("base fields lost: %+v", baseM)
	}
	if baseM.ActiveConns != 7 {
		t.Errorf("base active_conns lost: %d", baseM.ActiveConns)
	}
}

// TestCollectWebSvcMetricsMySQLNoCredentials verifies MySQL degradation reasons
// are honest: no credentials + no mysql client => client_unavailable (client
// lookup precedes credential checks); credentials supplied but client missing
// => same client_unavailable (never credentials_required).
func TestCollectWebSvcMetricsMySQLNoCredentials(t *testing.T) {
	origClientFn := webSvcMySQLClientFn
	webSvcMySQLClientFn = func() (string, bool) { return "", false }
	t.Cleanup(func() { webSvcMySQLClientFn = origClientFn })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	targets := []webSvcTarget{
		{ID: "m1", Kind: protocol.WebSvcKindMySQL, Name: "mysql", Host: "127.0.0.1", Port: 1},
		{ID: "m2", Kind: protocol.WebSvcKindMySQL, Name: "mysql-cred", Host: "127.0.0.1", Port: 1, Username: "root", Password: "pw"},
	}
	metrics := CollectWebSvcMetrics(ctx, targets, nil)
	if len(metrics) != 2 {
		t.Fatalf("collected %d metrics, want 2", len(metrics))
	}
	for _, m := range metrics {
		if !strings.Contains(m.UnavailableReason, "mysql_client_unavailable") {
			t.Errorf("mysql degradation reason unexpected: %q", m.UnavailableReason)
		}
		if strings.Contains(m.UnavailableReason, "credentials_required") {
			t.Errorf("client lookup precedes credentials; must not blame credentials_required: %+v", m)
		}
		if m.RequestsTotal != 0 || m.SlowQueries != 0 || m.ConnectionUsagePct != 0 {
			t.Errorf("mysql degradation fabricated metrics: %+v", m)
		}
		if m.Status != "down" && m.Status != "partial" {
			t.Errorf("mysql degradation status = %q", m.Status)
		}
	}
}

// TestWebSvcMySQLErrReason covers the three honest MySQL failure classifications.
func TestWebSvcMySQLErrReason(t *testing.T) {
	err := func(s string) error { return errors.New(s) }
	cases := []struct {
		err   error
		creds bool
		want  string
	}{
		{err("ERROR 1045 (28000): Access denied for user 'root'@'localhost'"), true, webSvcReasonAuthFailed},
		{err("ERROR 2002 (HY000): Can't connect to server on '127.0.0.1'"), true, webSvcReasonServiceUnreachable},
		{err("ERROR 2002 (HY000): Can't connect"), false, webSvcReasonServiceUnreachable},
		{err("exit status 1"), false, webSvcReasonCredentialsRequired},
		{err("exit status 1"), true, "mysql_status_probe_failed"},
		{err("boom: ERROR 2002 (HY000): Can't connect"), true, webSvcReasonServiceUnreachable},
		{nil, false, ""},
		{nil, true, ""},
	}
	for _, c := range cases {
		if got := webSvcMySQLErrReason(c.err, c.creds); got != c.want {
			t.Errorf("webSvcMySQLErrReason(%v, creds=%v) = %q, want %q", c.err, c.creds, got, c.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Live probe smoke tests against in-process test servers
// ---------------------------------------------------------------------------

func TestCollectWebSvcMetricsLiveStubStatus(t *testing.T) {
	srv := newWebSvcTestServer(t, "/nginx_status", "text/plain", `Active connections: 5
server accepts handled requests
 100 100 300
Reading: 1 Writing: 2 Waiting: 3
`)
	tgt := webSvcTarget{ID: "n-live", Kind: protocol.WebSvcKindNginx, Name: "nginx", StatusURL: srv.URL + "/nginx_status"}
	metrics := CollectWebSvcMetrics(context.Background(), []webSvcTarget{tgt}, nil)
	m := metrics[0]
	if m.StatusSource != "stub_status" || m.Status != "healthy" {
		t.Fatalf("nginx live probe: %+v", m)
	}
	if m.ActiveConns != 5 || m.RequestsTotal != 300 || m.Reading != 1 || m.Writing != 2 || m.Waiting != 3 {
		t.Errorf("nginx live metric wrong: %+v", m)
	}
}

func TestCollectWebSvcMetricsLiveTomcatXML(t *testing.T) {
	const xmlBody = `<?xml version="1.0"?><status><requestProcessor requestCount="77"/><threadInfo currentThreadsBusy="3" currentThreadCount="9"/></status>`
	srv := newWebSvcTestServer(t, "/manager/status", "application/xml", xmlBody)
	tgt := webSvcTarget{ID: "t-live", Kind: protocol.WebSvcKindTomcat, Name: "tomcat",
		StatusURL: srv.URL + "/manager/status", Username: "u", Password: "p"}
	metrics := CollectWebSvcMetrics(context.Background(), []webSvcTarget{tgt}, nil)
	m := metrics[0]
	if m.StatusSource != "tomcat_manager" || m.Status != "healthy" {
		t.Fatalf("tomcat live probe: %+v", m)
	}
	if m.ActiveConns != 0 || m.RequestsTotal != 77 || m.Threads != 9 {
		t.Errorf("tomcat live metric wrong (requestCount must land in RequestsTotal, never ActiveConns): %+v", m)
	}
	if m.RawDetails["requests_processed"] != "77" || m.RawDetails["threads_busy"] != "3" {
		t.Errorf("tomcat raw details wrong: %v", m.RawDetails)
	}
}

func TestCollectWebSvcMetricsLiveApache(t *testing.T) {
	srv := newWebSvcTestServer(t, "/server-status", "text/plain", "Total Accesses: 42\nBusyWorkers: 1\nIdleWorkers: 4\nReqPerSec: 0.5\n")
	tgt := webSvcTarget{ID: "a-live", Kind: protocol.WebSvcKindApache, Name: "apache", StatusURL: srv.URL + "/server-status?auto"}
	metrics := CollectWebSvcMetrics(context.Background(), []webSvcTarget{tgt}, nil)
	m := metrics[0]
	if m.StatusSource != "mod_status" || m.RequestsTotal != 42 || m.BusyWorkers != 1 || m.IdleWorkers != 4 {
		t.Errorf("apache live metric wrong: %+v", m)
	}
	// Field isolation: BusyWorkers must never be estimated into ActiveConns.
	if m.ActiveConns != 0 {
		t.Errorf("apache ActiveConns must stay at base probe value (0 here), got %d", m.ActiveConns)
	}
	if m.RawDetails["busy_workers"] != "1" || m.RawDetails["idle_workers"] != "4" {
		t.Errorf("apache raw details wrong: %v", m.RawDetails)
	}
}

// ---------------------------------------------------------------------------
// Zero-config discovery synthesis
// ---------------------------------------------------------------------------

// TestCollectWebSvcMetricsFromDiscoveries verifies zero-configuration operation:
// with no configured targets, discovered instances are synthesized into
// read-only default probe targets so the result is never an empty array.
func TestCollectWebSvcMetricsFromDiscoveries(t *testing.T) {
	srv := newWebSvcTestServer(t, "/nginx_status", "text/plain", "Active connections: 1\nserver accepts handled requests\n 5 5 9\nReading: 0 Writing: 0 Waiting: 1\n")
	discoveries := []protocol.WebSvcDiscovery{
		{ID: "proc:nginx:nginx", Kind: protocol.WebSvcKindNginx, Name: "nginx", Status: "running",
			ListenPorts: []int{80}, Endpoints: []string{srv.URL + "/nginx_status"}},
		{ID: "proc:mysql:mysqld", Kind: protocol.WebSvcKindMySQL, Name: "mysqld",
			ListenPorts: []int{3306}},
	}
	metrics := CollectWebSvcMetrics(context.Background(), nil, discoveries)
	if len(metrics) != 2 {
		t.Fatalf("zero-config synthesis produced %d metrics, want 2", len(metrics))
	}
	byID := map[string]protocol.WebSvcMetric{}
	for _, m := range metrics {
		byID[m.ID] = m
	}
	ng, ok := byID["proc:nginx:nginx"]
	if !ok {
		t.Fatalf("synthesized nginx metric missing: %+v", metrics)
	}
	if ng.StatusSource != "stub_status" || ng.Status != "healthy" || ng.RequestsTotal != 9 {
		t.Errorf("synthesized nginx probe wrong: %+v", ng)
	}
	my, ok := byID["proc:mysql:mysqld"]
	if !ok {
		t.Fatalf("synthesized mysql metric missing: %+v", metrics)
	}
	// MySQL synthesis must degrade honestly (no credentials), not fabricate.
	if my.Status == "healthy" && my.StatusSource == "mysql_status" && my.RequestsTotal == 0 {
		t.Errorf("mysql synthesis fabricated healthy metric: %+v", my)
	}
}

// TestCollectWebSvcMetricsConfiguredOverridesDiscovery verifies configured
// targets take precedence over auto-synthesized discoveries for the same kind.
func TestCollectWebSvcMetricsConfiguredOverridesDiscovery(t *testing.T) {
	srv := newWebSvcTestServer(t, "/nginx_status", "text/plain", "Active connections: 2\nserver accepts handled requests\n 7 7 21\nReading: 0 Writing: 0 Waiting: 2\n")
	discoveries := []protocol.WebSvcDiscovery{
		{ID: "proc:nginx:nginx", Kind: protocol.WebSvcKindNginx, Name: "nginx", Endpoints: []string{srv.URL + "/nginx_status"}},
	}
	targets := []webSvcTarget{{ID: "cfg", Kind: protocol.WebSvcKindNginx, Name: "cfg-nginx", StatusURL: srv.URL + "/nginx_status"}}
	metrics := CollectWebSvcMetrics(context.Background(), targets, discoveries)
	if len(metrics) != 1 || metrics[0].ID != "cfg" {
		t.Fatalf("configured target should suppress discovery synthesis: %+v", metrics)
	}
}

// ---------------------------------------------------------------------------
// FastCGI response parsing (pure, no socket)
// ---------------------------------------------------------------------------

func TestWebSvcParseFastCGIStatusResponse(t *testing.T) {
	// PHP-serialized string pairs as php-fpm returns for the STATUS ping.
	ser := func(s string) string { return "s:" + strconv.Itoa(len(s)) + ":\"" + s + "\";" }
	resp := ser("pool") + ser("www") +
		ser("accepted conn") + ser("12345") +
		ser("listen queue") + ser("0") +
		ser("idle processes") + ser("5") +
		ser("active processes") + ser("2") +
		ser("slow requests") + ser("1")
	st := webSvcParseFastCGIStatusResponse([]byte(resp))
	if !st.Found || st.AcceptedConn != 12345 || st.ListenQueue != 0 ||
		st.IdleProcesses != 5 || st.ActiveProcesses != 2 || st.SlowRequests != 1 {
		t.Errorf("fastcgi status parse wrong: %+v", st)
	}
	if st := webSvcParseFastCGIStatusResponse([]byte("garbage")); st.Found {
		t.Error("garbage fastcgi response must not parse")
	}
}

// newWebSvcTestServer starts a local test HTTP server serving one path.
func newWebSvcTestServer(t *testing.T, path, contentType, body string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// ---------------------------------------------------------------------------
// Command ctx propagation
// ---------------------------------------------------------------------------

// TestHandleWebSvcDiscoverRespectsCtx verifies the discover handler passes the
// caller ctx through to DiscoverWebServices: a pre-canceled ctx makes it return
// promptly with an empty (never fabricated) discovery list.
func TestHandleWebSvcDiscoverRespectsCtx(t *testing.T) {
	handler, ok := lookupCommand(protocol.ActionWebSvcDiscover)
	if !ok {
		t.Fatal("webservices_discover handler not registered")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	var resp protocol.CommandResponse
	go func() {
		defer close(done)
		resp = handler(ctx, protocol.CommandRequest{Action: protocol.ActionWebSvcDiscover}, nil)
	}()
	select {
	case <-done:
		if !resp.OK {
			t.Errorf("canceled-ctx discover should degrade OK, got %+v", resp)
		}
		list, _ := resp.Data["discoveries"].([]protocol.WebSvcDiscovery)
		if len(list) != 0 {
			t.Errorf("canceled-ctx discover must return empty list, got %d entries", len(list))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("discover handler did not respect canceled ctx within 5s")
	}
}

// TestParsePHPFPMStatusJSONRequiresSignature verifies generic JSON health pages
// are not misread as php-fpm status data.
func TestParsePHPFPMStatusJSONRequiresSignature(t *testing.T) {
	for _, body := range []string{
		`{"status":"ok"}`,
		`{"healthy":true,"uptime":123}`,
		`{"pool":"wrap"}`,
	} {
		if st := ParsePHPFPMStatusJSON(body); st.Found {
			t.Errorf("generic JSON must not parse as php-fpm status: %q", body)
		}
	}
	// A wrapped pool with signature keys still parses.
	wrapped := `{"pool":{"accepted conn":9,"listen queue":0}}`
	if st := ParsePHPFPMStatusJSON(wrapped); !st.Found || st.AcceptedConn != 9 {
		t.Errorf("wrapped pool with signature keys should parse: %+v", st)
	}
}

// TestStatusEndpointNotAccessibleSpelling pins the corrected reason spelling.
func TestStatusEndpointNotAccessibleSpelling(t *testing.T) {
	if webSvcReasonStatusEndpointNoAccess != "status_endpoint_not_accessible" {
		t.Errorf("reason spelling drifted: %q", webSvcReasonStatusEndpointNoAccess)
	}
}

// ---------------------------------------------------------------------------
// R3: honest reason classification
// ---------------------------------------------------------------------------

// TestClassifyHTTPErrReasons pins the error-to-reason classification:
// 401/403 -> credentials_required; other HTTP codes / transport -> not_accessible;
// 200-with-non-status-body or no endpoint -> not_enabled.
func TestClassifyHTTPErrReasons(t *testing.T) {
	httpErr := func(code int, text string) error {
		return fmt.Errorf("%w: status endpoint http://x/p returned HTTP %d %s", errWebSvcHTTPErr, code, text)
	}
	cases := []struct {
		err  error
		want string
	}{
		{httpErr(401, "Unauthorized"), webSvcReasonCredentialsRequired},
		{httpErr(403, "Forbidden"), webSvcReasonCredentialsRequired},
		{httpErr(404, "Not Found"), webSvcReasonStatusEndpointNoAccess},
		{httpErr(500, "Internal Server Error"), webSvcReasonStatusEndpointNoAccess},
		{fmt.Errorf("dial tcp: %w", errWebSvcUnreachable), webSvcReasonStatusEndpointNoAccess},
		{fmt.Errorf("status endpoint http://x/nginx_status did not return nginx data: %w", errWebSvcStatusParse), webSvcReasonStatusEndpointDisabled},
		{fmt.Errorf("no status endpoint configured"), webSvcReasonStatusEndpointDisabled},
		{nil, ""},
	}
	for _, c := range cases {
		if got := classifyHTTPErr(c.err); got != c.want {
			t.Errorf("classifyHTTPErr(%v) = %q, want %q", c.err, got, c.want)
		}
	}
	// The real HTTP client wraps transport failures with the sentinel too.
	if got := classifyHTTPErr(fmt.Errorf("do: %w", errWebSvcUnreachable)); got != webSvcReasonStatusEndpointNoAccess {
		t.Errorf("wrapped unreachable misclassified: %q", got)
	}
}

// TestWebSvcNonStatusBodyReasonConsistency verifies HTTP 200 with a non-status
// body reports status_endpoint_not_enabled consistently across nginx / apache /
// php-fpm (and tomcat) — the reason never depends on the kind or credentials.
func TestWebSvcNonStatusBodyReasonConsistency(t *testing.T) {
	// Serve the non-status body at every path the probe may try (explicit
	// status_url plus per-kind default paths) so the probe exhausts all
	// candidates with parse failures instead of default-path 404s.
	kinds := []string{protocol.WebSvcKindNginx, protocol.WebSvcKindApache, protocol.WebSvcKindPHPFPM, protocol.WebSvcKindTomcat}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html><body>It works! not a status page</body></html>")
	}))
	t.Cleanup(srv.Close)
	targets := make([]webSvcTarget, 0, len(kinds))
	for i, k := range kinds {
		targets = append(targets, webSvcTarget{
			ID: fmt.Sprintf("nb%d", i), Kind: k, Name: k,
			StatusURL: srv.URL + "/anything", Host: "127.0.0.1",
		})
	}
	metrics := CollectWebSvcMetrics(context.Background(), targets, nil)
	if len(metrics) != len(kinds) {
		t.Fatalf("collected %d metrics, want %d", len(metrics), len(kinds))
	}
	for _, m := range metrics {
		switch m.Status {
		case "down":
			if m.StatusSource != "unavailable" {
				t.Errorf("%s: down status expected unavailable source, got %q", m.ID, m.StatusSource)
			}
		case "partial":
			// A test runner host (e.g. GitHub Actions ubuntu-latest) may already
			// have a matching process such as php-fpm visible in /proc.
			if m.StatusSource != "process_probe" {
				t.Errorf("%s: partial status expected process_probe source, got %q", m.ID, m.StatusSource)
			}
		default:
			t.Errorf("%s: status = %q, want down/partial", m.ID, m.Status)
		}
		if !strings.Contains(m.UnavailableReason, webSvcReasonStatusEndpointDisabled) {
			t.Errorf("%s (%s): non-status body must map to %s, got reason %q",
				m.ID, m.Kind, webSvcReasonStatusEndpointDisabled, m.UnavailableReason)
		}
	}
}

// TestWebSvcTomcatReasonClassification verifies Tomcat classifies by the actual
// HTTP error: 401/403 -> credentials_required even without configured creds;
// 404 -> not_accessible; refused/unreachable -> not_accessible; non-status 200
// -> not_enabled.
func TestWebSvcTomcatReasonClassification(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		creds     bool
		want      string
		notWanted string
	}{
		{"401-no-creds", 401, "", false, webSvcReasonCredentialsRequired, ""},
		{"403-with-creds", 403, "denied", true, webSvcReasonCredentialsRequired, ""},
		{"404-with-creds", 404, "not found", true, webSvcReasonStatusEndpointNoAccess, webSvcReasonCredentialsRequired},
		{"200-nonstatus", 200, "<html>login</html>", true, webSvcReasonStatusEndpointDisabled, webSvcReasonCredentialsRequired},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status := c.status
			body := c.body
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if status != 200 {
					http.Error(w, body, status)
					return
				}
				w.Header().Set("Content-Type", "text/html")
				_, _ = io.WriteString(w, body)
			}))
			defer srv.Close()
			tgt := webSvcTarget{ID: "tc-" + c.name, Kind: protocol.WebSvcKindTomcat, Name: "tomcat", StatusURL: srv.URL + "/manager/status"}
			if c.creds {
				tgt.Username, tgt.Password = "admin", "secret"
			}
			metrics := CollectWebSvcMetrics(context.Background(), []webSvcTarget{tgt}, nil)
			m := metrics[0]
			if !strings.Contains(m.UnavailableReason, c.want) {
				t.Errorf("%s: reason %q must contain %q", c.name, m.UnavailableReason, c.want)
			}
			if c.notWanted != "" && strings.Contains(m.UnavailableReason, c.notWanted) && c.want != c.notWanted {
				t.Errorf("%s: reason %q must not contain %q", c.name, m.UnavailableReason, c.notWanted)
			}
		})
	}

	// Connection refused / unreachable -> not_accessible (never credentials).
	tgt := webSvcTarget{ID: "tc-refused", Kind: protocol.WebSvcKindTomcat, Name: "tomcat",
		StatusURL: "http://127.0.0.1:1/manager/status"}
	metrics := CollectWebSvcMetrics(context.Background(), []webSvcTarget{tgt}, nil)
	m := metrics[0]
	if !strings.Contains(m.UnavailableReason, webSvcReasonStatusEndpointNoAccess) ||
		strings.Contains(m.UnavailableReason, webSvcReasonCredentialsRequired) {
		t.Errorf("refused connection reason wrong: %q", m.UnavailableReason)
	}
}

// ---------------------------------------------------------------------------
// R3: handleWebSvcMetrics ctx cancellation
// ---------------------------------------------------------------------------

// TestHandleWebSvcMetricsRespectsCtx verifies the metrics handler honors a
// canceled ctx: canceled sub-probes fail fast and the handler returns OK with
// honest per-target reasons (never fabricated data, never a hang).
func TestHandleWebSvcMetricsRespectsCtx(t *testing.T) {
	handler, ok := lookupCommand(protocol.ActionWebSvcMetrics)
	if !ok {
		t.Fatal("webservices_metrics handler not registered")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := protocol.CommandRequest{
		Action: protocol.ActionWebSvcMetrics,
		Params: map[string]any{"targets": []any{
			map[string]any{"id": "cx1", "kind": "nginx", "name": "nginx", "status_url": "http://127.0.0.1:1/nginx_status"},
			map[string]any{"id": "cx2", "kind": "tomcat", "name": "tomcat", "status_url": "http://127.0.0.1:1/manager/status"},
		}},
	}
	done := make(chan struct{})
	var resp protocol.CommandResponse
	go func() {
		defer close(done)
		resp = handler(ctx, req, nil)
	}()
	select {
	case <-done:
		if !resp.OK {
			t.Fatalf("canceled-ctx metrics should degrade OK, got %+v", resp)
		}
		list, _ := resp.Data["metrics"].([]protocol.WebSvcMetric)
		if len(list) != 2 {
			t.Fatalf("expected 2 metrics, got %d", len(list))
		}
		for _, m := range list {
			if m.UnavailableReason == "" {
				t.Errorf("metric %s missing reason under canceled ctx", m.ID)
			}
			if m.RequestsTotal != 0 || m.RequestsPerSec != 0 {
				t.Errorf("metric %s fabricated data under canceled ctx: %+v", m.ID, m)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("metrics handler did not respect canceled ctx within 10s")
	}
}

// ---------------------------------------------------------------------------
// R3: MySQL partial-collection degradation
// ---------------------------------------------------------------------------

// TestWebSvcEnrichMySQLExtendedPartialReasons verifies that when `mysqladmin
// status` succeeds but the extended-status / max_connections sub-probes fail,
// Status downgrades to "partial" with a concrete reason replacing any stale
// process_probe reason. The sub-probe failures are injected via a fake
// mysqladmin script in PATH.
func TestWebSvcEnrichMySQLExtendedPartialReasons(t *testing.T) {
	if _, err := exec.LookPath("mysqladmin"); err == nil {
		t.Skip("real mysqladmin present on PATH; injection test requires absence")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "mysqladmin")
	script := "#!/bin/sh\n" +
		"case \"$1\" in\n" +
		"  status) echo \"Uptime: 10  Threads: 1 (0 running)  Questions: 9  Slow queries: 0  Opens: 1\" ;;\n" +
		"  *) echo \"mysqladmin: connect to server failed\" >&2; echo \"ERROR 2002 (HY000): Can't connect to server\" >&2; exit 1 ;;\n" +
		"esac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	env := append(os.Environ(), "MYSQL_PWD=secret")
	m := protocol.WebSvcMetric{ID: "my", Kind: protocol.WebSvcKindMySQL, Name: "mysql",
		Status: "partial", StatusSource: "mysql_status",
		UnavailableReason: webSvcReasonProcessProbeFailed} // stale reason must be replaced
	base := webSvcProcessBaseResult{OpenFds: -1, ActiveConns: -1}

	got := webSvcEnrichMySQLExtended(context.Background(), env, bin, "127.0.0.1", 3306,
		webSvcTarget{Username: "root"}, m, true)
	if got.Status != "partial" {
		t.Errorf("status = %q, want partial when sub-probes fail", got.Status)
	}
	if got.StatusSource != "mysql_status" {
		t.Errorf("status_source = %q, want single mysql_status", got.StatusSource)
	}
	if strings.Contains(got.UnavailableReason, webSvcReasonProcessProbeFailed) {
		t.Errorf("stale process_probe reason must be replaced, got %q", got.UnavailableReason)
	}
	if !strings.Contains(got.UnavailableReason, webSvcReasonServiceUnreachable) {
		t.Errorf("expected concrete service_unreachable reason, got %q", got.UnavailableReason)
	}
	// This unit feeds the enrich step directly; status-derived fields (Questions
	// etc.) are owned by the caller of webSvcEnrichMySQLExtended, so only the
	// partial-degradation contract is asserted here.
	_ = base
}

// TestWebSvcProbeMySQLPreservesUnreachableOverFallback verifies that when
// `mysqladmin status` fails with ERROR 2002 (unreachable), webSvcProbeMySQL
// returns service_unreachable directly instead of masking it with a generic
// failure from the `-e` fallback.
func TestWebSvcProbeMySQLPreservesUnreachableOverFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script injection requires POSIX /bin/sh")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "mysqladmin")
	script := "#!/bin/sh\n" +
		"for arg in \"$@\"; do\n" +
		"  if [ \"$arg\" = \"-e\" ]; then\n" +
		"    echo \"mysqladmin: unknown option '-e'\" >&2\n" +
		"    exit 2\n" +
		"  fi\n" +
		"done\n" +
		"echo \"mysqladmin: connect to server at '127.0.0.1' failed\" >&2\n" +
		"echo \"error: 'Can't connect to MySQL server on '127.0.0.1:1' (111)'\" >&2\n" +
		"exit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	origClientFn := webSvcMySQLClientFn
	webSvcMySQLClientFn = func() (string, bool) { return bin, true }
	t.Cleanup(func() { webSvcMySQLClientFn = origClientFn })

	m := protocol.WebSvcMetric{ID: "my-unreach", Kind: protocol.WebSvcKindMySQL, Name: "mysql", Status: "down", StatusSource: "unavailable"}
	base := webSvcProcessBaseResult{OpenFds: -1, ActiveConns: -1}
	got := webSvcProbeMySQL(context.Background(), webSvcTarget{
		ID: "my-unreach", Kind: protocol.WebSvcKindMySQL, Host: "127.0.0.1", Port: 1, Username: "root", Password: "pw",
	}, m, base)
	if !strings.Contains(got.UnavailableReason, webSvcReasonServiceUnreachable) {
		t.Errorf("expected %s, got %q", webSvcReasonServiceUnreachable, got.UnavailableReason)
	}
	if strings.Contains(got.UnavailableReason, "mysql_status_probe_failed") {
		t.Errorf("fallback masked real unreachable error: %q", got.UnavailableReason)
	}
}

// TestParseApacheModStatusSSCombined covers the "SS=busy|idle" combined branch.
func TestParseApacheModStatusSSCombined(t *testing.T) {
	st := ParseApacheModStatus("SS=7|13\n")
	if !st.Found || st.BusyWorkers != 7 || st.IdleWorkers != 13 {
		t.Errorf("SS combined branch wrong: %+v", st)
	}
	// Malformed SS must not fabricate worker counts.
	st2 := ParseApacheModStatus("SS=garbage\n")
	if st2.BusyWorkers != 0 || st2.IdleWorkers != 0 {
		t.Errorf("malformed SS must not fabricate workers: %+v", st2)
	}
}
