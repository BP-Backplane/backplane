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
	if snap2.TTFTSampleCount == nil || *snap2.TTFTSampleCount != 5 {
		t.Fatalf("expected ttft sample count 5, got %v", snap2.TTFTSampleCount)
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

func TestComputeAIMetricsFromPromPreemptionDelta(t *testing.T) {
	aiPromMu.Lock()
	aiPromState = make(map[string]promSampleState)
	aiPromMu.Unlock()

	t0 := time.Now()
	// 首条：仅累计值，无基线 → 增量 0。
	raw1 := ParseAIPrometheusMetrics("vllm:generation_tokens_total 100\nvllm:num_preemptions_total 50\n")
	snap1 := computeAIMetricsFromProm("svc-preempt", raw1, t0)
	if snap1 == nil || snap1.PreemptionsDelta != 0 {
		t.Fatalf("first observation delta must be 0: %+v", snap1)
	}
	// 常量累计计数器 → 0 新增抢占。
	raw2 := ParseAIPrometheusMetrics("vllm:generation_tokens_total 200\nvllm:num_preemptions_total 50\n")
	snap2 := computeAIMetricsFromProm("svc-preempt", raw2, t0.Add(10*time.Second))
	if snap2 == nil || snap2.PreemptionsDelta != 0 {
		t.Fatalf("constant counter must yield 0 preemption delta: %+v", snap2)
	}
	// 增长 → 差值。
	raw3 := ParseAIPrometheusMetrics("vllm:generation_tokens_total 300\nvllm:num_preemptions_total 65\n")
	snap3 := computeAIMetricsFromProm("svc-preempt", raw3, t0.Add(20*time.Second))
	if snap3 == nil || snap3.PreemptionsDelta != 15 {
		t.Fatalf("expected delta 15, got %+v", snap3)
	}
	// 引擎重启复位 → 取新值，不为负、无尖刺。
	raw4 := ParseAIPrometheusMetrics("vllm:generation_tokens_total 10\nvllm:num_preemptions_total 3\n")
	snap4 := computeAIMetricsFromProm("svc-preempt", raw4, t0.Add(30*time.Second))
	if snap4 == nil || snap4.PreemptionsDelta != 3 || !snap4.CounterResetDetected {
		t.Fatalf("reset must yield new value as delta + reset flag: %+v", snap4)
	}
}

// TestComputeAIMetricsFromPromMissingGenCounterNoSpike R22-P1-06：scrape 缺失
// generation 计数器时不得用 0 覆盖上一轮累计值；计数器回归后仅当前后两次
// scrape 都在场才计算 delta（(276000-0)/60=4600 tok/s 的人为尖刺）。
func TestComputeAIMetricsFromPromMissingGenCounterNoSpike(t *testing.T) {
	aiPromMu.Lock()
	aiPromState = make(map[string]promSampleState)
	aiPromMu.Unlock()

	t0 := time.Now()
	raw1 := ParseAIPrometheusMetrics("vllm:generation_tokens_total 1000\nvllm:num_requests_running 1\n")
	snap1 := computeAIMetricsFromProm("svc-missgen", raw1, t0)
	if snap1 == nil || snap1.GenToksValid {
		t.Fatalf("R23-P1-03: first scrape without delta interval must not flag GenToksValid: %+v", snap1)
	}
	// 计数器缺失：GenTokensParsed=false，累计保留上一轮值。
	raw2 := ParseAIPrometheusMetrics("vllm:num_requests_running 1\n")
	snap2 := computeAIMetricsFromProm("svc-missgen", raw2, t0.Add(60*time.Second))
	if snap2 == nil {
		t.Fatal("expected snapshot")
	}
	if snap2.GenerationTokensTotal != 1000 {
		t.Fatalf("R22-P1-06: missing scrape must keep previous cumulative, got %v", snap2.GenerationTokensTotal)
	}
	if snap2.GenToksValid {
		t.Fatal("missing counter must not flag GenToksValid")
	}
	// 计数器回归：上一轮缺失 → 无 delta、无人为尖刺，且 GenToksValid=false。
	raw3 := ParseAIPrometheusMetrics("vllm:generation_tokens_total 276000\nvllm:num_requests_running 1\n")
	snap3 := computeAIMetricsFromProm("svc-missgen", raw3, t0.Add(120*time.Second))
	if snap3 == nil || snap3.GenToksPerSec != 0 || snap3.GenToksValid {
		t.Fatalf("R23-P1-03: returning counter after missing scrape must not spike or set GenToksValid, got %+v", snap3)
	}
	// 两侧都在场后恢复常规 delta：(279000-276000)/60 = 50 tok/s，GenToksValid=true。
	raw4 := ParseAIPrometheusMetrics("vllm:generation_tokens_total 279000\nvllm:num_requests_running 1\n")
	snap4 := computeAIMetricsFromProm("svc-missgen", raw4, t0.Add(180*time.Second))
	if snap4 == nil || snap4.GenToksPerSec != 50 || !snap4.GenToksValid {
		t.Fatalf("expected 50 tok/s and GenToksValid=true after both scrapes parsed, got %+v", snap4)
	}
}

// TestComputeAIMetricsFromPromPreemptValid R22-P1-07 / R23-P1-04：抢占计数器在场
// 标记仅当完成合法前后增量计算时随快照上报（首轮、缺失或回归首轮为 false）。
func TestComputeAIMetricsFromPromPreemptValid(t *testing.T) {
	aiPromMu.Lock()
	aiPromState = make(map[string]promSampleState)
	aiPromMu.Unlock()

	t0 := time.Now()
	raw1 := ParseAIPrometheusMetrics("vllm:num_preemptions_total 100\nvllm:num_requests_running 1\n")
	snap1 := computeAIMetricsFromProm("svc-preempt-valid", raw1, t0)
	if snap1 == nil || snap1.PreemptValid {
		t.Fatalf("R23-P1-04: first scrape without delta must not flag PreemptValid: %+v", snap1)
	}
	raw1b := ParseAIPrometheusMetrics("vllm:num_preemptions_total 100\nvllm:num_requests_running 1\n")
	snap1b := computeAIMetricsFromProm("svc-preempt-valid", raw1b, t0.Add(60*time.Second))
	if snap1b == nil || !snap1b.PreemptValid || snap1b.PreemptionsDelta != 0 {
		t.Fatalf("two consecutive scrapes with 0 delta must flag PreemptValid: %+v", snap1b)
	}
	raw2 := ParseAIPrometheusMetrics("vllm:num_requests_running 1\n")
	snap2 := computeAIMetricsFromProm("svc-preempt-valid", raw2, t0.Add(120*time.Second))
	if snap2 == nil || snap2.PreemptValid || snap2.PreemptionTotal != 100 {
		t.Fatalf("missing preemption counter must backfill PreemptionTotal=100 without PreemptValid: %+v", snap2)
	}
	raw3 := ParseAIPrometheusMetrics("vllm:num_preemptions_total 100\nvllm:num_requests_running 1\n")
	snap3 := computeAIMetricsFromProm("svc-preempt-valid", raw3, t0.Add(180*time.Second))
	if snap3 == nil || snap3.PreemptValid || snap3.PreemptionsDelta != 0 {
		t.Fatalf("R23-P1-04: returning unchanged preemption counter after missing scrape must not spike 100 or flag PreemptValid: %+v", snap3)
	}
	raw4 := ParseAIPrometheusMetrics("vllm:num_preemptions_total 102\nvllm:num_requests_running 1\n")
	snap4 := computeAIMetricsFromProm("svc-preempt-valid", raw4, t0.Add(240*time.Second))
	if snap4 == nil || !snap4.PreemptValid || snap4.PreemptionsDelta != 2 {
		t.Fatalf("expected PreemptValid=true and delta=2 after both scrapes parsed: %+v", snap4)
	}
}
