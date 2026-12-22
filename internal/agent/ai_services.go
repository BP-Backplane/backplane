package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

type promSampleState struct {
	at  time.Time
	raw PromRawMetrics
}

var (
	aiPromMu    sync.Mutex
	aiPromState = make(map[string]promSampleState)
)

// aiPromWindowCount computes the current-scrape-window observation count of a cumulative
// histogram counter (e.g. TTFT/E2E/TPOT request counts): the delta since the prior scrape,
// or the new value alone on counter reset (engine restart). observed reports whether the
// counter was present at all — a missing counter leaves the snapshot's window-count pointer
// nil so Master can distinguish "legacy Agent without per-window counts" (equal per-service
// weight fallback) from an explicit current-window 0 (idle service, weight 0).
func aiPromWindowCount(cur, prev float64) (n int, observed bool) {
	if cur <= 0 && prev <= 0 {
		return 0, false
	}
	d := cur - prev
	if d < 0 {
		d = cur // reset: take the new value alone, never negative
	}
	if d <= 0 {
		return 0, true
	}
	return int(d + 0.5), true
}

// aiPromCounterDelta computes a counter delta tolerant of counter resets (engine restarts):
// a regression (cur < prev) yields the new value as delta and flags a reset so callers
// never emit negative throughput or artificial spikes.
func aiPromCounterDelta(cur, prev float64) (delta float64, reset bool) {
	if cur >= prev {
		return cur - prev, false
	}
	return cur, true
}

func aiPromParsedCounterDelta(cur, prev float64, curParsed, prevParsed bool) (delta float64, valid, reset bool) {
	if !curParsed || !prevParsed {
		return 0, false, false
	}
	delta, reset = aiPromCounterDelta(cur, prev)
	return delta, true, reset
}

