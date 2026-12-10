package master_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/BP-Backplane/backplane/internal/master"
	"github.com/BP-Backplane/backplane/pkg/graph"
	"github.com/BP-Backplane/backplane/pkg/protocol"
)

type fakeAIExecutor struct {
	mu       sync.Mutex
	calls    []protocol.CommandRequest
	callNode []string
	handlers map[string]func(req protocol.CommandRequest) (*protocol.CommandResponse, error)
}

func (f *fakeAIExecutor) ExecuteCommand(_ context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	f.callNode = append(f.callNode, nodeID)
	h := f.handlers[nodeID]
	f.mu.Unlock()
	if h != nil {
		return h(req)
	}
	return &protocol.CommandResponse{OK: true, Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{}}}, nil
}

func (f *fakeAIExecutor) HasSession(nodeID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.handlers[nodeID]
	return ok
}

func (f *fakeAIExecutor) ActiveCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.handlers)
}

func TestManualAIEndpointsPersistenceAndMasking(t *testing.T) {
	dir := t.TempDir()
	store, err := master.NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{
		ID:     "node-ai-1",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "gpu-01"},
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}

	exec := &fakeAIExecutor{
		handlers: map[string]func(req protocol.CommandRequest) (*protocol.CommandResponse, error){
			"node-ai-1": func(req protocol.CommandRequest) (*protocol.CommandResponse, error) {
				if req.Action == "ai_service_benchmark" {
					key, _ := req.Params["api_key"].(string)
					return &protocol.CommandResponse{
						OK:     true,
						Output: "ok",
						Data:   map[string]any{"seen_key": key},
					}, nil
				}
				return &protocol.CommandResponse{
					OK:   true,
					Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{CollectedAtUnix: time.Now().Unix()}},
				}, nil
			},
		},
	}

	hub := master.NewHub(store, nil)
	srv := master.NewServerWithExecutor(master.Config{DataDir: dir}, store, hub, exec, nil)

	// 1. Create manual endpoint with secret API key.
	body := `{"node_id":"node-ai-1","name":"Custom vLLM","engine":"vllm","url":"http://127.0.0.1:9000/","api_key":"sk-super-secret"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/ai/endpoints", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/ai/endpoints status=%d body=%s", rec.Code, rec.Body.String())
	}

	var createResp struct {
		Endpoint protocol.ManualAIEndpoint `json:"endpoint"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("decode createResp: %v", err)
	}
	if createResp.Endpoint.ID == "" {
		t.Fatal("expected generated endpoint ID")
	}
	if createResp.Endpoint.APIKey != "" {
		t.Fatalf("expected APIKey to be masked in HTTP response, got %q", createResp.Endpoint.APIKey)
	}
	if !createResp.Endpoint.HasKey {
		t.Fatal("expected HasKey=true in HTTP response")
	}
	if createResp.Endpoint.URL != "http://127.0.0.1:9000" {
		t.Fatalf("expected trimmed URL, got %q", createResp.Endpoint.URL)
	}

	// 2. Verify FileStore persisted raw key across reload.
	reloaded, err := master.NewFileStore(dir)
	if err != nil {
		t.Fatalf("reload FileStore: %v", err)
	}
	ep, ok := reloaded.GetManualAIEndpoint(createResp.Endpoint.ID)
	if !ok {
		t.Fatalf("endpoint %s not found after reload", createResp.Endpoint.ID)
	}
	if ep.APIKey != "sk-super-secret" {
		t.Fatalf("expected raw key after reload, got %q", ep.APIKey)
	}

	// 3. Verify benchmark command injects server-side stored APIKey when manual_id is supplied.
	benchBody, _ := json.Marshal(protocol.CommandRequest{
		Action: "ai_service_benchmark",
		Params: map[string]any{
			"endpoint":  "http://127.0.0.1:9000",
			"api_type":  "openai",
			"model":     "qwen4",
			"manual_id": createResp.Endpoint.ID,
		},
	})
	bReq := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/node-ai-1/command", bytes.NewReader(benchBody))
	bRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(bRec, bReq)
	if bRec.Code != http.StatusOK {
		t.Fatalf("benchmark status=%d body=%s", bRec.Code, bRec.Body.String())
	}
	var cmdResp protocol.CommandResponse
	if err := json.Unmarshal(bRec.Body.Bytes(), &cmdResp); err != nil {
		t.Fatalf("decode cmdResp: %v", err)
	}
	if cmdResp.Data["seen_key"] != "sk-super-secret" {
		t.Fatalf("expected server-side api_key injection, got %v", cmdResp.Data["seen_key"])
	}

	// 4. Delete manual endpoint.
	dReq := httptest.NewRequest(http.MethodDelete, "/api/v1/ai/endpoints/"+createResp.Endpoint.ID, nil)
	dRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(dRec, dReq)
	if dRec.Code != http.StatusOK {
		t.Fatalf("DELETE status=%d body=%s", dRec.Code, dRec.Body.String())
	}
	if list := store.ListManualAIEndpoints(""); len(list) != 0 {
		t.Fatalf("expected 0 manual endpoints after delete, got %d", len(list))
	}
}

