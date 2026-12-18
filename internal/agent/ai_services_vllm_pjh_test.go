package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestIdentifyAIEngineVLLMPJH(t *testing.T) {
	cases := []struct {
		name      string
		cmdline   string
		container string
		port      int
	}{
		{
			name:    "uvicorn shim.gateway.app",
			cmdline: "python3 -m uvicorn shim.gateway.app:app --host 0.0.0.0 --port 8000",
			port:    8000,
		},
		{
			name:    "router_entry.py",
			cmdline: "python3 /app/router_entry.py --config /etc/vllm/pd.yaml",
			port:    8080,
		},
		{
			name:      "container name vllm-ascend-deploy",
			cmdline:   "python3 server.py",
			container: "vllm-ascend-deploy-router",
			port:      0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cls := ClassifyAIProcess(tc.cmdline, tc.container, tc.port, 0)
			if cls.Engine != "vllm-pjh" {
				t.Fatalf("Engine = %q, want vllm-pjh", cls.Engine)
			}
			if cls.APIType != "vllm-pjh" {
				t.Fatalf("APIType = %q, want vllm-pjh", cls.APIType)
			}
			if cls.Role != "router" {
				t.Fatalf("Role = %q, want router", cls.Role)
			}
			wantPort := tc.port
			if wantPort == 0 {
				wantPort = 8000
			}
			if cls.Port != wantPort {
				t.Fatalf("Port = %d, want %d", cls.Port, wantPort)
			}
		})
	}
}

func TestParseVLLMPJHMonitorJSON(t *testing.T) {
	statsBody := []byte(`{
		"mode": "pd",
		"registry": {"active": 3, "history": 120, "events": 5, "completed": 117},
		"backends": {"prefill": true, "decode": true}
	}`)
	st, ok := ParseVLLMPJHMonitorStats(statsBody)
	if !ok {
		t.Fatal("ParseVLLMPJHMonitorStats returned false")
	}
	if st.Mode != "pd" || st.Registry.Active != 3 || !st.Backends["prefill"] || !st.Backends["decode"] {
		t.Fatalf("unexpected parsed stats: %+v", st)
	}

	if _, ok := ParseVLLMPJHMonitorStats([]byte(`{"mode":""}`)); ok {
		t.Fatal("expected empty mode to return false")
	}

	backendsBody := []byte(`{
		"mode": "pd",
		"backends": [
			{"role": "prefill", "host": "10.0.0.2", "port": 8100, "ready": true, "metrics_path": "/monitor/vllm/prefill/metrics"},
			{"role": "decode", "host": "10.0.0.3", "port": 8200, "ready": false, "metrics_path": "/monitor/vllm/decode/metrics"}
		]
	}`)
	mode, list, ok := ParseVLLMPJHMonitorBackends(backendsBody)
	if !ok || mode != "pd" || len(list) != 2 {
		t.Fatalf("ParseVLLMPJHMonitorBackends = (%q, %d, %v)", mode, len(list), ok)
	}
	if list[0].Role != "prefill" || !list[0].Ready || list[1].Role != "decode" || list[1].Ready {
		t.Fatalf("unexpected backend entries: %+v", list)
	}
}

func TestParseVLLMPJHGatewayPromAndMerge(t *testing.T) {
	prom := `
# HELP gateway_active_requests Active requests in gateway
gateway_active_requests 4
pd_proxy_inflight_requests{role="prefill"} 2
pd_proxy_inflight_requests{role="decode"} 3
pd_proxy_ttft_seconds_sum 1.5
pd_proxy_ttft_seconds_count 10
pd_proxy_prefill_seconds_sum 0.9
pd_proxy_prefill_seconds_count 10
gateway_prompt_tokens_total 1200
gateway_completion_tokens_total 450
`
	gw := ParseVLLMPJHGatewayProm(prom)
	if gw.RequestsRunning != 4 {
		t.Fatalf("RequestsRunning = %v, want 4", gw.RequestsRunning)
	}
	if gw.TTFTSum != 1.5 || gw.TTFTCount != 10 {
		t.Fatalf("TTFT = (%v, %v), want (1.5, 10)", gw.TTFTSum, gw.TTFTCount)
	}
	if gw.PromptTokens != 1200 || gw.GenTokens != 450 {
		t.Fatalf("tokens = (%v, %v), want (1200, 450)", gw.PromptTokens, gw.GenTokens)
	}

	var dst PromRawMetrics
	MergeAIRawPromMetrics(&dst, gw)
	MergeAIRawPromMetrics(&dst, PromRawMetrics{
		MatchedAnyMetric: true,
		RequestsRunning:  2,
		RequestsWaiting:  1,
		KVCacheSum:       0.625,
		KVCacheCount:     1,
		PromptTokens:     800,
		GenTokens:        300,
		TTFTSum:          0.5,
		TTFTCount:        5,
		TPOTSum:          0.25,
		TPOTCount:        25,
	})
	if dst.RequestsRunning != 6 || dst.RequestsWaiting != 1 {
		t.Fatalf("merged requests = (%v, %v), want (6, 1)", dst.RequestsRunning, dst.RequestsWaiting)
	}
	if dst.KVCacheCount != 1 || dst.KVCacheSum != 0.625 {
		t.Fatalf("merged KV = (%v, %d), want (0.625, 1)", dst.KVCacheSum, dst.KVCacheCount)
	}
	if dst.TTFTCount != 15 || dst.TPOTCount != 25 {
		t.Fatalf("merged latencies = %+v", dst)
	}
}

