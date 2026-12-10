package master

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestVersionInventoryAndPersistentModelBaseline(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	record := &NodeRecord{ID: "node", Status: graph.StatusOnline, Host: protocol.HostSummary{
		Hostname: "compute-1", DMI: protocol.DMIInfo{SysVendor: "Acme", ProductName: "Server X", BIOSVersion: "1.2"},
	}}
	if err := store.SaveNode(record); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateHeartbeat("node", protocol.HeartbeatPayload{AgentVersion: "v2.4.1"}); err != nil {
		t.Fatal(err)
	}
	updated, ok := store.GetNode("node")
	if !ok || updated.AgentVersion != "v2.4.1" {
		t.Fatalf("heartbeat agent version not persisted: %+v", updated)
	}
	if err := store.SaveTopologyReport("node", protocol.NodeTopologyReport{NodeID: "node", Graph: graph.TopologyGraph{
		Nodes: []graph.Node{{ID: "gpu", Kind: graph.KindGPU, Name: "Accelerator", Metadata: map[string]any{
			"vendor_id": "0x10de", "device_id": "0x2330", "bdf": "0000:01:00.0", "driver": "nvidia", "driver_version": "550.90",
		}}},
	}}); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(Config{DataDir: dir}, store, nil, nil)
	defer func() { _ = srv.Close() }()
	request := func(method, path string, body any) *httptest.ResponseRecorder {
		var input bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&input).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, path, &input)
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		srv.Handler().ServeHTTP(res, req)
		return res
	}
	key := "bios/acme server x"
	res := request(http.MethodPut, "/api/v1/versions/baseline", map[string]string{"key": key, "version": "1.2"})
	if res.Code != http.StatusOK {
		t.Fatalf("set baseline: %d %s", res.Code, res.Body)
	}
	res = request(http.MethodGet, "/api/v1/versions/inventory", nil)
	var payload struct {
		Observations []versionObservation `json:"observations"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if res.Code != http.StatusOK || len(payload.Observations) != 3 || payload.Observations[0].Baseline != "1.2" {
		t.Fatalf("unexpected observations: %d %+v", res.Code, payload.Observations)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "version_baselines.json")); err != nil {
		t.Fatalf("baseline was not persisted: %v", err)
	}
	restarted, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restarted.Close() }()
	api := NewServer(Config{DataDir: dir}, restarted, nil, nil)
	defer func() { _ = api.Close() }()
	res = httptest.NewRecorder()
	api.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/v1/versions/inventory", nil))
	if !bytes.Contains(res.Body.Bytes(), []byte(`"baseline":"1.2"`)) {
		t.Fatalf("baseline did not survive restart: %s", res.Body)
	}
}

func TestSetVersionBaselineRequiresReportedVersion(t *testing.T) {
	store, err := NewFileStore("")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveNode(&NodeRecord{ID: "offline", Status: graph.StatusOffline}); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(Config{DataDir: t.TempDir()}, store, nil, nil)
	defer func() { _ = srv.Close() }()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/versions/baseline", bytes.NewBufferString(`{"key":"bios/acme x","version":"1"}`))
	res := httptest.NewRecorder()
	srv.Handler().ServeHTTP(res, req)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("baseline accepted for unknown hardware version: %d %s", res.Code, res.Body)
	}
}