// computeAIMetricsFromProm translates a Prometheus scrape into an AIMetricsSnapshot,
// deriving live tok/s and average TTFT/E2E latency from counter deltas since the prior scrape.
func computeAIMetricsFromProm(serviceKey string, raw PromRawMetrics, now time.Time) *protocol.AIMetricsSnapshot {
	if !raw.MatchedAnyMetric {
		return nil
	}
	snap := &protocol.AIMetricsSnapshot{
		RequestsRunning:       int(raw.RequestsRunning + 0.5),
		RequestsWaiting:       int(raw.RequestsWaiting + 0.5),
		PromptTokensTotal:     raw.PromptTokens,
		GenerationTokensTotal: raw.GenTokens,
		HasPrometheusMetrics:  true,
		SampleValid:           true,
		// R21-P1-04/05：指标在场标记随快照上报——waiting 计数 gauge 解析到（含 0）
		// 即 WaitingValid；GenToksValid 与 PreemptValid 仅当完成合法窗口增量计算时
		// 置位（R23-P1-03/04：首轮、缺失 scrape 或超时窗口不得置 true）。
		WaitingValid: raw.RequestsWaitingParsed,
	}
	if raw.KVCacheCount > 0 {
		snap.KVCacheUsagePct = raw.KVCacheSum / float64(raw.KVCacheCount)
	}
	if raw.SpecDrafted > 0 {
		snap.SpecAcceptRatePct = (raw.SpecAccepted / raw.SpecDrafted) * 100.0
	}
	if raw.PrefixCacheQueries > 0 && raw.PrefixCacheHits >= 0 {
		rate := (raw.PrefixCacheHits / raw.PrefixCacheQueries) * 100.0
		if rate > 100 {
			rate = 100
		}
		snap.PrefixCacheHitRatePct = rate
	} else if raw.CacheHitRatioCount > 0 && raw.CacheHitRatioSum >= 0 {
		rate := (raw.CacheHitRatioSum / raw.CacheHitRatioCount) * 100.0
		if rate > 100 {
			rate = 100
		}
		snap.PrefixCacheHitRatePct = rate
	}
	if raw.RequestsTotal > 0 || raw.GatewayCountersParsed {
		snap.RequestsTotal = raw.RequestsTotal
		snap.RequestErrorsTotal = raw.RequestErrorsTotal
		snap.GatewayCountersValid = raw.GatewayCountersParsed
		if raw.RequestErrorsTotal > 0 {
			snap.ErrorRatePct = (raw.RequestErrorsTotal / raw.RequestsTotal) * 100.0
		}
	}
	if raw.QueueTimeCount > 0 && raw.QueueTimeSum > 0 {
		snap.AvgQueueTimeMs = (raw.QueueTimeSum / raw.QueueTimeCount) * 1000.0
	}
	if raw.KVOffloadTokens > 0 {
		snap.KVOffloadTokensTotal = raw.KVOffloadTokens
	}
	if raw.Preemptions > 0 {
		snap.PreemptionTotal = raw.Preemptions
	}

	aiPromMu.Lock()
	prev, hadPrev := aiPromState[serviceKey]
	nextRaw := raw
	if hadPrev {
		// R22-P1-06 / R23-P1-04：单次 scrape 缺失累计计数器时保留上一轮累计值，
		// 但各自 *Parsed 标记保持 false，下一次计数器回归时不计算跨缺失增量，
		// 避免把历史累计当成单周期增量尖刺。
		if !nextRaw.GenTokensParsed && prev.raw.GenTokensParsed {
			nextRaw.GenTokens = prev.raw.GenTokens
		}
		if !nextRaw.PreemptionsParsed && prev.raw.PreemptionsParsed {
			nextRaw.Preemptions = prev.raw.Preemptions
		}
	}
	aiPromState[serviceKey] = promSampleState{at: now, raw: nextRaw}
	aiPromMu.Unlock()

	if !raw.GenTokensParsed && hadPrev {
		snap.GenerationTokensTotal = prev.raw.GenTokens
	}
	if !raw.PreemptionsParsed && hadPrev && prev.raw.Preemptions > 0 {
		snap.PreemptionTotal = prev.raw.Preemptions
	}

	if hadPrev {
		dt := now.Sub(prev.at).Seconds()
		if dt >= 1.0 && dt <= 300.0 {
			if dGen, genValid, genReset := aiPromParsedCounterDelta(raw.GenTokens, prev.raw.GenTokens, raw.GenTokensParsed, prev.raw.GenTokensParsed); genValid {
				snap.GenToksPerSec = dGen / dt
				snap.GenToksValid = true
				if genReset {
					snap.CounterResetDetected = true
				}
			}
			dPrompt, promptReset := aiPromCounterDelta(raw.PromptTokens, prev.raw.PromptTokens)
			snap.PromptToksPerSec = dPrompt / dt
			if promptReset {
				snap.CounterResetDetected = true
			}
			if dPre, preValid, preReset := aiPromParsedCounterDelta(raw.Preemptions, prev.raw.Preemptions, raw.PreemptionsParsed, prev.raw.PreemptionsParsed); preValid {
				snap.PreemptionsDelta = dPre
				snap.PreemptValid = true
				if preReset {
					snap.CounterResetDetected = true
				}
			}
			// 当前窗口观测标记（P1-09a）：histogram 计数器可用时，无论窗口内是否有
			// 新增请求都显式报告窗口计数（0 新增 = idle，Master 加权均值剔除该服务，
			// 绝不回退 lifetime 均值）。仅当计数器完全缺失（legacy/引擎未暴露）时
			// 保持 nil。窗口无新增请求时 Avg* 回退 lifetime 值，但窗口计数为 0，
			// 语义由指针区分：0 是当前窗口真实观测，lifetime 只是兜底展示。
			if raw.TTFTCount > 0 || prev.raw.TTFTCount > 0 {
				ttftWindow, ttftObserved := aiPromWindowCount(raw.TTFTCount, prev.raw.TTFTCount)
				if ttftObserved {
					c := ttftWindow
					snap.TTFTSampleCount = &c
				}
				if ttftWindow > 0 {
					if dSum := raw.TTFTSum - prev.raw.TTFTSum; dSum >= 0 {
						snap.AvgTTFTMs = (dSum / float64(ttftWindow)) * 1000.0
					}
				}
			}
			if raw.E2ECount > 0 || prev.raw.E2ECount > 0 {
				e2eWindow, e2eObserved := aiPromWindowCount(raw.E2ECount, prev.raw.E2ECount)
				if e2eObserved && e2eWindow > 0 {
					if dSum := raw.E2ESum - prev.raw.E2ESum; dSum >= 0 {
						snap.AvgE2EMs = (dSum / float64(e2eWindow)) * 1000.0
					}
				}
			}
			if raw.TPOTCount > 0 || prev.raw.TPOTCount > 0 {
				tpotWindow, tpotObserved := aiPromWindowCount(raw.TPOTCount, prev.raw.TPOTCount)
				if tpotObserved {
					c := tpotWindow
					snap.TPOTSampleCount = &c
				}
				if tpotWindow > 0 {
					if dSum := raw.TPOTSum - prev.raw.TPOTSum; dSum >= 0 {
						snap.AvgTPOTMs = (dSum / float64(tpotWindow)) * 1000.0
					}
				}
			}
			if dCnt := raw.PrefillTimeCount - prev.raw.PrefillTimeCount; dCnt > 0 {
				if dSum := raw.PrefillTimeSum - prev.raw.PrefillTimeSum; dSum >= 0 {
					snap.AvgPrefillMs = (dSum / dCnt) * 1000.0
				}
			} else if dCnt < 0 {
				snap.CounterResetDetected = true
			}
			if raw.QueueTimeCount < prev.raw.QueueTimeCount {
				snap.CounterResetDetected = true
			}
		}
	}
	if snap.AvgTTFTMs == 0 && raw.TTFTCount > 0 && raw.TTFTSum > 0 {
		snap.AvgTTFTMs = (raw.TTFTSum / raw.TTFTCount) * 1000.0
		if snap.TTFTSampleCount == nil {
			c := int(raw.TTFTCount + 0.5)
			snap.TTFTSampleCount = &c
		}
	}
	if snap.AvgE2EMs == 0 && raw.E2ECount > 0 && raw.E2ESum > 0 {
		snap.AvgE2EMs = (raw.E2ESum / raw.E2ECount) * 1000.0
	}
	if snap.AvgTPOTMs == 0 && raw.TPOTCount > 0 && raw.TPOTSum > 0 {
		snap.AvgTPOTMs = (raw.TPOTSum / raw.TPOTCount) * 1000.0
		if snap.TPOTSampleCount == nil {
			c := int(raw.TPOTCount + 0.5)
			snap.TPOTSampleCount = &c
		}
	}
	if snap.AvgPrefillMs == 0 && raw.PrefillTimeCount > 0 && raw.PrefillTimeSum > 0 {
		snap.AvgPrefillMs = (raw.PrefillTimeSum / raw.PrefillTimeCount) * 1000.0
	}
	// TPOT fallback when the engine exposes no time_per_output_token histogram:
	// approximate per-output-token decode time as (E2E - TTFT) / observed generation tokens
	// in this scrape window (delta-based when available, lifetime average otherwise).
	if snap.AvgTPOTMs == 0 && !snap.TPOTApprox && snap.AvgE2EMs > 0 && raw.GenTokens > 0 {
		genTokens := raw.GenTokens
		if hadPrev && raw.GenTokens >= prev.raw.GenTokens && raw.GenTokens-prev.raw.GenTokens > 0 {
			genTokens = raw.GenTokens - prev.raw.GenTokens
		}
		decodeMs := snap.AvgE2EMs - snap.AvgTTFTMs
		if decodeMs > 0 {
			snap.AvgTPOTMs = decodeMs / genTokens
			snap.TPOTApprox = true
		}
	}
	return snap
}