func TestIsSafeRelativeMonitorPath(t *testing.T) {
	safe := []string{"/monitor/vllm/prefill/metrics", "/monitor/vllm/decode/metrics", "/metrics"}
	for _, p := range safe {
		if !isSafeRelativeMonitorPath(p) {
			t.Errorf("isSafeRelativeMonitorPath(%q) = false, want true", p)
		}
	}
	unsafe := []string{"", "http://127.0.0.1/metrics", "//evil/path", "/monitor/../etc/passwd", "/monitor\n/metrics"}
	for _, p := range unsafe {
		if isSafeRelativeMonitorPath(p) {
			t.Errorf("isSafeRelativeMonitorPath(%q) = true, want false", p)
		}
	}
}

func TestProbeManualEndpointsVLLMPJH_PDMode(t *testing.T) {
	const wantToken = "secret-monitor-token"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+wantToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"Qwen3-32B"}]}`))
		case "/monitor/stats":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"mode":"pd","registry":{"active":2,"completed":10},"backends":{"prefill":true,"decode":true}}`))
		case "/monitor/backends":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"mode":"pd",
				"backends":[
					{"role":"prefill","host":"10.0.0.2","port":8100,"ready":true,"metrics_path":"/monitor/vllm/prefill/metrics"},
					{"role":"decode","host":"10.0.0.3","port":8200,"ready":true,"metrics_path":"/monitor/vllm/decode/metrics"}
				]
			}`))
		case "/monitor/vllm/prefill/metrics":
			_, _ = w.Write([]byte("vllm:num_requests_running 1\nvllm:gpu_cache_usage_perc 0.40\nvllm:prompt_tokens_total 500\n"))
		case "/monitor/vllm/decode/metrics":
			_, _ = w.Write([]byte("vllm:num_requests_running 2\nvllm:num_requests_waiting 1\nvllm:gpu_cache_usage_perc 0.60\nvllm:generation_tokens_total 200\nvllm:time_per_output_token_seconds_sum 0.4\nvllm:time_per_output_token_seconds_count 20\n"))
		case "/metrics":
			_, _ = w.Write([]byte("gateway_active_requests 2\npd_proxy_ttft_seconds_sum 0.6\npd_proxy_ttft_seconds_count 4\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	recs := probeManualEndpoints(ctx, nil, []protocol.ManualAIEndpoint{
		{ID: "pjh1", Name: "pd-gw", Engine: "vllm-pjh", URL: srv.URL, APIKey: wantToken},
	})
	if len(recs) != 1 {
		t.Fatalf("len(recs) = %d, want 1", len(recs))
	}
	rec := recs[0]
	if rec.Status != "healthy" {
		t.Fatalf("Status = %q, want healthy (err=%s)", rec.Status, rec.Error)
	}
	if rec.Engine != "vllm-pjh" || rec.APIType != "vllm-pjh" || !rec.Capabilities.CanBenchmark {
		t.Fatalf("unexpected engine/api/benchmark: %+v", rec)
	}
	if len(rec.Models) == 0 || rec.Models[0].Name != "Qwen3-32B" {
		t.Fatalf("Models = %+v, want Qwen3-32B", rec.Models)
	}
	if rec.Metrics == nil {
		t.Fatal("Metrics is nil")
	}
	if rec.Metrics.RequestsRunning != 3 || rec.Metrics.RequestsWaiting != 1 {
		t.Fatalf("requests = (%d, %d), want (3, 1)", rec.Metrics.RequestsRunning, rec.Metrics.RequestsWaiting)
	}
	if rec.Metrics.KVCacheUsagePct < 49.9 || rec.Metrics.KVCacheUsagePct > 50.1 {
		t.Fatalf("KVCacheUsagePct = %v, want ~50", rec.Metrics.KVCacheUsagePct)
	}
	if rec.Metrics.AvgTTFTMs < 149.9 || rec.Metrics.AvgTTFTMs > 150.1 {
		t.Fatalf("AvgTTFTMs = %v, want ~150", rec.Metrics.AvgTTFTMs)
	}
	if rec.Metrics.AvgTPOTMs < 19.9 || rec.Metrics.AvgTPOTMs > 20.1 {
		t.Fatalf("AvgTPOTMs = %v, want ~20", rec.Metrics.AvgTPOTMs)
	}
}

func TestProbeManualEndpointsVLLMPJH_GatewayFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"DeepSeek-R1"}]}`))
		case "/monitor/stats":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"mode":"single","registry":{"active":4},"backends":{"single":true}}`))
		case "/monitor/backends":
			w.WriteHeader(http.StatusNotFound)
		case "/metrics":
			_, _ = w.Write([]byte("gateway_active_requests 4\npd_proxy_ttft_seconds_sum 0.8\npd_proxy_ttft_seconds_count 8\ngateway_prompt_tokens_total 1000\ngateway_completion_tokens_total 300\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	recs := probeManualEndpoints(ctx, nil, []protocol.ManualAIEndpoint{
		{ID: "pjh2", Name: "single-gw", Engine: "vllm-pjh", URL: srv.URL},
	})
	if len(recs) != 1 {
		t.Fatalf("len(recs) = %d, want 1", len(recs))
	}
	rec := recs[0]
	if rec.Status != "healthy" || len(rec.Models) == 0 || rec.Models[0].Name != "DeepSeek-R1" {
		t.Fatalf("unexpected status/model: %+v", rec)
	}
	if rec.Metrics == nil {
		t.Fatal("Metrics is nil")
	}
	if rec.Metrics.RequestsRunning != 4 {
		t.Fatalf("RequestsRunning = %d, want 4", rec.Metrics.RequestsRunning)
	}
	if rec.Metrics.AvgTTFTMs < 99.9 || rec.Metrics.AvgTTFTMs > 100.1 {
		t.Fatalf("AvgTTFTMs = %v, want ~100", rec.Metrics.AvgTTFTMs)
	}
}
