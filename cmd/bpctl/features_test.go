package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestCmdRunParamsJSONTyped(t *testing.T) {
	var gotBody map[string]any
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true,"output":"done"}`)
	})
	code, out, _ := runBpctl(t, url, `--json cmd run n1 service_control --params-json {"unit":"nginx","operation":"restart","count":3}`)
	if code != 0 {
		t.Fatalf("exit=%d out=%s", code, out)
	}
	params, _ := gotBody["params"].(map[string]any)
	if params["unit"] != "nginx" {
		t.Errorf("unit=%v", params["unit"])
	}
	if params["operation"] != "restart" {
		t.Errorf("operation=%v", params["operation"])
	}
	// JSON number must stay a number, not be coerced to a string.
	if n, ok := params["count"].(float64); !ok || n != 3 {
		t.Errorf("count not preserved as number: %v (%T)", params["count"], params["count"])
	}
}

func TestCmdRunParamsJSONMalformed(t *testing.T) {
	for _, bad := range []string{`{`, `not json`, `[1,2]`, `"str"`, `123`} {
		_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("should not send request for %q", bad)
		})
		code, _, errBuf := runBpctl(t, url, `cmd run n1 dmesg_errors --params-json `+bad)
		if code != 2 {
			t.Errorf("%q: exit=%d want 2", bad, code)
		}
		if !strings.Contains(errBuf, "--params-json") {
			t.Errorf("%q: stderr missing hint: %q", bad, errBuf)
		}
	}
}

func TestCmdRunOKFalseExitsNonZero(t *testing.T) {
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":false,"error":"unit not found"}`)
	})
	code, out, errBuf := runBpctl(t, url, `--json cmd run n1 service_control --param unit=nginx --param operation=restart`)
	if code != 1 {
		t.Fatalf("exit=%d want 1", code)
	}
	if out != "" {
		t.Errorf("stdout not empty: %q", out)
	}
	if !strings.Contains(errBuf, "unit not found") {
		t.Errorf("stderr missing server error: %q", errBuf)
	}
}

func TestNodesMetricsSinceTSForwarded(t *testing.T) {
	var gotQuery string
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"node_id":"n1","history":[]}`)
	})
	code, _, _ := runBpctl(t, url, `nodes metrics n1 --since-ts 1700000000`)
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(gotQuery, "since_ts=1700000000") {
		t.Errorf("query=%q", gotQuery)
	}
}

func TestAINode(t *testing.T) {
	var gotPath string
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"node_id":"n1","services":[]}`)
	})
	code, out, _ := runBpctl(t, url, `--json ai node n1`)
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if gotPath != "/api/v1/nodes/n1/ai" {
		t.Errorf("path=%q", gotPath)
	}
	if !strings.Contains(out, "n1") {
		t.Errorf("out=%q", out)
	}
}

func TestVersionsInventoryAndDrift(t *testing.T) {
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/versions/inventory":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"observations":[
				{"node_id":"n1","node_name":"a","online":true,"kind":"bios","model":"M","version":"1.0","baseline":"1.0","key":"bios/m"},
				{"node_id":"n1","node_name":"a","online":true,"kind":"bmc","model":"M","version":"2.0","baseline":"1.0","key":"bmc/m"},
				{"node_id":"n2","node_name":"b","online":false,"kind":"gpu_driver","model":"G","version":"","baseline":"3.0","key":"gpu/g"},
				{"node_id":"n2","node_name":"b","online":true,"kind":"bios","model":"G","version":"4.0","baseline":"","key":"bios/g"}
			]}`)
		case "/api/v1/nodes":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"nodes":[{"id":"n1","meta":{"group":"edge"}},{"id":"n2","meta":{"group":"core"}}],"count":2}`)
		}
	})
	code, out, _ := runBpctl(t, url, `--json versions inventory`)
	if code != 0 {
		t.Fatalf("inventory exit=%d", code)
	}
	var inv struct {
		Count int `json:"count"`
	}
	_ = json.Unmarshal([]byte(out), &inv)
	if inv.Count != 4 {
		t.Errorf("inventory count=%d", inv.Count)
	}

	code, out, _ = runBpctl(t, url, `--json versions drift`)
	if code != 0 {
		t.Fatalf("drift exit=%d", code)
	}
	var drift struct {
		Summary struct {
			Matched      int `json:"matched"`
			Mismatched   int `json:"mismatched"`
			Unknown      int `json:"unknown"`
			Unconfigured int `json:"unconfigured"`
		} `json:"summary"`
	}
	_ = json.Unmarshal([]byte(out), &drift)
	// matched: bios/m; mismatched: bmc/m; unknown: gpu/g (empty version); unconfigured: bios/g
	if drift.Summary.Matched != 1 || drift.Summary.Mismatched != 1 || drift.Summary.Unknown != 1 || drift.Summary.Unconfigured != 1 {
		t.Errorf("drift summary=%+v", drift.Summary)
	}

	code, out, _ = runBpctl(t, url, `--json versions drift --group edge`)
	if code != 0 {
		t.Fatalf("drift group exit=%d", code)
	}
	_ = json.Unmarshal([]byte(out), &drift)
	// edge only has n1: matched bios/m, mismatched bmc/m
	if drift.Summary.Matched != 1 || drift.Summary.Mismatched != 1 || drift.Summary.Unknown != 0 || drift.Summary.Unconfigured != 0 {
		t.Errorf("drift edge summary=%+v", drift.Summary)
	}
}

