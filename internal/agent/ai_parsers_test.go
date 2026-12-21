package agent

import (
	"testing"
	"time"
)

func TestParseMetaXShowProcess(t *testing.T) {
	sample := `mx-smi  version: 3.100.1
Attached GPUs                                     : 5
+---------------------------------------------------------------------------------+
| Process:                                                                        |
|  GPU                    PID         Process Name                 GPU Memory     |
|                                                                  Usage(MiB)     |
|=================================================================================|
|  0                    32525         python3                      47168          |
|  1                    32525         python3                      25216          |
|  2                    32525         python3                      25216          |
|  3                    32525         python3                      20288          |
+---------------------------------------------------------------------------------+`

	procs := ParseMetaXShowProcess(sample)
	if len(procs) != 4 {
		t.Fatalf("expected 4 MetaX processes, got %d: %+v", len(procs), procs)
	}
	if procs[0].Vendor != "metax" || procs[0].GPUIndex != 0 || procs[0].PID != 32525 || procs[0].VRAMUsedMB != 47168 {
		t.Fatalf("unexpected row 0: %+v", procs[0])
	}
	if procs[3].GPUIndex != 3 || procs[3].VRAMUsedMB != 20288 {
		t.Fatalf("unexpected row 3: %+v", procs[3])
	}
}

func TestParseNPUSMIProcesses(t *testing.T) {
	sample := `+---------------------------+---------------+----------------------------------------------------------------------+
| NPU     Chip              | Process id    | Process name       | Process memory(MB)    | Process id in container |
+===========================+===============+======================================================================+
| 0       0                 | 1531983       | VLLMWorker_TP      | 28050                 | NA                      |
| 0       0                 | 1528783       | vllm               | 105                   | NA                      |
+---------------------------+---------------+----------------------------------------------------------------------+
| 4       0                 | 1531899       | VLLMWorker_TP      | 28734                 | NA                      |
+===========================+===============+======================================================================+`

	procs := ParseNPUSMIProcesses(sample)
	if len(procs) != 3 {
		t.Fatalf("expected 3 NPU processes, got %d: %+v", len(procs), procs)
	}
	if procs[0].Vendor != "huawei" || procs[0].GPUIndex != 0 || procs[0].PID != 1531983 || procs[0].VRAMUsedMB != 28050 {
		t.Fatalf("unexpected NPU row 0: %+v", procs[0])
	}
	if procs[2].GPUIndex != 4 || procs[2].PID != 1531899 || procs[2].VRAMUsedMB != 28734 {
		t.Fatalf("unexpected NPU row 2: %+v", procs[2])
	}
}

func TestParseNvidiaComputeApps(t *testing.T) {
	uuidMap := ParseNvidiaUUIDIndexMap("0, GPU-aaa\n1, GPU-bbb\n")
	sample := "12345, GPU-bbb, NVIDIA A100, /usr/bin/python3, 41024 MiB\n"
	procs := ParseNvidiaComputeApps(sample, uuidMap)
	if len(procs) != 1 || procs[0].GPUIndex != 1 || procs[0].PID != 12345 || procs[0].VRAMUsedMB != 41024 {
		t.Fatalf("unexpected nvidia procs: %+v", procs)
	}
}

func TestParseAIPrometheusMetrics(t *testing.T) {
	sample := `# HELP vllm:num_requests_running Number of requests currently running
vllm:num_requests_running{model_name="qwen4"} 3.0
vllm:num_requests_waiting{model_name="qwen4"} 1.0
vllm:kv_cache_usage_perc{model_name="qwen4"} 0.425
vllm:prompt_tokens_total{model_name="qwen4"} 12000
vllm:generation_tokens_total{model_name="qwen4"} 4500
vllm:time_to_first_token_seconds_sum{model_name="qwen4"} 1.5
vllm:time_to_first_token_seconds_count{model_name="qwen4"} 10
vllm:spec_decode_num_accepted_tokens_total{model_name="qwen4"} 75
vllm:spec_decode_num_draft_tokens_total{model_name="qwen4"} 100
`
	m := ParseAIPrometheusMetrics(sample)
	if !m.MatchedAnyMetric || m.RequestsRunning != 3 || m.RequestsWaiting != 1 {
		t.Fatalf("unexpected request gauges: %+v", m)
	}
	if m.KVCacheCount != 1 || m.KVCacheSum < 42.4 || m.KVCacheSum > 42.6 {
		t.Fatalf("expected KV cache pct ~42.5, got %+v", m)
	}
	if m.GenTokens != 4500 || m.PromptTokens != 12000 || m.SpecAccepted != 75 || m.SpecDrafted != 100 {
		t.Fatalf("unexpected token counters: %+v", m)
	}
}