func aiHTTPGet(ctx context.Context, url, apiKey string, timeout time.Duration) ([]byte, int, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return body, resp.StatusCode, err
}

// enrichAIServiceFromHTTP probes an inference service's local HTTP API to populate live models,
// health status, and Prometheus /metrics telemetry.
func enrichAIServiceFromHTTP(ctx context.Context, svc *protocol.AIServiceRecord, apiKey string) {
	if svc.Endpoint == "" || svc.APIType == "" || svc.APIType == "none" {
		return
	}
	base := strings.TrimRight(svc.Endpoint, "/")
	now := time.Now()

	switch svc.APIType {
	case "ollama":
		tagsBody, tagsCode, tagsErr := aiHTTPGet(ctx, base+"/api/tags", apiKey, 2500*time.Millisecond)
		psBody, psCode, _ := aiHTTPGet(ctx, base+"/api/ps", apiKey, 2500*time.Millisecond)
		if tagsErr == nil && tagsCode == http.StatusOK {
			svc.Status = "healthy"
			svc.Models = ParseOllamaModels(tagsBody, psBody)
			if psCode == http.StatusOK {
				var totalVRAM uint64
				for _, m := range svc.Models {
					if m.Loaded {
						totalVRAM += m.VRAMBytes
					}
				}
				if svc.VRAMUsedMB == 0 && totalVRAM > 0 {
					svc.VRAMUsedMB = totalVRAM / (1024 * 1024)
				}
			}
		} else if svc.Source == "manual" {
			svc.Status = "error"
			if tagsErr != nil {
				svc.Error = tagsErr.Error()
			} else {
				svc.Error = fmt.Sprintf("HTTP %d", tagsCode)
			}
		}

	case "comfyui":
		qBody, qCode, qErr := aiHTTPGet(ctx, base+"/queue", apiKey, 2500*time.Millisecond)
		if qErr == nil && qCode == http.StatusOK {
			if running, pending, ok := ParseComfyUIQueue(qBody); ok {
				svc.Status = "healthy"
				svc.Metrics = &protocol.AIMetricsSnapshot{
					RequestsRunning: running,
					RequestsWaiting: pending,
					QueueRunning:    running,
					QueuePending:    pending,
					WaitingValid:    true,
				}
			}
		} else if svc.Source == "manual" {
			svc.Status = "error"
			if qErr != nil {
				svc.Error = qErr.Error()
			} else {
				svc.Error = fmt.Sprintf("HTTP %d", qCode)
			}
		}

	case "triton":
		_, rCode, rErr := aiHTTPGet(ctx, base+"/v2/health/ready", apiKey, 2500*time.Millisecond)
		if rErr == nil && rCode == http.StatusOK {
			svc.Status = "healthy"
		} else if svc.Source == "manual" {
			svc.Status = "error"
			if rErr != nil {
				svc.Error = rErr.Error()
			} else {
				svc.Error = fmt.Sprintf("HTTP %d", rCode)
			}
		}
		if mBody, mCode, mErr := aiHTTPGet(ctx, base+"/metrics", apiKey, 2500*time.Millisecond); mErr == nil && mCode == http.StatusOK {
			raw := ParseAIPrometheusMetrics(string(mBody))
			if snap := computeAIMetricsFromProm(svc.ID, raw, now); snap != nil {
				svc.Metrics = snap
			}
		}

	case "vllm-pjh":
		enrichVLLMPJHFromHTTP(ctx, svc, base, apiKey, now)

	default: // "openai" (vLLM, SGLang, llama.cpp, Xinference, routers, custom OpenAI)
		modelsBody, mCode, mErr := aiHTTPGet(ctx, base+"/v1/models", apiKey, 2500*time.Millisecond)
		if mErr == nil && mCode == http.StatusOK {
			svc.Status = "healthy"
			if parsed := ParseOpenAIModelsJSON(modelsBody); len(parsed) > 0 {
				svc.Models = parsed
				if svc.MaxModelLen == 0 && parsed[0].MaxModelLen > 0 {
					svc.MaxModelLen = parsed[0].MaxModelLen
				}
			}
		} else {
			// Fallback to /health when /v1/models is auth-gated or warming up.
			if _, hCode, hErr := aiHTTPGet(ctx, base+"/health", apiKey, 2000*time.Millisecond); hErr == nil && hCode == http.StatusOK {
				svc.Status = "healthy"
			} else if svc.Source == "manual" {
				svc.Status = "error"
				if mErr != nil {
					svc.Error = mErr.Error()
				} else {
					svc.Error = fmt.Sprintf("HTTP %d", mCode)
				}
			}
		}

		if promBody, pCode, pErr := aiHTTPGet(ctx, base+"/metrics", apiKey, 2500*time.Millisecond); pErr == nil && pCode == http.StatusOK {
			raw := ParseAIPrometheusMetrics(string(promBody))
			if snap := computeAIMetricsFromProm(svc.ID, raw, now); snap != nil {
				svc.Metrics = snap
			}
		}
	}
}

