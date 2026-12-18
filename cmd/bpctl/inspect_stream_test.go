package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuf is a concurrency-safe io.Writer for observing streaming stdout.
type syncBuf struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestInspectStreamTrueEmission verifies --stream emits each validated node
// result immediately as it arrives, before the HTTP stream completes.
func TestInspectStreamTrueEmission(t *testing.T) {
	firstWritten := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		flusher := w.(http.Flusher)
		_, _ = fmt.Fprint(w, `{"total":2}`+"\n")
		flusher.Flush()
		_, _ = fmt.Fprint(w, `{"node_id":"n1","name":"a","status":"success","severity":"ok"}`+"\n")
		flusher.Flush()
		once.Do(func() { close(firstWritten) })
		<-release
		_, _ = fmt.Fprint(w, `{"node_id":"n2","name":"b","status":"success","severity":"ok"}`+"\n")
		flusher.Flush()
	})
	out := &syncBuf{}
	var errBuf strings.Builder
	done := make(chan int, 1)
	go func() {
		done <- run([]string{"--url=" + url, "inspect", "--group", "edge", "--stream"}, out, &errBuf)
	}()
	<-firstWritten
	// n1 must already be on stdout while the server is still blocked.
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(out.String(), `"n1"`) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(out.String(), `"n1"`) {
		t.Fatalf("n1 not streamed before stream end: %q", out.String())
	}
	close(release)
	code := <-done
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"n2"`) {
		t.Fatalf("n2 missing after release: %q", out.String())
	}
}

// TestInspectEmptyStreamRejected verifies an empty body exits non-zero.
func TestInspectEmptyStreamRejected(t *testing.T) {
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
	})
	code, out, errBuf := runBpctl(t, url, `inspect --group edge`)
	if code == 0 {
		t.Errorf("empty stream exit=%d want non-zero", code)
	}
	if out != "" {
		t.Errorf("stdout not empty: %q", out)
	}
	if !strings.Contains(errBuf, "巡检流为空") {
		t.Errorf("stderr missing empty-stream hint: %q", errBuf)
	}
}

// TestInspectEnvelopeValidation verifies total envelope contract enforcement.
func TestInspectEnvelopeValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
		hint string
	}{
		{"missing total", `{"node_id":"n1","name":"a","status":"success","severity":"ok"}`, "total"},
		{"null total", `{"total":null}`, "total"},
		{"negative total", `{"total":-1}`, "负数"},
		{"non-integer total", `{"total":"2"}`, "total"},
		{"malformed envelope", `not json`, "格式无效"},
		{"envelope only, no results", `{"total":1}`, "不完整"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = fmt.Fprint(w, tc.body)
			})
			code, _, errBuf := runBpctl(t, url, `inspect --group edge`)
			if code == 0 {
				t.Errorf("exit=0 want non-zero")
			}
			if !strings.Contains(errBuf, tc.hint) {
				t.Errorf("stderr %q missing hint %q", errBuf, tc.hint)
			}
		})
	}
}

// TestInspectExitCodePrecedence pins the deterministic 0-4 exit code ladder.
func TestInspectExitCodePrecedence(t *testing.T) {
	ndjsonOK := `{"total":2}
{"node_id":"n1","name":"a","status":"success","severity":"ok","message":"ok"}
{"node_id":"n2","name":"b","status":"success","severity":"ok","message":"ok"}`
	ndjsonFailed := `{"total":2}
{"node_id":"n1","name":"a","status":"success","severity":"ok","message":"ok"}
{"node_id":"n2","name":"b","status":"failed","severity":"error","message":"boom"}`
	ndjsonOffline := `{"total":2}
{"node_id":"n1","name":"a","status":"success","severity":"ok","message":"ok"}
{"node_id":"n2","name":"b","status":"offline","severity":"offline","message":"off"}`
	ndjsonWarning := `{"total":1}
{"node_id":"n1","name":"a","status":"success","severity":"warning","message":"w"}`

	cases := []struct {
		name string
		body string
		args string
		want int
	}{
		{"all ok", ndjsonOK, `inspect --group edge`, 0},
		{"failed node default", ndjsonFailed, `inspect --group edge`, 1},
		{"failed node allow-partial", ndjsonFailed, `inspect --group edge --allow-partial`, 0},
		{"offline node default", ndjsonOffline, `inspect --group edge`, 1},
		{"offline strict", ndjsonOffline, `inspect --group edge --strict`, 4},
		{"offline beats fail-on", ndjsonOffline, `inspect --group edge --strict --fail-on warning`, 4},
		{"fail-on warning", ndjsonWarning, `inspect --group edge --fail-on warning`, 3},
		{"fail-on error on failed node", ndjsonFailed, `inspect --group edge --fail-on error`, 3},
		{"truncated", `{"total":2}` + "\n" + `{"node_id":"n1","name":"a","status":"success","severity":"ok"}`, `inspect --group edge`, 1},
		{"truncated strict", `{"total":2}` + "\n" + `{"node_id":"n1","name":"a","status":"success","severity":"ok"}`, `inspect --group edge --strict`, 4},
		{"duplicate node", ndjsonOK + "\n" + `{"node_id":"n1","name":"a","status":"success","severity":"ok"}`, `inspect --group edge`, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = fmt.Fprint(w, tc.body)
			})
			code, _, _ := runBpctl(t, url, tc.args)
			if code != tc.want {
				t.Errorf("exit=%d want %d", code, tc.want)
			}
		})
	}
}

// TestInspectJSONFindingsSurvivePolicyExit verifies --json keeps machine-readable
// findings on stdout even when --fail-on triggers exit 3.
func TestInspectJSONFindingsSurvivePolicyExit(t *testing.T) {
	ndjson := `{"total":1}
{"node_id":"n1","name":"a","status":"success","severity":"warning","message":"w","findings":[{"check":"services","severity":"warning","summary":"docker paused"}]}`
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprint(w, ndjson)
	})
	code, out, _ := runBpctl(t, url, `--json inspect --group edge --fail-on warning`)
	if code != 3 {
		t.Fatalf("exit=%d want 3", code)
	}
	var doc struct {
		Total   int `json:"total"`
		Results []struct {
			NodeID   string `json:"node_id"`
			Findings []struct {
				Check   string `json:"check"`
				Summary string `json:"summary"`
			} `json:"findings"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stdout not valid JSON: %v: %s", err, out)
	}
	if doc.Total != 1 || len(doc.Results) != 1 || len(doc.Results[0].Findings) != 1 {
		t.Fatalf("doc=%+v", doc)
	}
	if doc.Results[0].Findings[0].Summary != "docker paused" {
		t.Errorf("finding lost: %+v", doc.Results[0].Findings[0])
	}
}

