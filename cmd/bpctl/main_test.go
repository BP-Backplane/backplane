package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// newTestServer returns an httptest server and a bpctl CLI pointed at it.
func newTestServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv, srv.URL
}

func runBpctl(t *testing.T, url, extra string) (int, string, string) {
	t.Helper()
	var out, errBuf strings.Builder
	args := []string{"--url=" + url}
	if extra != "" {
		args = append(args, strings.Split(extra, " ")...)
	}
	code := run(args, &out, &errBuf)
	return code, out.String(), errBuf.String()
}

func TestAuthHeaderBearerInjected(t *testing.T) {
	var gotAuth string
	var gotNodeID string
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotNodeID = r.Header.Get("X-Backplane-Node-ID")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"status":"ok","active_sessions":1,"online_nodes":2,"total_nodes":3}`)
	})
	code, out, _ := runBpctl(t, url, "--token supersecret health")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if gotAuth != "Bearer supersecret" {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer supersecret")
	}
	if gotNodeID != "" {
		t.Errorf("unexpected node header %q", gotNodeID)
	}
	if !strings.Contains(out, "status=ok") {
		t.Errorf("human output missing status: %q", out)
	}
}

func TestNodesList(t *testing.T) {
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/nodes" {
			t.Errorf("path=%q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"nodes":[{"id":"n1","status":"online","agent_version":"1.2.3","host":{"hostname":"srv-a"},"meta":{"group":"edge"}}],"count":1}`)
	})
	code, out, _ := runBpctl(t, url, "--json nodes list")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	var doc struct {
		Nodes []struct {
			ID       string `json:"id"`
			Hostname string `json:"hostname"`
			Status   string `json:"status"`
			Group    string `json:"group"`
			Agent    string `json:"agent_version"`
		} `json:"nodes"`
		Count int `json:"count"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid JSON: %v: %s", err, out)
	}
	if doc.Count != 1 || len(doc.Nodes) != 1 {
		t.Fatalf("doc=%+v", doc)
	}
	n := doc.Nodes[0]
	if n.ID != "n1" || n.Hostname != "srv-a" || n.Status != "online" || n.Group != "edge" || n.Agent != "1.2.3" {
		t.Errorf("node=%+v", n)
	}
}

func TestInspectNDJSONParsing(t *testing.T) {
	ndjson := `{"total":2}
{"node_id":"n1","name":"srv-a","status":"success","severity":"warning","message":"2 findings","findings":[{"check":"services","severity":"warning","summary":"docker paused","detail":""},{"check":"kernel","severity":"ok","summary":"no errors"}]}
{"node_id":"n2","name":"srv-b","status":"offline","severity":"offline","message":"节点离线"}`
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/v1/inspections" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprint(w, ndjson)
	})
	code, out, _ := runBpctl(t, url, "--json inspect --group edge --check services,kernel --allow-partial")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	var doc struct {
		Total   int `json:"total"`
		Results []struct {
			NodeID   string `json:"node_id"`
			Name     string `json:"name"`
			Status   string `json:"status"`
			Severity string `json:"severity"`
			Findings []struct {
				Check    string `json:"check"`
				Severity string `json:"severity"`
				Summary  string `json:"summary"`
			} `json:"findings"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid JSON: %v: %s", err, out)
	}
	if doc.Total != 2 || len(doc.Results) != 2 {
		t.Fatalf("doc=%+v", doc)
	}
	if doc.Results[0].NodeID != "n1" || len(doc.Results[0].Findings) != 2 {
		t.Errorf("first node=%+v", doc.Results[0])
	}
	if doc.Results[1].Status != "offline" {
		t.Errorf("second node=%+v", doc.Results[1])
	}
}

func TestCmdRun(t *testing.T) {
	var gotBody map[string]any
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/v1/nodes/n1/command" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true,"output":"SMART OK","data":{"temperature":28}}`)
	})
	code, out, _ := runBpctl(t, url, "--json cmd run n1 disk_smart --param mode=short")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if gotBody["action"] != "disk_smart" {
		t.Errorf("action=%v", gotBody["action"])
	}
	params, _ := gotBody["params"].(map[string]any)
	if params["mode"] != "short" {
		t.Errorf("params=%v", gotBody["params"])
	}
	var doc struct {
		OK     bool   `json:"ok"`
		Output string `json:"output"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid JSON: %v: %s", err, out)
	}
	if !doc.OK || doc.Output != "SMART OK" {
		t.Errorf("doc=%+v", doc)
	}
}

func TestAlertsAck(t *testing.T) {
	var gotPath string
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true,"event":{"id":"ev1","status":"acked"}}`)
	})
	code, out, _ := runBpctl(t, url, "--json alerts ack ev1")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if gotPath != "/api/v1/alerts/history/ev1/ack" {
		t.Errorf("path=%q", gotPath)
	}
	var doc struct {
		OK    bool           `json:"ok"`
		Event map[string]any `json:"event"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid JSON: %v: %s", err, out)
	}
	if !doc.OK || doc.Event["id"] != "ev1" {
		t.Errorf("doc=%+v", doc)
	}
}

func TestJSONOutputValidity(t *testing.T) {
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"status":"ok","active_sessions":0,"online_nodes":0,"total_nodes":0}`)
	})
	code, out, _ := runBpctl(t, url, "--json health")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if !json.Valid([]byte(strings.TrimRight(out, "\n"))) {
		t.Errorf("invalid JSON: %q", out)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if doc["status"] != "ok" {
		t.Errorf("doc=%+v", doc)
	}
}

func TestHTTPErrorExitsNonZero(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		msg    string
	}{
		{http.StatusUnauthorized, `{"error":"unauthorized"}`, "unauthorized"},
		{http.StatusForbidden, `{"error":"forbidden"}`, "forbidden"},
		{http.StatusInternalServerError, `{"error":"boom"}`, "boom"},
	} {
		_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.status)
			_, _ = fmt.Fprint(w, tc.body)
		})
		code, out, errBuf := runBpctl(t, url, "health")
		if code == 0 {
			t.Errorf("status %d: expected non-zero exit", tc.status)
		}
		if out != "" {
			t.Errorf("status %d: stdout not empty: %q", tc.status, out)
		}
		if !strings.Contains(errBuf, tc.msg) || !strings.Contains(errBuf, fmt.Sprintf("HTTP %d", tc.status)) {
			t.Errorf("status %d: stderr missing body: %q", tc.status, errBuf)
		}
	}
}

func TestVersionJSONBuildInfo(t *testing.T) {
	_, url := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {})
	code, out, _ := runBpctl(t, url, "--json version")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	var doc struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if doc.Name != "bpctl" {
		t.Errorf("name=%q", doc.Name)
	}
}

func TestUsageOnNoArgs(t *testing.T) {
	code := run([]string{}, os.Stdout, os.Stderr)
	if code != 2 {
		t.Fatalf("exit=%d", code)
	}
}