// runAIBenchmark performs a live streaming inference request against a local/node-reachable AI endpoint
// and returns TTFT (ms), total latency (ms), completion tokens, and throughput (tokens/s).
func runAIBenchmark(ctx context.Context, endpoint, apiType, model, prompt string, maxTokens int, apiKey string) protocol.AIBenchmarkResult {
	base := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if base == "" {
		return protocol.AIBenchmarkResult{OK: false, Error: "缺少推理端点地址"}
	}
	if strings.TrimSpace(prompt) == "" {
		prompt = "请用一句话简短介绍一下你自己。"
	}
	if maxTokens <= 0 {
		maxTokens = 64
	} else if maxTokens > 2048 {
		maxTokens = 2048
	}
	if apiType == "" {
		apiType = "openai"
	}

	res := protocol.AIBenchmarkResult{
		Endpoint: base,
		Model:    model,
		APIType:  apiType,
	}

	// Auto-resolve model name when omitted.
	if res.Model == "" {
		if apiType == "ollama" {
			if body, code, err := aiHTTPGet(ctx, base+"/api/tags", apiKey, 3*time.Second); err == nil && code == http.StatusOK {
				if models := ParseOllamaModels(body, nil); len(models) > 0 {
					res.Model = models[0].Name
				}
			}
		} else {
			if body, code, err := aiHTTPGet(ctx, base+"/v1/models", apiKey, 3*time.Second); err == nil && code == http.StatusOK {
				if models := ParseOpenAIModelsJSON(body); len(models) > 0 {
					res.Model = models[0].ID
				}
			}
		}
	}
	if res.Model == "" {
		res.Error = "未指定模型且无法从端点自动探测模型列表"
		return res
	}

	if apiType == "ollama" {
		return runOllamaBenchmark(ctx, base, res.Model, prompt, maxTokens, apiKey)
	}
	return runOpenAIBenchmark(ctx, base, res.Model, prompt, maxTokens, apiKey)
}

