package agent

import (
	"testing"
	"time"
)

func TestComputeAIMetricsFromPromCounterReset(t *testing.T) {
	aiPromMu.Lock()
	aiPromState = make(map[string]promSampleState)
	aiPromMu.Unlock()

	t0 := time.Now()
	raw1 := ParseAIPrometheusMetrics(`vllm:generation_tokens_total 1000
vllm:prompt_tokens_total 5000
vllm:time_to_first_token_seconds_sum 2.0
vllm:time_to_first_token_seconds_count 20
`)
	snap1 := computeAIMetricsFromProm("svc-reset", raw1, t0)
	if snap1 == nil || !snap1.SampleValid {
		t.Fatalf("expected valid snapshot: %+v", snap1)
	}
	if snap1.CounterResetDetected {
		t.Fatal("first sample must not flag reset")
	}

	// 引擎重启：计数器归零后重新累计。
	raw2 := ParseAIPrometheusMetrics(`vllm:generation_tokens_total 50
vllm:prompt_tokens_total 300
vllm:time_to_first_token_seconds_sum 0.1
vllm:time_to_first_token_seconds_count 5
`)
	snap2 := computeAIMetricsFromProm("svc-reset", raw2, t0.Add(10*time.Second))
	if snap2 == nil {
		t.Fatal("expected snapshot")
	}
	if !snap2.CounterResetDetected {
		t.Fatalf("expected counter reset flag: %+v", snap2)
	}
	if snap2.GenToksPerSec <= 0 || snap2.GenToksPerSec > 10 {
		t.Fatalf("reset must yield positive non-spiky tok/s, got %v", snap2.GenToksPerSec)
	}
	if snap2.PromptToksPerSec <= 0 {
		t.Fatalf("expected positive prompt tok/s after reset, got %v", snap2.PromptToksPerSec)
	}
	if snap2.AvgTTFTMs != 20 {
		t.Fatalf("expected TTFT 20ms after reset (0.1/5*1000), got %v", snap2.AvgTTFTMs)
	}
	if snap2.TTFTSampleCount != 5 {
		t.Fatalf("expected ttft sample count 5, got %d", snap2.TTFTSampleCount)
	}

	// 无回归时不误报。
	raw3 := ParseAIPrometheusMetrics(`vllm:generation_tokens_total 150
vllm:prompt_tokens_total 400
vllm:time_to_first_token_seconds_sum 0.15
vllm:time_to_first_token_seconds_count 10
`)
	snap3 := computeAIMetricsFromProm("svc-reset", raw3, t0.Add(20*time.Second))
	if snap3 == nil || snap3.CounterResetDetected {
		t.Fatalf("no reset expected: %+v", snap3)
	}
}