func TestAlertsRules(t *testing.T) {
	var gotPath string
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"rules":[{"id":"r1","name":"cpu"}]}`)
	})
	code, out, _ := runBpctl(t, url, `--json alerts rules`)
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if gotPath != "/api/v1/alerts/rules" {
		t.Errorf("path=%q", gotPath)
	}
	if !strings.Contains(out, "cpu") {
		t.Errorf("out=%q", out)
	}
}

func TestInspectFailOnAndStrict(t *testing.T) {
	ndjson := `{"total":2}
{"node_id":"n1","name":"a","status":"success","severity":"warning","message":"w"}
{"node_id":"n2","name":"b","status":"offline","severity":"offline","message":"off"}`
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprint(w, ndjson)
	})
	// 无 --allow-partial 时离线节点恒为阶段 1（即使 --fail-on 命中 n1 warning）：
	// 阶段 1 严格先于阶段 3/4。
	code, _, _ := runBpctl(t, url, `inspect --group edge --fail-on warning`)
	if code != 1 {
		t.Errorf("fail-on warning exit=%d want 1", code)
	}
	// --allow-partial 放行阶段 1 后，--fail-on warning 命中 n1 → 退出 3。
	code, _, _ = runBpctl(t, url, `inspect --group edge --fail-on warning --allow-partial`)
	if code != 3 {
		t.Errorf("fail-on warning allow-partial exit=%d want 3", code)
	}
	// --fail-on critical + --allow-partial：无节点命中 critical 阈值 → 0。
	code, _, _ = runBpctl(t, url, `inspect --group edge --fail-on critical --allow-partial`)
	if code != 0 {
		t.Errorf("fail-on critical allow-partial exit=%d want 0", code)
	}
	// --strict + --allow-partial + 离线节点 → 阶段 4。
	code, _, _ = runBpctl(t, url, `inspect --group edge --strict --allow-partial`)
	if code != 4 {
		t.Errorf("strict allow-partial exit=%d want 4", code)
	}
	// 无 --allow-partial 时 --strict + 离线节点恒为阶段 1。
	code, _, _ = runBpctl(t, url, `inspect --group edge --strict`)
	if code != 1 {
		t.Errorf("strict exit=%d want 1", code)
	}
	// invalid fail-on → exit 2.
	code, _, _ = runBpctl(t, url, `inspect --group edge --fail-on bogus`)
	if code != 2 {
		t.Errorf("invalid fail-on exit=%d want 2", code)
	}
}

func TestInspectTruncatedStream(t *testing.T) {
	// total says 3 but only one result arrives.
	ndjson := `{"total":3}
{"node_id":"n1","name":"a","status":"success","severity":"ok","message":"ok"}`
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprint(w, ndjson)
	})
	code, _, _ := runBpctl(t, url, `inspect --group edge`)
	if code != 1 {
		t.Errorf("truncated exit=%d want 1", code)
	}
	// 截断流恒为阶段 1（即使 --strict，零例外）。
	code, _, _ = runBpctl(t, url, `inspect --group edge --strict`)
	if code != 1 {
		t.Errorf("truncated strict exit=%d want 1", code)
	}
}

func TestInspectDuplicateNode(t *testing.T) {
	ndjson := `{"total":2}
{"node_id":"n1","name":"a","status":"success","severity":"ok","message":"ok"}
{"node_id":"n1","name":"a","status":"success","severity":"ok","message":"ok"}`
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprint(w, ndjson)
	})
	code, _, _ := runBpctl(t, url, `inspect --group edge`)
	if code != 1 {
		t.Errorf("duplicate exit=%d want 1", code)
	}
}

func TestCmdSchemaFallbackLabel(t *testing.T) {
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	code, out, _ := runBpctl(t, url, `--json cmd schema`)
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	var doc struct {
		Fallback bool     `json:"fallback"`
		Actions  []string `json:"actions"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("decode: %v: %s", err, out)
	}
	if !doc.Fallback {
		t.Errorf("fallback not labeled: %+v", doc)
	}
	if len(doc.Actions) == 0 {
		t.Errorf("no actions in fallback")
	}
}

func TestInspectEmptyCheckForwarded(t *testing.T) {
	var gotBody map[string]any
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprint(w, "{\"total\":1}\n{\"node_id\":\"n1\",\"name\":\"a\",\"status\":\"success\",\"severity\":\"ok\",\"message\":\"ok\"}\n")
	})
	code, _, _ := runBpctl(t, url, `inspect --group edge --check=`)
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	checks, ok := gotBody["checks"].([]any)
	if !ok || len(checks) != 0 {
		t.Errorf("expected empty checks array forwarded, got %v", gotBody["checks"])
	}
}