func TestParseAIPrometheusMetricsDeepInference(t *testing.T) {
	vllmSample := `# HELP vllm:time_per_output_token_seconds Time per output token seconds
vllm:time_per_output_token_seconds_sum{model_name="qwen4"} 2.4
vllm:time_per_output_token_seconds_count{model_name="qwen4"} 200
vllm:prefix_cache_queries_total{model_name="qwen4"} 1000
vllm:prefix_cache_hits_total{model_name="qwen4"} 640
vllm:queue_time_seconds_sum{model_name="qwen4"} 1.25
vllm:queue_time_seconds_count{model_name="qwen4"} 50
vllm:num_preemptions_total{model_name="qwen4"} 7
vllm:request_prefill_time_seconds_sum{model_name="qwen4"} 0.75
vllm:request_prefill_time_seconds_count{model_name="qwen4"} 50
vllm:v1:kv_cache_external_offload_tokens_total{model_name="qwen4"} 40960
vllm:generation_tokens_total{model_name="qwen4"} 8000
`
	m := ParseAIPrometheusMetrics(vllmSample)
	if m.TPOTSum != 2.4 || m.TPOTCount != 200 {
		t.Fatalf("unexpected TPOT: %+v", m)
	}
	if m.PrefixCacheQueries != 1000 || m.PrefixCacheHits != 640 {
		t.Fatalf("unexpected prefix cache: %+v", m)
	}
	if m.QueueTimeSum != 1.25 || m.QueueTimeCount != 50 {
		t.Fatalf("unexpected queue time: %+v", m)
	}
	if m.Preemptions != 7 {
		t.Fatalf("expected 7 preemptions, got %v", m.Preemptions)
	}
	if m.PrefillTimeSum != 0.75 || m.PrefillTimeCount != 50 {
		t.Fatalf("unexpected prefill time: %+v", m)
	}
	if m.KVOffloadTokens != 40960 {
		t.Fatalf("expected 40960 offload tokens, got %v", m.KVOffloadTokens)
	}

	sglangSample := `sglang:time_per_output_token_seconds_sum 0.5
sglang:time_per_output_token_seconds_count 25
sglang:prefix_cache_queries_total 100
sglang:prefix_cache_hits_total 30
sglang:num_preemptions 2
sglang:generation_tokens_total 300
`
	s := ParseAIPrometheusMetrics(sglangSample)
	if s.TPOTSum != 0.5 || s.TPOTCount != 25 || s.PrefixCacheQueries != 100 || s.PrefixCacheHits != 30 || s.Preemptions != 2 || s.GenTokens != 300 {
		t.Fatalf("unexpected sglang parse: %+v", s)
	}

	// Generic offload counter naming (connector-specific) is also picked up.
	generic := ParseAIPrometheusMetrics("lmcache_offload_tokens_total 123\nvllm:other_counter_total 5\n")
	if generic.KVOffloadTokens != 123 {
		t.Fatalf("expected generic offload counter 123, got %v", generic.KVOffloadTokens)
	}
}

func TestComputeAIMetricsFromPromDeepFields(t *testing.T) {
	aiPromMu.Lock()
	aiPromState = make(map[string]promSampleState)
	aiPromMu.Unlock()

	raw := ParseAIPrometheusMetrics(`vllm:time_to_first_token_seconds_sum 1.0
vllm:time_to_first_token_seconds_count 10
vllm:e2e_request_latency_seconds_sum 5.0
vllm:e2e_request_latency_seconds_count 10
vllm:generation_tokens_total 1000
vllm:prefix_cache_queries_total 100
vllm:prefix_cache_hits_total 25
vllm:queue_time_seconds_sum 0.5
vllm:queue_time_seconds_count 10
vllm:num_preemptions_total 3
vllm:request_prefill_time_seconds_sum 0.25
vllm:request_prefill_time_seconds_count 10
vllm:kv_cache_offload_tokens_total 999
`)
	snap := computeAIMetricsFromProm("svc-deep", raw, time.Now())
	if snap == nil {
		t.Fatal("expected snapshot")
	}
	if snap.AvgTTFTMs != 100 {
		t.Fatalf("expected avg TTFT 100ms, got %v", snap.AvgTTFTMs)
	}
	// No TPOT histogram → approximated from (E2E - TTFT) / generation tokens = (500-100)/1000 = 0.4ms.
	if snap.AvgTPOTMs <= 0 || !snap.TPOTApprox {
		t.Fatalf("expected approximated TPOT, got %+v", snap)
	}
	if snap.PrefixCacheHitRatePct != 25 {
		t.Fatalf("expected 25%% prefix cache hit, got %v", snap.PrefixCacheHitRatePct)
	}
	if snap.AvgQueueTimeMs != 50 {
		t.Fatalf("expected avg queue 50ms, got %v", snap.AvgQueueTimeMs)
	}
	if snap.PreemptionTotal != 3 || snap.KVOffloadTokensTotal != 999 {
		t.Fatalf("unexpected preemption/offload: %+v", snap)
	}
	if snap.AvgPrefillMs != 25 {
		t.Fatalf("expected avg prefill (IPL) 25ms, got %v", snap.AvgPrefillMs)
	}

	// With a native TPOT histogram the engine value wins and TPOTApprox stays false.
	aiPromMu.Lock()
	aiPromState = make(map[string]promSampleState)
	aiPromMu.Unlock()
	raw2 := ParseAIPrometheusMetrics(`vllm:time_per_output_token_seconds_sum 0.8
vllm:time_per_output_token_seconds_count 40
vllm:generation_tokens_total 40
`)
	snap2 := computeAIMetricsFromProm("svc-deep2", raw2, time.Now())
	if snap2 == nil || snap2.AvgTPOTMs != 20 || snap2.TPOTApprox {
		t.Fatalf("expected native TPOT 20ms without approx flag, got %+v", snap2)
	}
}

