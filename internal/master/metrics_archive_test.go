package master

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestMetricsArchiveLoadsAndCompactsExistingMinutes(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().Truncate(15 * time.Minute).Unix()
	old := now - 2*86400
	input := map[string][]HostMetricSample{"node": {
		{TS: now - 8*86400}, {TS: old, CPUPct: 20}, {TS: old + 60, CPUPct: 40},
		{TS: now - 3600, CPUPct: 50}, {TS: now - 3540, CPUPct: 60},
	}}
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "metrics_history.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := store.GetNodeMetricsHistory("node", 0)
	if len(got) != 3 || got[0].TS != old || got[0].CPUPct != 30 || got[1].CPUPct != 50 || got[2].CPUPct != 60 {
		t.Fatalf("unexpected history %+v", got)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.GetNodeMetricsHistory("node", old); len(got) != 2 {
		t.Fatalf("unexpected incremental history %+v", got)
	}
}

func TestPrometheusMetricsBearerAndLiveTelemetry(t *testing.T) {
	store, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveNode(&NodeRecord{ID: "node", Status: graph.StatusOnline}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateHeartbeat("node", protocol.HeartbeatPayload{TimestampUnix: time.Now().Unix(), CPUUsagePct: 25}); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(Config{MetricsToken: "metrics-secret"}, store, nil, nil)
	defer func() { _ = srv.Close() }()
	request := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		srv.Handler().ServeHTTP(res, req)
		return res
	}
	if res := request("wrong"); res.Code != http.StatusUnauthorized || bytes.Contains(res.Body.Bytes(), []byte("backplane_node_")) {
		t.Fatalf("unauthorized scrape: %d %s", res.Code, res.Body)
	}
	if res := request("metrics-secret"); res.Code != http.StatusOK || !strings.Contains(res.Header().Get("Content-Type"), "version=0.0.4") ||
		!strings.Contains(res.Body.String(), "backplane_node_cpu_usage_ratio{node_id=\"node\"} 0.25\n") {
		t.Fatalf("unexpected scrape: %d %s", res.Code, res.Body)
	}
	if err := store.SetNodeStatus("node", graph.StatusOffline); err != nil {
		t.Fatal(err)
	}
	if body := request("metrics-secret").Body.String(); !strings.Contains(body, "backplane_node_up{node_id=\"node\"} 0\n") || strings.Contains(body, "backplane_node_cpu_usage_ratio{") {
		t.Fatalf("unexpected offline scrape %s", body)
	}
}