func runOpenAIBenchmark(ctx context.Context, base, model, prompt string, maxTokens int, apiKey string) protocol.AIBenchmarkResult {
	res := protocol.AIBenchmarkResult{
		Endpoint: base,
		Model:    model,
		APIType:  "openai",
	}

	payload := map[string]any{
		"model":          model,
		"messages":       []map[string]string{{"role": "user", "content": prompt}},
		"max_tokens":     maxTokens,
		"temperature":    0.2,
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	}
	bodyBytes, _ := json.Marshal(payload)

	cctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, base+"/v1/chat/completions", bytes.NewReader(bodyBytes))
	if err != nil {
		res.Error = err.Error()
		return res
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	start := time.Now()
	client := &http.Client{Timeout: 40 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	defer func() { _ = resp.Body.Close() }()
	res.HTTPStatus = resp.StatusCode
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		res.Error = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
		return res
	}

	var firstTokenAt time.Time
	var preview strings.Builder
	chunkTokens := 0
	usageTokens := 0

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		if chunk.Usage != nil && chunk.Usage.CompletionTokens > 0 {
			usageTokens = chunk.Usage.CompletionTokens
		}
		if len(chunk.Choices) > 0 {
			deltaText := chunk.Choices[0].Delta.Content
			if deltaText == "" {
				deltaText = chunk.Choices[0].Delta.ReasoningContent
			}
			if deltaText != "" {
				if firstTokenAt.IsZero() {
					firstTokenAt = time.Now()
				}
				chunkTokens++
				if preview.Len() < 16384 {
					preview.WriteString(deltaText)
				}
			}
		}
	}

	totalDur := time.Since(start)
	res.TotalMs = float64(totalDur.Milliseconds())
	if !firstTokenAt.IsZero() {
		res.TTFTMs = float64(firstTokenAt.Sub(start).Milliseconds())
	} else {
		res.TTFTMs = res.TotalMs
	}
	tokens := usageTokens
	if tokens <= 0 {
		tokens = chunkTokens
	}
	res.CompletionTokens = tokens
	genSec := totalDur.Seconds()
	if !firstTokenAt.IsZero() {
		if decodeSec := time.Since(firstTokenAt).Seconds(); decodeSec > 0.01 && tokens > 1 {
			genSec = decodeSec
		}
	}
	if genSec > 0 && tokens > 0 {
		res.ToksPerSec = float64(tokens) / genSec
	}
	res.OutputPreview = strings.TrimSpace(preview.String())
	res.OK = true
	return res
}

