package agent

import "testing"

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
