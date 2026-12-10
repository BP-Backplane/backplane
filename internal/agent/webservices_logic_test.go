package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestWebSvcTargetDisplayName(t *testing.T) {
	for _, tc := range []struct {
		name string
		tgt  webSvcTarget
		want string
	}{
		{name: "name wins", tgt: webSvcTarget{Kind: "nginx", Name: "www", ID: "id-1"}, want: "www"},
		{name: "id fallback", tgt: webSvcTarget{Kind: "nginx", ID: "id-1"}, want: "id-1"},
		{name: "kind fallback", tgt: webSvcTarget{Kind: "nginx"}, want: "nginx"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.tgt.displayName(); got != tc.want {
				t.Errorf("displayName = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAppendReason(t *testing.T) {
	m := &protocol.WebSvcMetric{}
	appendReason(m, "connect refused")
	if m.UnavailableReason != "connect refused" {
		t.Fatalf("reason = %q", m.UnavailableReason)
	}
	// Duplicate reasons are not appended twice.
	appendReason(m, "connect refused")
	if m.UnavailableReason != "connect refused" {
		t.Errorf("reason after duplicate = %q", m.UnavailableReason)
	}
	appendReason(m, "parse failed")
	if m.UnavailableReason != "connect refused;parse failed" {
		t.Errorf("reason after append = %q", m.UnavailableReason)
	}
}

func TestMarkUnavailable(t *testing.T) {
	// No process base: down / unavailable.
	m := markUnavailable(&protocol.WebSvcMetric{}, "probe failed", webSvcProcessBaseResult{OpenFds: -1, ActiveConns: -1})
	if m.Status != "down" || m.StatusSource != "unavailable" || m.UnavailableReason != "probe failed" {
		t.Fatalf("metric = %+v, want down/unavailable", m)
	}

	// Process base present: partial / process_probe with base fields applied.
	base := webSvcProcessBaseResult{Available: true, WorkerCount: 4, RSSBytes: 1024, Threads: 8, OpenFds: 16, ActiveConns: 2}
	m = markUnavailable(&protocol.WebSvcMetric{}, "probe failed", base)
	if m.Status != "partial" || m.StatusSource != "process_probe" {
		t.Fatalf("metric = %+v, want partial/process_probe", m)
	}
	if m.WorkerCount != 4 || m.RSSBytes != 1024 || m.Threads != 8 || m.OpenFds != 16 || m.ActiveConns != 2 {
		t.Errorf("base fields not applied: %+v", m)
	}

	// Negative fd counters are skipped by applyBaseToMetric.
	m = markUnavailable(&protocol.WebSvcMetric{OpenFds: 3, ActiveConns: 4}, "x", webSvcProcessBaseResult{Available: true, OpenFds: -1, ActiveConns: -1})
	if m.OpenFds != 3 || m.ActiveConns != 4 {
		t.Errorf("negative base counters overwrote metric: %+v", m)
	}
}

func TestApplyPHPFPM(t *testing.T) {
	st := phpFPMStatus{
		AcceptedConn:       1000,
		ListenQueue:        2,
		ListenQueueLen:     512,
		IdleProcesses:      3,
		IdleProcessMax:     10,
		ActiveProcesses:    4,
		MaxActiveProcesses: 20,
		TotalProcessesFork: 77,
		SlowRequests:       6,
		Found:              true,
	}
	m := applyPHPFPM(&protocol.WebSvcMetric{}, st)
	if m.Status != "healthy" || m.StatusSource != "php_fpm_status" {
		t.Errorf("status/source = %s/%s", m.Status, m.StatusSource)
	}
	if m.UnavailableReason != "" {
		t.Errorf("unavailable reason cleared: %q", m.UnavailableReason)
	}
	if m.RequestsTotal != 1000 || m.ListenQueue != 2 || m.WorkerCount != 7 || m.SlowQueries != 6 {
		t.Errorf("metric fields wrong: %+v", m)
	}
	if m.RawDetails["accepted_conn"] != "1000" || m.RawDetails["idle_processes"] != "3" || m.RawDetails["total_forked"] != "77" {
		t.Errorf("raw details wrong: %+v", m.RawDetails)
	}
}

func TestApplyMySQLDerived(t *testing.T) {
	ext := mysqlStatus{InnodbReadRequests: 100, InnodbReads: 10, ThreadsConnected: 5}
	m := applyMySQLDerived(&protocol.WebSvcMetric{MaxConnections: 10}, ext)
	if m.BufferPoolHitPct != 90 {
		t.Errorf("BufferPoolHitPct = %v, want 90", m.BufferPoolHitPct)
	}
	if m.ConnectionUsagePct != 50 {
		t.Errorf("ConnectionUsagePct = %v, want 50", m.ConnectionUsagePct)
	}

	// Missing counters leave derived fields untouched.
	m2 := applyMySQLDerived(&protocol.WebSvcMetric{}, mysqlStatus{})
	if m2.BufferPoolHitPct != 0 || m2.ConnectionUsagePct != 0 {
		t.Errorf("derived fields should stay zero: %+v", m2)
	}

	// MaxConnections unknown => no connection usage percentage.
	m3 := applyMySQLDerived(&protocol.WebSvcMetric{}, mysqlStatus{InnodbReadRequests: 5, InnodbReads: 5, ThreadsConnected: 1})
	if m3.BufferPoolHitPct != 0 {
		t.Errorf("hit pct should stay zero when reads==requests: %v", m3.BufferPoolHitPct)
	}
	if m3.ConnectionUsagePct != 0 {
		t.Errorf("connection usage should stay zero without max_connections: %v", m3.ConnectionUsagePct)
	}
}

func TestWebSvcDefaultEndpoints(t *testing.T) {
	eps := webSvcDefaultEndpoints(protocol.WebSvcKindNginx)
	want := []string{"http://127.0.0.1/nginx_status", "http://127.0.0.1/stub_status"}
	if len(eps) != len(want) {
		t.Fatalf("endpoints = %v, want %v", eps, want)
	}
	for i := range want {
		if eps[i] != want[i] {
			t.Errorf("endpoint[%d] = %q, want %q", i, eps[i], want[i])
		}
	}
	if got := webSvcDefaultEndpoints("unknown-kind"); len(got) != 0 {
		t.Errorf("unknown kind endpoints = %v, want none", got)
	}
}

func TestWebSvcKindRank(t *testing.T) {
	kinds := webSvcKnownKinds()
	if len(kinds) == 0 {
		t.Fatal("no known kinds")
	}
	for i, k := range kinds {
		if got := webSvcKindRank(k); got != i {
			t.Errorf("kindRank(%q) = %d, want %d", k, got, i)
		}
	}
	if got := webSvcKindRank("totally-unknown"); got != len(kinds) {
		t.Errorf("kindRank(unknown) = %d, want %d", got, len(kinds))
	}
}

func TestWebSvcNameFromCmdline(t *testing.T) {
	for _, tc := range []struct {
		kind, comm, cmdline, want string
	}{
		{kind: protocol.WebSvcKindTomcat, comm: "java", cmdline: "java ...", want: "tomcat"},
		{kind: protocol.WebSvcKindNginx, comm: "nginx", cmdline: "nginx: master", want: "nginx"},
		{kind: protocol.WebSvcKindMySQL, comm: "", cmdline: "", want: protocol.WebSvcKindMySQL},
	} {
		if got := webSvcNameFromCmdline(tc.kind, tc.comm, tc.cmdline); got != tc.want {
			t.Errorf("nameFromCmdline(%q,%q,%q) = %q, want %q", tc.kind, tc.comm, tc.cmdline, got, tc.want)
		}
	}
}

func TestWebSvcPortsOwnedBy(t *testing.T) {
	owners := map[string]webSvcSocketOwner{
		"a": {inode: "a", pid: 42, port: 8080},
		"b": {inode: "b", pid: 42, port: 80},
		"c": {inode: "c", pid: 7, port: 3306},
	}
	got := webSvcPortsOwnedBy(owners, 42)
	if len(got) != 2 || got[0] != 80 || got[1] != 8080 {
		t.Errorf("ports for pid 42 = %v, want [80 8080]", got)
	}
	if got := webSvcPortsOwnedBy(owners, 999); len(got) != 0 {
		t.Errorf("ports for unknown pid = %v, want none", got)
	}
	if got := webSvcPortsOwnedBy(nil, 42); len(got) != 0 {
		t.Errorf("ports for nil owners = %v, want none", got)
	}
}

func phpStr(s string) string {
	return fmt.Sprintf("s:%d:%q;", len(s), s)
}

func TestWebSvcUnserializePHPString(t *testing.T) {
	for _, tc := range []struct {
		name    string
		input   string
		want    string
		wantOK  bool
		wantLen int
	}{
		{name: "valid", input: phpStr("hello"), want: "hello", wantOK: true, wantLen: len(phpStr("hello"))},
		{name: "empty", input: `s:0:"";`, want: "", wantOK: true, wantLen: 7},
		{name: "not string", input: "i:5;", wantOK: false},
		{name: "short input", input: "s:", wantOK: false},
		{name: "bad length", input: `s:xx:"5";`, wantOK: false},
		{name: "missing quote", input: `s:5:hello";`, wantOK: false},
		{name: "truncated", input: `s:10:"abc`, wantOK: false},
		{name: "wrong terminator", input: `s:5:"hello"X`, wantOK: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, n, ok := webSvcUnserializePHPString([]byte(tc.input))
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (n=%d)", ok, tc.wantOK, n)
			}
			if ok && (got != tc.want || n != tc.wantLen) {
				t.Errorf("got (%q, %d), want (%q, %d)", got, n, tc.want, tc.wantLen)
			}
		})
	}
}

func TestWebSvcParseFastCGIStatusResponseExtended(t *testing.T) {
	resp := phpStr("accepted conn") + phpStr("1234") +
		phpStr("listen queue") + phpStr("2") +
		phpStr("idle processes") + phpStr("3") +
		phpStr("active processes") + phpStr("4") +
		phpStr("slow requests") + phpStr("6") +
		phpStr("max active processes") + phpStr("20") +
		phpStr("listen queue len") + phpStr("512")

	st := webSvcParseFastCGIStatusResponse([]byte(resp))
	if !st.Found {
		t.Fatal("status not found")
	}
	if st.AcceptedConn != 1234 || st.ListenQueue != 2 || st.IdleProcesses != 3 || st.ActiveProcesses != 4 {
		t.Errorf("parsed status wrong: %+v", st)
	}
	if st.SlowRequests != 6 || st.MaxActiveProcesses != 20 || st.ListenQueueLen != 512 {
		t.Errorf("parsed extras wrong: %+v", st)
	}

	// Unknown keys do not set Found.
	if st := webSvcParseFastCGIStatusResponse([]byte(phpStr("random key") + phpStr("v"))); st.Found {
		t.Error("unknown keys should not mark status found")
	}
	// Garbage input yields zero status.
	if st := webSvcParseFastCGIStatusResponse([]byte("garbage")); st.Found {
		t.Error("garbage should not mark status found")
	}
}

func TestWebSvcFCGIRequestLayout(t *testing.T) {
	req := webSvcFCGIRequest()
	// Three 16-byte records: BEGIN_REQUEST(7B content + 1 pad), PARAMS(7B + 1 pad), END_REQUEST(5B + 3 pad).
	if len(req) != 48 {
		t.Fatalf("request length = %d, want 48", len(req))
	}
	for i := 0; i < 3; i++ {
		off := i * 16
		if req[off] != 1 {
			t.Errorf("record %d version = %d, want 1", i, req[off])
		}
		if req[off+2] != 0 || req[off+3] != 1 {
			t.Errorf("record %d request id = %d, want 1", i, uint16(req[off+2])<<8|uint16(req[off+3]))
		}
	}
	if req[1] != webSvcFCGIBeginReq {
		t.Errorf("first record type = %d, want %d", req[1], webSvcFCGIBeginReq)
	}
	if req[17] != webSvcFCGIParams {
		t.Errorf("second record type = %d, want %d", req[17], webSvcFCGIParams)
	}
	if req[33] != webSvcFCGIEndReq {
		t.Errorf("third record type = %d, want %d", req[33], webSvcFCGIEndReq)
	}
	// Content length / pad fields: (7,1), (7,1), (5,3).
	for i, want := range []struct{ clen, pad byte }{{7, 1}, {7, 1}, {5, 3}} {
		off := i*16 + 4
		if req[off] != 0 || req[off+1] != want.clen || req[off+2] != want.pad {
			t.Errorf("record %d clen/pad = %d/%d, want %d/%d", i, uint16(req[off])<<8|uint16(req[off+1]), req[off+2], want.clen, want.pad)
		}
	}
}

func TestWriteFCGIParamsLongNames(t *testing.T) {
	var buf bytes.Buffer
	longName := string(make([]byte, 200))
	for i := range longName {
		longName = longName[:i] + "n" + longName[i+1:]
	}
	longValue := string(make([]byte, 200))
	for i := range longValue {
		longValue = longValue[:i] + "v" + longValue[i+1:]
	}
	writeFCGIParams(&buf, 1, longName, longValue)
	out := buf.Bytes()
	// Standard 8-byte record header then content: 4+4-byte high-bit length encodings + name + value.
	if out[1] != webSvcFCGIParams {
		t.Fatalf("record type = %d", out[1])
	}
	contentLen := int(out[4])<<8 | int(out[5])
	if contentLen != 4+4+len(longName)+len(longValue) {
		t.Errorf("content length = %d, want %d", contentLen, 4+4+len(longName)+len(longValue))
	}
	if out[8]&0x80 == 0 {
		t.Error("long name should use 4-byte high-bit length encoding")
	}
	if out[12]&0x80 == 0 {
		t.Error("long value should use 4-byte high-bit length encoding")
	}
}

// fakeNetConn serves a fixed byte stream and implements the rest of net.Conn
// as no-ops, sufficient for webSvcFCGIReadStdout.
type fakeNetConn struct {
	r io.Reader
}

func (f *fakeNetConn) Read(p []byte) (int, error)       { return f.r.Read(p) }
func (f *fakeNetConn) Write(p []byte) (int, error)      { return len(p), nil }
func (f *fakeNetConn) Close() error                     { return nil }
func (f *fakeNetConn) LocalAddr() net.Addr              { return nil }
func (f *fakeNetConn) RemoteAddr() net.Addr             { return nil }
func (f *fakeNetConn) SetDeadline(time.Time) error      { return nil }
func (f *fakeNetConn) SetReadDeadline(time.Time) error  { return nil }
func (f *fakeNetConn) SetWriteDeadline(time.Time) error { return nil }

func TestWebSvcFCGIReadStdout(t *testing.T) {
	var buf bytes.Buffer
	writeFCGIRecord(&buf, webSvcFCGIStdout, 1, []byte("hello "))
	writeFCGIRecord(&buf, webSvcFCGIStdout, 1, []byte("world"))
	writeFCGIRecord(&buf, webSvcFCGIEndReq, 1, []byte{0, 0, 0, 0, 0})
	extra := []byte("should not be read")
	conn := &fakeNetConn{r: bytes.NewReader(append(buf.Bytes(), extra...))}
	got := webSvcFCGIReadStdout(conn, 1<<20)
	if string(got) != "hello world" {
		t.Errorf("stdout = %q, want %q", got, "hello world")
	}

	// Empty/invalid version header stops the read loop.
	if got := webSvcFCGIReadStdout(&fakeNetConn{r: bytes.NewReader([]byte{0, 0})}, 100); len(got) != 0 {
		t.Errorf("stdout on bad version = %q, want empty", got)
	}
	// Truncated record stops the read loop without panic.
	if got := webSvcFCGIReadStdout(&fakeNetConn{r: bytes.NewReader([]byte{1, 6, 0, 1, 0, 9, 9})}, 100); len(got) != 0 {
		t.Errorf("stdout on truncated record = %q, want empty", got)
	} // EOF without END_REQUEST returns accumulated bytes.
	var acc bytes.Buffer
	writeFCGIRecord(&acc, webSvcFCGIStdout, 1, []byte("partial"))
	got = webSvcFCGIReadStdout(&fakeNetConn{r: bytes.NewReader(acc.Bytes())}, 100)
	if string(got) != "partial" {
		t.Errorf("stdout on EOF = %q, want partial", got)
	}
	// maxBytes bound is checked between records; a single record is appended whole.
	acc.Reset()
	writeFCGIRecord(&acc, webSvcFCGIStdout, 1, []byte("0123456789"))
	if got := webSvcFCGIReadStdout(&fakeNetConn{r: bytes.NewReader(acc.Bytes())}, 4); string(got) != "0123456789" {
		t.Errorf("bounded stdout = %q, want 0123456789", got)
	}
}

func TestWebSvcMySQLClientErrorPath(t *testing.T) {
	// Missing mysql client binary yields a graceful unavailable metric.
	origFn := webSvcMySQLClientFn
	t.Cleanup(func() { webSvcMySQLClientFn = origFn })
	webSvcMySQLClientFn = func() (string, bool) { return "", false }

	base := webSvcProcessBaseResult{OpenFds: -1, ActiveConns: -1}
	out := webSvcProbeMySQL(context.Background(), webSvcTarget{Kind: protocol.WebSvcKindMySQL}, protocol.WebSvcMetric{Kind: protocol.WebSvcKindMySQL}, base)
	if out.Status != "down" || out.StatusSource != "unavailable" {
		t.Fatalf("metric = %+v, want down/unavailable", out)
	}
	if out.UnavailableReason != webSvcReasonClientUnavailable {
		t.Errorf("reason = %q, want %q", out.UnavailableReason, webSvcReasonClientUnavailable)
	}

	// With a process base available the metric degrades to partial instead.
	baseOK := webSvcProcessBaseResult{Available: true, WorkerCount: 2, RSSBytes: 10}
	out = webSvcProbeMySQL(context.Background(), webSvcTarget{Kind: protocol.WebSvcKindMySQL}, protocol.WebSvcMetric{}, baseOK)
	if out.Status != "partial" {
		t.Fatalf("metric = %+v, want partial", out)
	}

	// The real client lookup must never panic.
	_, _ = webSvcMySQLClient()
}