func runOllamaBenchmark(ctx context.Context, base, model, prompt string, maxTokens int, apiKey string) protocol.AIBenchmarkResult {
	res := protocol.AIBenchmarkResult{
		Endpoint: base,
		Model:    model,
		APIType:  "ollama",
	}

	payload := map[string]any{
		"model":   model,
		"prompt":  prompt,
		"stream":  true,
		"options": map[string]any{"num_predict": maxTokens, "temperature": 0.2},
	}
	bodyBytes, _ := json.Marshal(payload)

	cctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, base+"/api/generate", bytes.NewReader(bodyBytes))
	if err != nil {
		res.Error = err.Error()
		return res
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	start := time.Now()
	client := &http.Client{Timeout: 40 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	defer func() { _ = resp.Body.Close() }()
	res.HTTPStatus = resp.StatusCode
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		res.Error = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
		return res
	}

	var firstTokenAt time.Time
	var preview strings.Builder
	chunkTokens := 0
	evalCount := 0
	var evalDurNs int64

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var chunk struct {
			Response     string `json:"response"`
			Done         bool   `json:"done"`
			EvalCount    int    `json:"eval_count"`
			EvalDuration int64  `json:"eval_duration"`
		}
		if json.Unmarshal([]byte(line), &chunk) != nil {
			continue
		}
		if chunk.Response != "" {
			if firstTokenAt.IsZero() {
				firstTokenAt = time.Now()
			}
			chunkTokens++
			if preview.Len() < 16384 {
				preview.WriteString(chunk.Response)
			}
		}
		if chunk.Done {
			evalCount = chunk.EvalCount
			evalDurNs = chunk.EvalDuration
		}
	}

	totalDur := time.Since(start)
	res.TotalMs = float64(totalDur.Milliseconds())
	if !firstTokenAt.IsZero() {
		res.TTFTMs = float64(firstTokenAt.Sub(start).Milliseconds())
	} else {
		res.TTFTMs = res.TotalMs
	}
	tokens := evalCount
	if tokens <= 0 {
		tokens = chunkTokens
	}
	res.CompletionTokens = tokens
	if evalCount > 0 && evalDurNs > 0 {
		res.ToksPerSec = float64(evalCount) / (float64(evalDurNs) / 1e9)
	} else if totalDur.Seconds() > 0 && tokens > 0 {
		res.ToksPerSec = float64(tokens) / totalDur.Seconds()
	}
	res.OutputPreview = strings.TrimSpace(preview.String())
	res.OK = true
	return res
}

// runOllamaModelAction invokes Ollama's HTTP API to unload, pull, or delete a model.
func runOllamaModelAction(ctx context.Context, endpoint, action, model string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if base == "" {
		base = "http://127.0.0.1:11434"
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return "", fmt.Errorf("模型名称不能为空")
	}

	var method, path string
	var body map[string]any
	timeout := 30 * time.Second

	switch action {
	case "unload":
		method = http.MethodPost
		path = "/api/generate"
		body = map[string]any{"model": model, "keep_alive": 0}
	case "load":
		method = http.MethodPost
		path = "/api/generate"
		body = map[string]any{"model": model, "keep_alive": "15m"}
		timeout = 90 * time.Second
	case "pull":
		method = http.MethodPost
		path = "/api/pull"
		body = map[string]any{"name": model, "stream": false}
		timeout = 110 * time.Second
	case "delete":
		method = http.MethodDelete
		path = "/api/delete"
		body = map[string]any{"name": model}
	default:
		return "", fmt.Errorf("不支持的 Ollama 模型操作: %s", action)
	}

	raw, _ := json.Marshal(body)
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, method, base+path, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("Ollama 返回 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody))) //nolint:staticcheck // ST1005: 以专有名词 Ollama 开头
	}
	return fmt.Sprintf("Ollama 模型 %s 执行 %s 成功", model, action), nil
}

// probeManualEndpoints appends manually registered AI endpoints (e.g. custom ports or API keys).
func probeManualEndpoints(ctx context.Context, existing []protocol.AIServiceRecord, manuals []protocol.ManualAIEndpoint) []protocol.AIServiceRecord {
	seenEndpoint := make(map[string]int, len(existing))
	for i, s := range existing {
		if s.Endpoint != "" {
			seenEndpoint[strings.TrimRight(s.Endpoint, "/")] = i
		}
	}

	out := existing
	for _, m := range manuals {
		ep := strings.TrimRight(strings.TrimSpace(m.URL), "/")
		if ep == "" {
			continue
		}
		apiType := inferAPITypeFromEngine(m.Engine)
		// If already auto-discovered at same URL and manual supplies APIKey, re-probe with APIKey.
		if idx, ok := seenEndpoint[ep]; ok {
			if m.APIKey != "" {
				enrichAIServiceFromHTTP(ctx, &out[idx], m.APIKey)
			}
			out[idx].ManualID = m.ID
			continue
		}
		rec := protocol.AIServiceRecord{
			ID:       "manual:" + m.ID,
			ManualID: m.ID,
			Name:     m.Name,
			Engine:   m.Engine,
			Role:     "inference",
			Source:   "manual",
			Status:   "running",
			Endpoint: ep,
			APIType:  apiType,
			Capabilities: protocol.AIServiceCapabilities{
				CanBenchmark:    apiType == "openai" || apiType == "ollama" || apiType == "vllm-pjh",
				CanManageModels: apiType == "ollama",
			},
		}
		enrichAIServiceFromHTTP(ctx, &rec, m.APIKey)
		out = append(out, rec)
	}
	return out
}