func TestAIMonitorOverviewAndNodeDetailAggregation(t *testing.T) {
	store, err := master.NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	_ = store.SaveNode(&master.NodeRecord{
		ID:     "node-ascend",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "ubuntu"},
	})
	_ = store.SaveTopologyReport("node-ascend", protocol.NodeTopologyReport{
		NodeID: "node-ascend",
		GPUMetrics: []protocol.GPUDynamicMetric{
			{Vendor: "huawei", Index: 0, Name: "Ascend 910B4", UtilGPU: 60, MemUsedMB: 28000, MemTotalMB: 32768},
			{Vendor: "huawei", Index: 1, Name: "Ascend 910B4", UtilGPU: 40, MemUsedMB: 28000, MemTotalMB: 32768},
		},
	})
	_ = store.SaveNode(&master.NodeRecord{
		ID:     "node-c500",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "c500"},
	})
	_ = store.SaveTopologyReport("node-c500", protocol.NodeTopologyReport{
		NodeID: "node-c500",
		GPUMetrics: []protocol.GPUDynamicMetric{
			{Vendor: "metax", Index: 0, Name: "MetaX C500", UtilGPU: 95, MemUsedMB: 47168, MemTotalMB: 65536},
		},
	})

	exec := &fakeAIExecutor{
		handlers: map[string]func(req protocol.CommandRequest) (*protocol.CommandResponse, error){
			"node-ascend": func(req protocol.CommandRequest) (*protocol.CommandResponse, error) {
				return &protocol.CommandResponse{
					OK: true,
					Data: map[string]any{
						"ai_snapshot": protocol.AIServicesSnapshot{
							CollectedAtUnix: time.Now().Unix(),
							Services: []protocol.AIServiceRecord{
								{
									ID:     "docker:vllm-prefill",
									Name:   "vllm-1-2-prefill-1",
									Engine: "vllm",
									Role:   "prefill",
									Source: "docker",
									Status: "healthy",
									Port:   8100,
									Models: []protocol.AIModelInfo{{ID: "qwen4", MaxModelLen: 307200, Loaded: true}},
									Metrics: &protocol.AIMetricsSnapshot{
										RequestsRunning:      2,
										RequestsWaiting:      1,
										KVCacheUsagePct:      35.5,
										GenToksPerSec:        88.4,
										PromptToksPerSec:     420.2,
										HasPrometheusMetrics: true,
									},
								},
							},
						},
					},
				}, nil
			},
			"node-c500": func(req protocol.CommandRequest) (*protocol.CommandResponse, error) {
				return &protocol.CommandResponse{
					OK: true,
					Data: map[string]any{
						"ai_snapshot": protocol.AIServicesSnapshot{
							CollectedAtUnix: time.Now().Unix(),
							Services: []protocol.AIServiceRecord{
								{
									ID:         "docker:qwen4_dpo_train",
									Name:       "qwen4_dpo_train",
									Engine:     "training",
									Role:       "training",
									Source:     "docker",
									Status:     "running",
									VRAMUsedMB: 47168,
								},
							},
						},
					},
				}, nil
			},
		},
	}

	hub := master.NewHub(store, nil)
	srv := master.NewServerWithExecutor(master.Config{}, store, hub, exec, nil)

	// Poll twice so trend buffer records 2 points.
	srv.AIMonitor().PollAll(context.Background())
	srv.AIMonitor().PollAll(context.Background())

	req := httptest.NewRequest(http.MethodGet, "/api/v1/ai/overview", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/ai/overview status=%d body=%s", rec.Code, rec.Body.String())
	}

	var ov master.AIOverviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &ov); err != nil {
		t.Fatalf("decode overview: %v", err)
	}
	if ov.Summary.TotalServices != 2 || ov.Summary.InferenceServices != 1 || ov.Summary.TrainingJobs != 1 {
		t.Fatalf("unexpected service counts: %+v", ov.Summary)
	}
	if ov.Summary.LoadedModels != 1 {
		t.Fatalf("expected 1 loaded model, got %d", ov.Summary.LoadedModels)
	}
	if ov.Summary.TotalGPUs != 3 {
		t.Fatalf("expected 3 GPUs, got %d", ov.Summary.TotalGPUs)
	}
	if ov.Summary.GenToksPerSec != 88.4 || ov.Summary.RequestsRunning != 2 || ov.Summary.RequestsWaiting != 1 {
		t.Fatalf("unexpected throughput/queue summary: %+v", ov.Summary)
	}
	if ov.Summary.KVCacheAvgPct != 35.5 {
		t.Fatalf("expected KV cache avg 35.5, got %.1f", ov.Summary.KVCacheAvgPct)
	}
	if len(ov.Trends) != 2 {
		t.Fatalf("expected 2 trend points, got %d", len(ov.Trends))
	}

	// Node detail endpoint.
	nReq := httptest.NewRequest(http.MethodGet, "/api/v1/nodes/node-ascend/ai", nil)
	nRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(nRec, nReq)
	if nRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/nodes/node-ascend/ai status=%d body=%s", nRec.Code, nRec.Body.String())
	}
	var detail master.AINodeDetailResponse
	if err := json.Unmarshal(nRec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode node detail: %v", err)
	}
	if len(detail.Services) != 1 || detail.Services[0].Name != "vllm-1-2-prefill-1" {
		t.Fatalf("unexpected node services: %+v", detail.Services)
	}
	if len(detail.Trends) != 2 {
		t.Fatalf("expected 2 node trend points, got %d", len(detail.Trends))
	}

	// Topology response should report AI presence for node-ascend and false for a node without AI services.
	if err := store.SaveNode(&master.NodeRecord{
		ID:     "node-plain-cpu",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "cpu-only"},
	}); err != nil {
		t.Fatalf("SaveNode plain: %v", err)
	}
	for _, tc := range []struct {
		nodeID    string
		wantHas   bool
		wantCount int
		wantReady bool
	}{
		{nodeID: "node-ascend", wantHas: true, wantCount: 1, wantReady: true},
		{nodeID: "node-plain-cpu", wantHas: false, wantCount: 0, wantReady: false},
	} {
		tReq := httptest.NewRequest(http.MethodGet, "/api/v1/nodes/"+tc.nodeID+"/topology", nil)
		tRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(tRec, tReq)
		if tRec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/nodes/%s/topology status=%d", tc.nodeID, tRec.Code)
		}
		var topoBody struct {
			HasAIServices   bool `json:"has_ai_services"`
			AIServiceCount  int  `json:"ai_service_count"`
			AISnapshotReady bool `json:"ai_snapshot_ready"`
		}
		if err := json.Unmarshal(tRec.Body.Bytes(), &topoBody); err != nil {
			t.Fatalf("decode topology %s: %v", tc.nodeID, err)
		}
		if topoBody.HasAIServices != tc.wantHas || topoBody.AIServiceCount != tc.wantCount || topoBody.AISnapshotReady != tc.wantReady {
			t.Fatalf("topology %s AI presence = %+v, want has=%v count=%d ready=%v", tc.nodeID, topoBody, tc.wantHas, tc.wantCount, tc.wantReady)
		}
	}
}