// TestInspectHealthCoveragePassthrough verifies the server-provided health
// coverage array survives into --json output and human table output.
func TestInspectHealthCoveragePassthrough(t *testing.T) {
	ndjson := `{"total":1}
{"node_id":"n1","name":"a","status":"success","severity":"warning","message":"m","health":[{"category":"raid","state":"degraded","detail":"/dev/md0 clean, degraded"},{"category":"pressure","state":"unavailable","detail":"无性能快照缓存"}]}`
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprint(w, ndjson)
	})
	code, out, _ := runBpctl(t, url, `--json inspect --group edge --check raid,pressure --allow-partial`)
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	var doc struct {
		Results []struct {
			Health []struct {
				Category string `json:"category"`
				State    string `json:"state"`
				Detail   string `json:"detail"`
			} `json:"health"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("decode: %v: %s", err, out)
	}
	if len(doc.Results) != 1 || len(doc.Results[0].Health) != 2 {
		t.Fatalf("doc=%+v", doc)
	}
	if doc.Results[0].Health[0].Category != "raid" || doc.Results[0].Health[0].State != "degraded" {
		t.Errorf("raid coverage=%+v", doc.Results[0].Health[0])
	}
	if doc.Results[0].Health[1].State != "unavailable" {
		t.Errorf("pressure coverage=%+v", doc.Results[0].Health[1])
	}

	code, out, _ = runBpctl(t, url, `inspect --group edge --check raid,pressure --allow-partial`)
	if code != 0 {
		t.Fatalf("human exit=%d", code)
	}
	if !strings.Contains(out, "health: raid degraded") || !strings.Contains(out, "health: pressure unavailable") {
		t.Errorf("human table missing health rows: %q", out)
	}
}

// TestCmdRunParamsJSONTrailingGarbage rejects trailing content after the object.
func TestCmdRunParamsJSONTrailingGarbage(t *testing.T) {
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("should not send request")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true}`)
	})
	for _, bad := range []string{`{"a":1}garbage`, `{"a":1}{"b":2}`, `{"a":1}123`} {
		code, _, errBuf := runBpctl(t, url, `cmd run n1 dmesg_errors --params-json=`+bad)
		if code != 2 {
			t.Errorf("%q: exit=%d want 2", bad, code)
		}
		if !strings.Contains(errBuf, "--params-json") {
			t.Errorf("%q: stderr missing hint: %q", bad, errBuf)
		}
	}
}

// TestCmdRunUnknownFlagAndExtraArgs rejects unknown flags and extra positionals.
func TestCmdRunUnknownFlagAndExtraArgs(t *testing.T) {
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true,"output":"done"}`)
	})
	code, _, errBuf := runBpctl(t, url, `cmd run n1 dmesg_errors --bogus`)
	if code != 2 || !strings.Contains(errBuf, "未知 flag") {
		t.Errorf("unknown flag: exit=%d stderr=%q", code, errBuf)
	}
	code, _, errBuf = runBpctl(t, url, `cmd run n1 dmesg_errors extra`)
	if code != 2 || !strings.Contains(errBuf, "多余参数") {
		t.Errorf("extra positional: exit=%d stderr=%q", code, errBuf)
	}
}