func inferAPITypeFromEngine(engine string) string {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "vllm-pjh":
		return "vllm-pjh"
	case "ollama":
		return "ollama"
	case "comfyui":
		return "comfyui"
	case "triton":
		return "triton"
	case "training":
		return "none"
	default:
		return "openai"
	}
}

// enrichVLLMPJHFromHTTP probes a pjh456/vllm-ascend-deploy gateway using /v1/models,
// /healthcheck, /monitor/stats, /monitor/backends, /monitor/vllm/{role}/metrics, and /metrics.
func enrichVLLMPJHFromHTTP(ctx context.Context, svc *protocol.AIServiceRecord, base, apiKey string, now time.Time) {
	modelsBody, mCode, mErr := aiHTTPGet(ctx, base+"/v1/models", apiKey, 2500*time.Millisecond)
	if mErr == nil && mCode == http.StatusOK {
		svc.Status = "healthy"
		if parsed := ParseOpenAIModelsJSON(modelsBody); len(parsed) > 0 {
			svc.Models = parsed
			if svc.MaxModelLen == 0 && parsed[0].MaxModelLen > 0 {
				svc.MaxModelLen = parsed[0].MaxModelLen
			}
		}
	} else if _, hCode, hErr := aiHTTPGet(ctx, base+"/healthcheck", apiKey, 2000*time.Millisecond); hErr == nil && hCode == http.StatusOK {
		svc.Status = "healthy"
	}

	gwMon := &protocol.AIGatewayMonitor{}
	var activeFromStats int
	if statsBody, sCode, sErr := aiHTTPGet(ctx, base+"/monitor/stats", apiKey, 2500*time.Millisecond); sErr == nil && sCode == http.StatusOK {
		if stats, ok := ParseVLLMPJHMonitorStats(statsBody); ok {
			if svc.Status != "healthy" {
				svc.Status = "healthy"
			}
			activeFromStats = stats.Registry.Active
			gwMon.Mode = stats.Mode
			gwMon.ActiveCount = stats.Registry.Active
			if len(stats.Backends) > 0 {
				gwMon.BackendsReady = make(map[string]bool, len(stats.Backends))
				for k, v := range stats.Backends {
					gwMon.BackendsReady[k] = v
				}
			}
			switch stats.Mode {
			case "pd":
				svc.Role = "router"
			case "single":
				svc.Role = "inference"
			}
		}
	} else if svc.Status != "healthy" && svc.Source == "manual" {
		svc.Status = "error"
		if mErr != nil {
			svc.Error = mErr.Error()
		} else if sErr != nil {
			svc.Error = sErr.Error()
		} else {
			svc.Error = fmt.Sprintf("HTTP %d", mCode)
		}
	}

	var merged PromRawMetrics
	if bBody, bCode, bErr := aiHTTPGet(ctx, base+"/monitor/backends", apiKey, 2500*time.Millisecond); bErr == nil && bCode == http.StatusOK {
		if mode, backends, ok := ParseVLLMPJHMonitorBackends(bBody); ok {
			if gwMon.Mode == "" {
				gwMon.Mode = mode
			}
			switch mode {
			case "pd":
				svc.Role = "router"
			case "single":
				svc.Role = "inference"
			}
			if len(backends) > 0 && gwMon.BackendsReady == nil {
				gwMon.BackendsReady = make(map[string]bool, len(backends))
			}
			for _, b := range backends {
				if b.Role != "" {
					gwMon.BackendsReady[b.Role] = b.Ready
				}
				if !b.Ready || !isSafeRelativeMonitorPath(b.MetricsPath) {
					continue
				}
				if promBody, pCode, pErr := aiHTTPGet(ctx, base+b.MetricsPath, apiKey, 2500*time.Millisecond); pErr == nil && pCode == http.StatusOK {
					MergeAIRawPromMetrics(&merged, ParseAIPrometheusMetrics(string(promBody)))
				}
			}
		}
	}

	if gwBody, gCode, gErr := aiHTTPGet(ctx, base+"/metrics", apiKey, 2500*time.Millisecond); gErr == nil && gCode == http.StatusOK {
		gw := ParseVLLMPJHGatewayProm(string(gwBody))
		if gw.MatchedAnyMetric {
			if len(gw.BackendsReady) > 0 && gwMon.BackendsReady == nil {
				gwMon.BackendsReady = gw.BackendsReady
			}
			if !merged.MatchedAnyMetric {
				merged = gw
			} else {
				if merged.RequestsRunning == 0 && gw.RequestsRunning > 0 {
					merged.RequestsRunning = gw.RequestsRunning
				}
				if merged.TTFTCount == 0 && gw.TTFTCount > 0 {
					merged.TTFTSum = gw.TTFTSum
					merged.TTFTCount = gw.TTFTCount
				}
				if merged.E2ECount == 0 && gw.E2ECount > 0 {
					merged.E2ESum = gw.E2ESum
					merged.E2ECount = gw.E2ECount
				}
				if merged.PrefillTimeCount == 0 && gw.PrefillTimeCount > 0 {
					merged.PrefillTimeSum = gw.PrefillTimeSum
					merged.PrefillTimeCount = gw.PrefillTimeCount
				}
				if merged.PromptTokens == 0 && gw.PromptTokens > 0 {
					merged.PromptTokens = gw.PromptTokens
				}
				if merged.GenTokens == 0 && gw.GenTokens > 0 {
					merged.GenTokens = gw.GenTokens
				}
				// R22-P1-05：backend/gateway 混合合并同样传播 generation
				// 计数器在场标记，否则 gateway 来源的计数器丢失 GenToksValid。
				if gw.GenTokensParsed {
					merged.GenTokensParsed = true
				}
				if merged.PrefixCacheQueries == 0 && merged.CacheHitRatioCount == 0 && gw.CacheHitRatioCount > 0 {
					merged.CacheHitRatioSum = gw.CacheHitRatioSum
					merged.CacheHitRatioCount = gw.CacheHitRatioCount
				}
				if gw.RequestsTotal > 0 {
					merged.RequestsTotal = gw.RequestsTotal
					merged.RequestErrorsTotal = gw.RequestErrorsTotal
				}
				if gw.GatewayCountersParsed {
					merged.GatewayCountersParsed = true
				}
			}
		}
	}

	if aBody, aCode, aErr := aiHTTPGet(ctx, base+"/monitor/active", apiKey, 2000*time.Millisecond); aErr == nil && aCode == http.StatusOK {
		if aMode, aCount, byAPI, ok := ParseVLLMPJHMonitorActive(aBody); ok {
			if gwMon.Mode == "" {
				gwMon.Mode = aMode
			}
			gwMon.ActiveCount = aCount
			if len(byAPI) > 0 {
				gwMon.ActiveByAPI = byAPI
			}
		}
	}

	if rBody, rCode, rErr := aiHTTPGet(ctx, base+"/monitor/requests?limit=100", apiKey, 2500*time.Millisecond); rErr == nil && rCode == http.StatusOK {
		if recent, ips, observations, ok := ParseVLLMPJHMonitorRequests(rBody, 10, 32); ok {
			gwMon.RecentRequests = recent
			gwMon.ClientIPs = ips
			gwMon.IPObservations = observations
		}
	}

	if svc.Status == "healthy" && len(gwMon.BackendsReady) > 0 {
		for _, ready := range gwMon.BackendsReady {
			if !ready {
				svc.Status = "degraded"
				break
			}
		}
	}
	if gwMon.Mode != "" || gwMon.ActiveCount > 0 || len(gwMon.BackendsReady) > 0 || len(gwMon.RecentRequests) > 0 || len(gwMon.ClientIPs) > 0 || len(gwMon.IPObservations) > 0 {
		svc.Gateway = gwMon
	}

	if !merged.MatchedAnyMetric && activeFromStats > 0 {
		merged.MatchedAnyMetric = true
		merged.RequestsRunning = float64(activeFromStats)
	}
	if merged.MatchedAnyMetric {
		if snap := computeAIMetricsFromProm(svc.ID, merged, now); snap != nil {
			svc.Metrics = snap
		}
	}
}

func isSafeRelativeMonitorPath(p string) bool {
	p = strings.TrimSpace(p)
	return strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "//") && !strings.Contains(p, "..") && !strings.ContainsAny(p, " \r\n\t")
}
