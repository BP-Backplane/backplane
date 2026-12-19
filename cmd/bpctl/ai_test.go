package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestAIRegressionsDefaultQuery(t *testing.T) {
	var gotQuery string
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/ai/regressions" {
			t.Errorf("path=%q", r.URL.Path)
		}
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"window":"1h","baseline":"previous","generated_unix":1,"findings":[]}`))
	})
	code, out, _ := runBpctl(t, srv, "--json ai regressions")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(gotQuery, "window=1h") || !strings.Contains(gotQuery, "baseline=previous") {
		t.Errorf("query=%q", gotQuery)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("doc=%q err=%v", out, err)
	}
}

func TestAIRegressionsInsufficientDataIsSuccess(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"window":"1h","baseline":"previous","generated_unix":1,"insufficient_data":true,"message":"样本不足","findings":[]}`))
	})
	code, out, _ := runBpctl(t, srv, "--json ai regressions")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc["insufficient_data"] != true {
		t.Fatalf("doc=%q err=%v", out, err)
	}
}

func TestAIRegressionsFailOn(t *testing.T) {
	cases := []struct {
		findings string
		failOn   string
		want     int
	}{
		{`[{"severity":"info","service_id":"s"}]`, "", 0},
		{`[{"severity":"info","service_id":"s"}]`, "--fail-on warn", 0},
		{`[{"severity":"warn","service_id":"s"}]`, "--fail-on warn", 3},
		{`[{"severity":"critical","service_id":"s"}]`, "--fail-on warn", 3},
		{`[{"severity":"warn","service_id":"s"}]`, "--fail-on critical", 0},
		{`[{"severity":"warn","service_id":"s"},{"severity":"critical","service_id":"s2"}]`, "--fail-on critical", 3},
	}
	for _, tc := range cases {
		name := tc.findings + tc.failOn
		t.Run(name, func(t *testing.T) {
			_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"window":"1h","baseline":"previous","generated_unix":1,"findings":` + tc.findings + `}`))
			})
			args := "--json ai regressions"
			if tc.failOn != "" {
				args += " " + tc.failOn
			}
			code, _, _ := runBpctl(t, srv, args)
			if code != tc.want {
				t.Fatalf("exit=%d want %d", code, tc.want)
			}
		})
	}
}

func TestAIRegressionsInvalidArgs(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("server must not be hit")
	})
	for _, args := range []string{
		"--json ai regressions --window 2h",
		"--json ai regressions --baseline rolling7d",
		"--json ai regressions --fail-on error",
		"--json ai regressions extra-pos",
	} {
		code, _, _ := runBpctl(t, srv, args)
		if code != 2 {
			t.Errorf("%s: exit=%d want 2", args, code)
		}
	}
}

func TestAIHistoryQueryAndStepEcho(t *testing.T) {
	var gotQuery string
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/ai/history" {
			t.Errorf("path=%q", r.URL.Path)
		}
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"range":"24h","step_sec":300,"generated_unix":1,"points":[{"timestamp_unix":2}]}`))
	})
	code, out, errOut := runBpctl(t, srv, "--json ai history --range 24h --step 300")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(gotQuery, "range=24h") || !strings.Contains(gotQuery, "step=300") {
		t.Errorf("query=%q", gotQuery)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc["step_sec"].(float64) != 300 {
		t.Fatalf("doc=%q err=%v", out, err)
	}
	_ = errOut
}

func TestAIHistory30dAllowed(t *testing.T) {
	var gotQuery string
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"range":"30d","step_sec":1286,"generated_unix":1,"points":[]}`))
	})
	code, _, _ := runBpctl(t, srv, "--json ai history --range 30d")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(gotQuery, "range=30d") {
		t.Errorf("query=%q", gotQuery)
	}
}

func TestAIHistoryInvalidArgs(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("server must not be hit")
	})
	for _, args := range []string{
		"--json ai history --range 90d",
		"--json ai history --step 0.5",
		"--json ai history --range 1h extra",
	} {
		code, _, _ := runBpctl(t, srv, args)
		if code != 2 {
			t.Errorf("%s: exit=%d want 2", args, code)
		}
	}
}

func TestAIHistoryServerError(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"bad range"}`))
	})
	code, _, _ := runBpctl(t, srv, "--json ai history --range 1h")
	if code != 1 {
		t.Fatalf("exit=%d", code)
	}
}
