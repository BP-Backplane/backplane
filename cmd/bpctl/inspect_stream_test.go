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

// TestInspectExitCodePrecedence pins the deterministic 2→1→4→3→0 exit code
// ladder against the published contract (inspect.go 顶部注释与 SKILL.md)，
// 阶段 1 严格先于阶段 4（零例外）：
// 2 参数错误；1 传输/契约失败（截断流恒为 1，即使 --strict；无 --allow-partial
// 时的节点执行失败/离线节点恒为 1，即使 --strict）；
// 4 --strict 下离线/不可用节点（仅当 --allow-partial 放行阶段 1 后）；
// 3 --fail-on 严重度命中；0 干净。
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
	ndjsonCritical := `{"total":1}
{"node_id":"n1","name":"a","status":"success","severity":"critical","message":"c"}`
	truncated := `{"total":2}` + "\n" + `{"node_id":"n1","name":"a","status":"success","severity":"ok"}`
	dupOK := ndjsonOK + "\n" + `{"node_id":"n1","name":"a","status":"success","severity":"ok"}`

	cases := []struct {
		name  string
		body  string
		args  string
		want  int
		hints []string // 退出码 1/3/4 时 stderr 应包含的提示子串
	}{
		// --- 0：全部干净 ---
		{"all ok", ndjsonOK, `inspect --group edge`, 0, nil},
		{"all ok strict", ndjsonOK, `inspect --group edge --strict`, 0, nil},
		{"all ok stream", ndjsonOK, `inspect --group edge --stream`, 0, nil},
		// --- 2：参数错误 ---
		{"missing group", ndjsonOK, `inspect`, 2, []string{"--group"}},
		{"unknown check", ndjsonOK, `inspect --group edge --check bogus`, 2, []string{"巡检项"}},
		{"bad fail-on", ndjsonOK, `inspect --group edge --fail-on loud`, 2, []string{"--fail-on"}},
		{"unknown flag", ndjsonOK, `inspect --group edge --nope`, 2, nil},
		// --- 1：无 --allow-partial 时的节点执行失败/离线（严格压过 4/3，零例外）---
		{"failed node default", ndjsonFailed, `inspect --group edge`, 1, []string{"执行失败"}},
		{"failed node beats fail-on", ndjsonFailed, `inspect --group edge --fail-on error`, 1, []string{"执行失败"}},
		{"failed node beats strict", ndjsonFailed, `inspect --group edge --strict --fail-on error`, 1, []string{"执行失败"}},
		{"failed node allow-partial falls through to fail-on", ndjsonFailed, `inspect --group edge --allow-partial --fail-on error`, 3, []string{"--fail-on"}},
		{"offline node default", ndjsonOffline, `inspect --group edge`, 1, []string{"离线"}},
		{"offline node beats fail-on", ndjsonOffline, `inspect --group edge --fail-on warning`, 1, []string{"离线"}},
		{"offline node beats strict", ndjsonOffline, `inspect --group edge --strict`, 1, []string{"离线"}},
		{"offline node beats strict and fail-on", ndjsonOffline, `inspect --group edge --strict --fail-on warning`, 1, []string{"离线"}},
		// --- 4：--allow-partial 放行阶段 1 后，--strict 下离线/不可用节点 ---
		{"offline strict allow-partial", ndjsonOffline, `inspect --group edge --strict --allow-partial`, 4, []string{"--strict"}},
		{"offline strict allow-partial beats fail-on", ndjsonOffline, `inspect --group edge --strict --allow-partial --fail-on warning`, 4, []string{"--strict"}},
		// --- 1：截断流恒为阶段 1（即使 --strict，零例外）---
		{"truncated default incomplete", truncated, `inspect --group edge`, 1, []string{"不完整"}},
		{"truncated strict incomplete", truncated, `inspect --group edge --strict`, 1, []string{"不完整"}},
		{"envelope only strict incomplete", `{"total":1}`, `inspect --group edge --strict`, 1, []string{"不完整"}},
		// --- 3：--fail-on 严重度策略命中 ---
		{"fail-on warning", ndjsonWarning, `inspect --group edge --fail-on warning`, 3, []string{"--fail-on"}},
		{"fail-on critical", ndjsonCritical, `inspect --group edge --fail-on critical`, 3, []string{"--fail-on"}},
		{"fail-on warning not hit by critical threshold", ndjsonWarning, `inspect --group edge --fail-on critical`, 0, nil},
		// --- 1：传输/契约失败 ---
		{"empty stream", "", `inspect --group edge`, 1, []string{"巡检流为空"}},
		{"duplicate node", dupOK, `inspect --group edge`, 1, []string{"重复"}},
		{"malformed result line", ndjsonOK + "\n" + `not json`, `inspect --group edge`, 1, []string{"格式无效"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = fmt.Fprint(w, tc.body)
			})
			code, _, errBuf := runBpctl(t, url, tc.args)
			if code != tc.want {
				t.Errorf("exit=%d want %d (stderr=%q)", code, tc.want, errBuf)
			}
			for _, h := range tc.hints {
				if !strings.Contains(errBuf, h) {
					t.Errorf("exit=%d stderr=%q missing hint %q", code, errBuf, h)
				}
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

// TestCmdRunParamsJSONTrailingGarbage rejects trailing content after the object,
// including trailing closing delimiters that dec.More() alone would miss.
func TestCmdRunParamsJSONTrailingGarbage(t *testing.T) {
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("should not send request")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true}`)
	})
	for _, bad := range []string{
		`{"a":1}garbage`, `{"a":1}{"b":2}`, `{"a":1}123`,
		`{"a":1}}`, `{"a":1}]`, `{"a":1}[`, `{"a":1}]}`, `{"a":1}\n\n{"b":2}`,
	} {
		code, _, errBuf := runBpctl(t, url, `cmd run n1 dmesg_errors --params-json=`+bad)
		if code != 2 {
			t.Errorf("%q: exit=%d want 2", bad, code)
		}
		if !strings.Contains(errBuf, "--params-json") {
			t.Errorf("%q: stderr missing hint: %q", bad, errBuf)
		}
	}
}

// TestCmdRunParamsJSONEmptyAndMissingFlag verifies empty --params-json values
// are rejected with exit 2 (both space-separated and = forms), while omitting
// the flag entirely is valid.
func TestCmdRunParamsJSONEmptyAndMissingFlag(t *testing.T) {
	var sent bool
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		sent = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true,"output":"done"}`)
	})
	for _, bad := range []string{
		`cmd run n1 dmesg_errors --params-json=`,
		`cmd run n1 dmesg_errors --params-json " "`,
	} {
		sent = false
		code, _, errBuf := runBpctl(t, url, bad)
		if code != 2 {
			t.Errorf("%q: exit=%d want 2", bad, code)
		}
		if sent {
			t.Errorf("%q: request sent despite invalid --params-json", bad)
		}
		if !strings.Contains(errBuf, "--params-json") {
			t.Errorf("%q: stderr missing hint: %q", bad, errBuf)
		}
	}
	// Omitting --params-json entirely is valid.
	sent = false
	code, _, errBuf := runBpctl(t, url, `cmd run n1 dmesg_errors`)
	if code != 0 || !sent {
		t.Errorf("no-flag: exit=%d sent=%v stderr=%q", code, sent, errBuf)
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