func TestParseOllamaModelsAndClassifyAIProcess(t *testing.T) {
	tags := []byte(`{"models":[{"name":"qwen2.5:32b","size":19800000000,"details":{"quantization_level":"Q4_K_M"}},{"name":"llama3:8b","size":4700000000}]}`)
	ps := []byte(`{"models":[{"name":"qwen2.5:32b","size":19800000000,"size_vram":18500000000,"expires_at":"2026-12-08T23:30:00Z"}]}`)
	models := ParseOllamaModels(tags, ps)
	if len(models) != 2 || !models[0].Loaded || models[0].Name != "qwen2.5:32b" || models[0].VRAMBytes != 18500000000 {
		t.Fatalf("unexpected ollama models: %+v", models)
	}

	c1 := ClassifyAIProcess(
		`/usr/local/python3.12.13/bin/python3 /usr/local/python3.12.13/bin/vllm serve /models/Qwen4 --served-model-name qwen4 --tensor-parallel-size 4 --max-model-len 307200 --kv-transfer-config {"kv_role":"kv_producer"} --port 8100`,
		"vllm-1-2-prefill-1",
		8100,
		112000,
	)
	if !c1.Matched || c1.Engine != "vllm" || c1.Role != "prefill" || c1.TensorPar != 4 || c1.MaxModelLen != 307200 || c1.ModelHint != "qwen4" {
		t.Fatalf("unexpected vLLM classification: %+v", c1)
	}

	c2 := ClassifyAIProcess(
		`python3 -u /data/ssd/wentao/workspace/qwen4/train_lora.py --mode dpo`,
		"qwen4_dpo_train",
		0,
		117888,
	)
	if !c2.Matched || c2.Engine != "training" || c2.Role != "training" || c2.Name != "qwen4_dpo_train" {
		t.Fatalf("unexpected training classification: %+v", c2)
	}

	c3 := ClassifyAIProcess(
		`bash -c "chmod +x train_lora.py && setsid bash run_step3.sh"`,
		"",
		0,
		0,
	)
	if c3.Matched {
		t.Fatalf("expected shell wrapper without GPU/port to be ignored, got %+v", c3)
	}
}

// TestParseVLLMPJHGatewayGenTokensParsed R22-P1-05：gateway 累计生成计数器
// （gateway_completion_tokens_total）解析后携带 GenTokensParsed 在场标记，
// 经 MergeAIRawPromMetrics 传播，最终快照 GenToksValid=true（vllm-pjh 纯
// gateway 服务的零速率区间不再被吞吐分母剔除）。
func TestParseVLLMPJHGatewayGenTokensParsed(t *testing.T) {
	raw := ParseVLLMPJHGatewayProm("gateway_active_requests 1\ngateway_completion_tokens_total 123\n")
	if !raw.GenTokensParsed || raw.GenTokens != 123 {
		t.Fatalf("gateway completion tokens must set GenTokensParsed: %+v", raw)
	}
	var dst PromRawMetrics
	dst.MatchedAnyMetric = true
	MergeAIRawPromMetrics(&dst, raw)
	if !dst.GenTokensParsed {
		t.Fatal("merge must propagate GenTokensParsed")
	}
	aiPromMu.Lock()
	aiPromState = make(map[string]promSampleState)
	aiPromMu.Unlock()
	t0 := time.Now()
	snap := computeAIMetricsFromProm("svc-gw-gen", raw, t0)
	if snap == nil || snap.GenToksValid {
		t.Fatalf("first gateway-only snapshot without delta must not flag GenToksValid: %+v", snap)
	}
	snap2 := computeAIMetricsFromProm("svc-gw-gen", raw, t0.Add(60*time.Second))
	if snap2 == nil || !snap2.GenToksValid {
		t.Fatalf("second gateway-only snapshot with valid delta interval must carry GenToksValid: %+v", snap2)
	}
}
