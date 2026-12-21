package agent

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

var (
	promLineRe   = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{[^}]*\})?\s+([-+]?(?:\d+\.?\d*|\.\d+)(?:[eE][-+]?\d+)?|NaN|\+Inf|-Inf)`)
	ansiCleanRe  = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	flagPortRe   = regexp.MustCompile(`(?:--port|-p)(?:=|\s+)(\d+)`)
	flagTPRe     = regexp.MustCompile(`(?:--tensor-parallel-size|--tp-size|-tp)(?:=|\s+)(\d+)`)
	flagMaxLenRe = regexp.MustCompile(`(?:--max-model-len|--context-length|-c)(?:=|\s+)(\d+)`)
	flagServedRe = regexp.MustCompile(`--served-model-name(?:=|\s+)([^\s"']+)`)
)

// ParseNvidiaComputeApps parses `nvidia-smi --query-compute-apps=pid,gpu_uuid,gpu_name,process_name,used_memory --format=csv,noheader,nounits`
// using an optional uuidToIndex map obtained from `nvidia-smi --query-gpu=index,uuid --format=csv,noheader`.
func ParseNvidiaComputeApps(output string, uuidToIndex map[string]int) []protocol.AIGPUProcess {
	var out []protocol.AIGPUProcess
	for _, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(strings.ToLower(line), "pid,") || strings.Contains(line, "No running processes") {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 5 {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(parts[0]))
		if err != nil || pid <= 0 {
			continue
		}
		uuid := strings.TrimSpace(parts[1])
		idx := 0
		if uuidToIndex != nil {
			if mapped, ok := uuidToIndex[uuid]; ok {
				idx = mapped
			}
		}
		procName := filepath.Base(strings.TrimSpace(parts[3]))
		memMB := parseUintPrefix(strings.TrimSpace(parts[4]))
		out = append(out, protocol.AIGPUProcess{
			Vendor:      "nvidia",
			GPUIndex:    idx,
			PID:         pid,
			ProcessName: procName,
			VRAMUsedMB:  memMB,
		})
	}
	return out
}

// ParseNvidiaUUIDIndexMap parses `nvidia-smi --query-gpu=index,uuid --format=csv,noheader`.
func ParseNvidiaUUIDIndexMap(output string) map[string]int {
	m := make(map[string]int)
	for _, raw := range strings.Split(output, "\n") {
		parts := strings.Split(strings.TrimSpace(raw), ",")
		if len(parts) < 2 {
			continue
		}
		idx, err := strconv.Atoi(strings.TrimSpace(parts[0]))
		if err != nil {
			continue
		}
		uuid := strings.TrimSpace(parts[1])
		if uuid != "" {
			m[uuid] = idx
		}
	}
	return m
}

// ParseMetaXShowProcess parses `mx-smi --show-process` output:
// |  0                    32525         python3                      47168          |
func ParseMetaXShowProcess(output string) []protocol.AIGPUProcess {
	var out []protocol.AIGPUProcess
	inTable := false
	for _, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(ansiCleanRe.ReplaceAllString(raw, ""))
		if strings.HasPrefix(line, "|===") {
			inTable = true
			continue
		}
		if strings.HasPrefix(line, "+---") {
			inTable = false
			continue
		}
		if !inTable || !strings.HasPrefix(line, "|") {
			continue
		}
		inner := strings.TrimSpace(strings.Trim(line, "|"))
		fields := strings.Fields(inner)
		if len(fields) < 4 {
			continue
		}
		gpuIdx, err1 := strconv.Atoi(fields[0])
		pid, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil || pid <= 0 {
			continue
		}
		memMB := parseUintPrefix(fields[len(fields)-1])
		procName := strings.Join(fields[2:len(fields)-1], " ")
		out = append(out, protocol.AIGPUProcess{
			Vendor:      "metax",
			GPUIndex:    gpuIdx,
			PID:         pid,
			ProcessName: filepath.Base(procName),
			VRAMUsedMB:  memMB,
		})
	}
	return out
}

// ParseNPUSMIProcesses parses the bottom process table of Huawei `npu-smi info`:
// | 0       0                 | 1531983       | VLLMWorker_TP      | 28050                 | NA                      |
func ParseNPUSMIProcesses(output string) []protocol.AIGPUProcess {
	var out []protocol.AIGPUProcess
	inProcSection := false
	for _, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(ansiCleanRe.ReplaceAllString(raw, ""))
		if strings.Contains(line, "Process id") && strings.Contains(line, "Process name") {
			inProcSection = true
			continue
		}
		if !inProcSection || !strings.HasPrefix(line, "|") || !strings.HasSuffix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) < 4 {
			continue
		}
		c0 := strings.Fields(cells[0])
		if len(c0) == 0 {
			continue
		}
		npuIdx, err1 := strconv.Atoi(c0[0])
		pid, err2 := strconv.Atoi(strings.TrimSpace(cells[1]))
		if err1 != nil || err2 != nil || pid <= 0 {
			continue
		}
		procName := strings.TrimSpace(cells[2])
		memMB := parseUintPrefix(strings.TrimSpace(cells[3]))
		out = append(out, protocol.AIGPUProcess{
			Vendor:      "huawei",
			GPUIndex:    npuIdx,
			PID:         pid,
			ProcessName: procName,
			VRAMUsedMB:  memMB,
		})
	}
	return out
}

// PromRawMetrics holds aggregated Prometheus counters/gauges scraped from an AI inference engine.
type PromRawMetrics struct {
	RequestsRunning  float64
	RequestsWaiting  float64
	KVCacheSum       float64
	KVCacheCount     int
	PromptTokens     float64
	GenTokens        float64
	TTFTSum          float64
	TTFTCount        float64
	E2ESum           float64
	E2ECount         float64
	SpecAccepted     float64
	SpecDrafted      float64
	MatchedAnyMetric bool
	// RequestsWaitingParsed is set whenever a queue-waiting gauge line
	// (num_requests_waiting / num_queue_reqs / requests_deferred) was parsed,
	// including when its value is zero. Master distinguishes "waiting observed
	// at zero" from "gauge absent, RequestsWaiting is an unverifiable default 0".
	RequestsWaitingParsed bool
	// GenTokensParsed is set whenever a cumulative generation-token counter
	// (generation_tokens_total / tokens_predicted_total) was parsed, including
	// zero values. An unchanged counter yields a measured 0 tok/s rate, which
	// Master's throughput denominator counts as an observed interval.
	GenTokensParsed bool
	// TPOTSum/TPOTCount come from time_per_output_token_seconds sum/count (vLLM/SGLang).
	TPOTSum   float64
	TPOTCount float64
	// PrefixCacheQueries/PrefixCacheHits come from prefix_cache_queries_total/hits_total
	// (vllm:prefix_cache_* or sglang:prefix_cache_*).
	PrefixCacheQueries float64
	PrefixCacheHits    float64
	// QueueTimeSum/QueueTimeCount come from queue_time_seconds sum/count (vllm:queue_time_seconds_*).
	QueueTimeSum   float64
	QueueTimeCount float64
	// KVOffloadTokens is the sum of every `*_offload_tokens_total` / `kv_cache_offload*` counter
	// (external KV connector offload volume, e.g. Mooncake/LMCache/NIXL-style metrics).
	KVOffloadTokens float64
	// Preemptions is the sum of preemption counters (vllm:num_preemptions_total / sglang:num_preemptions).
	Preemptions float64
	// PreemptionsParsed is set whenever a preemption counter line was parsed,
	// including an observed zero. Master's preemption regression recovery
	// requires fresh preemption evidence; a disappearing counter (parsed=false)
	// must not resolve an active alert.
	PreemptionsParsed bool
	// PrefillTimeSum/PrefillTimeCount come from vllm:request_prefill_time_seconds sum/count
	// (IPL: input prefill latency). Engines without the histogram leave them at 0.
	PrefillTimeSum   float64
	PrefillTimeCount float64

	// Gateway-level request/error/cache-hit-ratio/readiness metrics (vllm-pjh).
	RequestsTotal      float64
	RequestErrorsTotal float64
	CacheHitRatioSum   float64
	CacheHitRatioCount float64
	BackendsReady      map[string]bool
	// GatewayCountersParsed is set whenever pd_proxy_requests_total was parsed,
	// including when its value is zero (idle gateway). Master relies on it to
	// distinguish "gateway counters observed at zero" from "no gateway data".
	GatewayCountersParsed bool
}

// ParseAIPrometheusMetrics parses text-exposition `/metrics` from vLLM, SGLang, llama.cpp, or Triton.
func ParseAIPrometheusMetrics(body string) PromRawMetrics {
	var m PromRawMetrics
	for _, raw := range strings.Split(body, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		match := promLineRe.FindStringSubmatch(line)
		if len(match) != 3 {
			continue
		}
		name := match[1]
		val, err := strconv.ParseFloat(match[2], 64)
		if err != nil {
			continue
		}
		switch name {
		case "vllm:num_requests_running", "sglang:num_running_reqs", "llamacpp:requests_processing":
			m.RequestsRunning += val
			m.MatchedAnyMetric = true
		case "vllm:num_requests_waiting", "sglang:num_queue_reqs", "llamacpp:requests_deferred":
			m.RequestsWaiting += val
			m.RequestsWaitingParsed = true
			m.MatchedAnyMetric = true
		case "vllm:gpu_cache_usage_perc", "vllm:kv_cache_usage_perc", "sglang:token_usage", "llamacpp:kv_cache_usage_ratio":
			// vLLM/SGLang/llama.cpp expose ratio in [0, 1]; normalize to percentage [0, 100].
			pct := val
			if pct <= 1.0 && pct >= 0 {
				pct *= 100.0
			}
			m.KVCacheSum += pct
			m.KVCacheCount++
			m.MatchedAnyMetric = true
		case "vllm:prompt_tokens_total", "sglang:prompt_tokens_total", "llamacpp:prompt_tokens_total":
			m.PromptTokens += val
			m.MatchedAnyMetric = true
		case "vllm:generation_tokens_total", "sglang:generation_tokens_total", "llamacpp:tokens_predicted_total":
			m.GenTokens += val
			m.GenTokensParsed = true
			m.MatchedAnyMetric = true
		case "vllm:time_to_first_token_seconds_sum", "sglang:time_to_first_token_seconds_sum":
			m.TTFTSum += val
			m.MatchedAnyMetric = true
		case "vllm:time_to_first_token_seconds_count", "sglang:time_to_first_token_seconds_count":
			m.TTFTCount += val
			m.MatchedAnyMetric = true
		case "vllm:e2e_request_latency_seconds_sum", "sglang:e2e_request_latency_seconds_sum":
			m.E2ESum += val
			m.MatchedAnyMetric = true
		case "vllm:e2e_request_latency_seconds_count", "sglang:e2e_request_latency_seconds_count":
			m.E2ECount += val
			m.MatchedAnyMetric = true
		case "vllm:spec_decode_num_accepted_tokens_total":
			m.SpecAccepted += val
			m.MatchedAnyMetric = true
		case "vllm:spec_decode_num_draft_tokens_total":
			m.SpecDrafted += val
			m.MatchedAnyMetric = true
		case "vllm:time_per_output_token_seconds_sum", "sglang:time_per_output_token_seconds_sum":
			m.TPOTSum += val
			m.MatchedAnyMetric = true
		case "vllm:time_per_output_token_seconds_count", "sglang:time_per_output_token_seconds_count":
			m.TPOTCount += val
			m.MatchedAnyMetric = true
		case "vllm:prefix_cache_queries_total", "sglang:prefix_cache_queries_total":
			m.PrefixCacheQueries += val
			m.MatchedAnyMetric = true
		case "vllm:prefix_cache_hits_total", "sglang:prefix_cache_hits_total":
			m.PrefixCacheHits += val
			m.MatchedAnyMetric = true
		case "vllm:queue_time_seconds_sum":
			m.QueueTimeSum += val
			m.MatchedAnyMetric = true
		case "vllm:queue_time_seconds_count":
			m.QueueTimeCount += val
			m.MatchedAnyMetric = true
		case "vllm:num_preemptions_total", "sglang:num_preemptions":
			m.Preemptions += val
			m.PreemptionsParsed = true
			m.MatchedAnyMetric = true
		case "vllm:request_prefill_time_seconds_sum":
			m.PrefillTimeSum += val
			m.MatchedAnyMetric = true
		case "vllm:request_prefill_time_seconds_count":
			m.PrefillTimeCount += val
			m.MatchedAnyMetric = true
		case "nv_inference_request_success":
			m.MatchedAnyMetric = true
		}
		// External KV offload: accept any counter whose name contains "offload" and ends with
		// "_total" (vllm:v1/kv_cache_external_offload_tokens_total, connector-specific *_offload_*_total, ...).
		if strings.Contains(name, "offload") && strings.HasSuffix(name, "_total") {
			m.KVOffloadTokens += val
			m.MatchedAnyMetric = true
		}
	}
	return m
}

// promLabelValue extracts a quoted Prometheus label value (e.g. status="200") from a metric line.
func promLabelValue(line, key string) string {
	b := strings.IndexByte(line, '{')
	e := strings.IndexByte(line, '}')
	if b < 0 || e <= b {
		return ""
	}
	labels := line[b+1 : e]
	pat := key + `="`
	idx := strings.Index(labels, pat)
	if idx < 0 {
		return ""
	}
	rest := labels[idx+len(pat):]
	end := strings.IndexByte(rest, '"')
	if end < 0 {
		return ""
	}
	return rest[:end]
}

// ParseVLLMPJHGatewayProm parses Prometheus /metrics exposed by pjh456/vllm-ascend-deploy's gateway.
func ParseVLLMPJHGatewayProm(body string) PromRawMetrics {
	var m PromRawMetrics
	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		match := promLineRe.FindStringSubmatch(line)
		if len(match) != 3 {
			continue
		}
		name := match[1]
		val, err := strconv.ParseFloat(match[2], 64)
		if err != nil {
			continue
		}
		switch name {
		case "gateway_active_requests", "pd_proxy_inflight_requests":
			if val > m.RequestsRunning {
				m.RequestsRunning = val
			}
			m.MatchedAnyMetric = true
		case "pd_proxy_ttft_seconds_sum":
			m.TTFTSum += val
			m.MatchedAnyMetric = true
		case "pd_proxy_ttft_seconds_count":
			m.TTFTCount += val
			m.MatchedAnyMetric = true
		case "pd_proxy_request_seconds_sum":
			m.E2ESum += val
			m.MatchedAnyMetric = true
		case "pd_proxy_request_seconds_count":
			m.E2ECount += val
			m.MatchedAnyMetric = true
		case "pd_proxy_prefill_seconds_sum":
			m.PrefillTimeSum += val
			m.MatchedAnyMetric = true
		case "pd_proxy_prefill_seconds_count":
			m.PrefillTimeCount += val
			m.MatchedAnyMetric = true
		case "gateway_prompt_tokens_total":
			m.PromptTokens += val
			m.MatchedAnyMetric = true
		case "gateway_completion_tokens_total":
			m.GenTokens += val
			// R22-P1-05：gateway 累计生成计数器同样携带在场标记，否则
			// vllm-pjh 纯 gateway 服务的快照 GenToksValid=false，零速率区间
			// 被吞吐分母剔除（50% 吞吐回归被摊薄为无发现）。
			m.GenTokensParsed = true
			m.MatchedAnyMetric = true
		case "gateway_cached_tokens_total":
			m.PrefixCacheHits += val
			m.MatchedAnyMetric = true
		case "gateway_cache_hit_ratio_sum":
			m.CacheHitRatioSum += val
			m.MatchedAnyMetric = true
		case "gateway_cache_hit_ratio_count":
			m.CacheHitRatioCount += val
			m.MatchedAnyMetric = true
		case "pd_proxy_requests_total":
			m.RequestsTotal += val
			if code, err := strconv.Atoi(promLabelValue(line, "status")); err == nil && code >= 400 {
				m.RequestErrorsTotal += val
			}
			m.GatewayCountersParsed = true
			m.MatchedAnyMetric = true
		case "pd_proxy_backend_ready":
			if backend := promLabelValue(line, "backend"); backend != "" {
				if m.BackendsReady == nil {
					m.BackendsReady = make(map[string]bool)
				}
				m.BackendsReady[backend] = val > 0.5
				m.MatchedAnyMetric = true
			}
		}
	}
	return m
}

// MergeAIRawPromMetrics combines parsed Prometheus counters/gauges across multiple backend roles
// (e.g. vllm-pjh prefill + decode backends).
func MergeAIRawPromMetrics(dst *PromRawMetrics, src PromRawMetrics) {
	if !src.MatchedAnyMetric {
		return
	}
	dst.MatchedAnyMetric = true
	dst.RequestsRunning += src.RequestsRunning
	dst.RequestsWaiting += src.RequestsWaiting
	dst.KVCacheSum += src.KVCacheSum
	dst.KVCacheCount += src.KVCacheCount
	dst.PromptTokens += src.PromptTokens
	dst.GenTokens += src.GenTokens
	dst.TTFTSum += src.TTFTSum
	dst.TTFTCount += src.TTFTCount
	dst.E2ESum += src.E2ESum
	dst.E2ECount += src.E2ECount
	dst.SpecAccepted += src.SpecAccepted
	dst.SpecDrafted += src.SpecDrafted
	dst.TPOTSum += src.TPOTSum
	dst.TPOTCount += src.TPOTCount
	dst.PrefixCacheQueries += src.PrefixCacheQueries
	dst.PrefixCacheHits += src.PrefixCacheHits
	dst.QueueTimeSum += src.QueueTimeSum
	dst.QueueTimeCount += src.QueueTimeCount
	dst.Preemptions += src.Preemptions
	dst.PrefillTimeSum += src.PrefillTimeSum
	dst.PrefillTimeCount += src.PrefillTimeCount
	dst.KVOffloadTokens += src.KVOffloadTokens
	if src.GatewayCountersParsed {
		dst.GatewayCountersParsed = true
	}
	if src.RequestsWaitingParsed {
		dst.RequestsWaitingParsed = true
	}
	if src.GenTokensParsed {
		dst.GenTokensParsed = true
	}
	if src.PreemptionsParsed {
		dst.PreemptionsParsed = true
	}
}

// VLLMPJHMonitorStats represents the JSON payload returned by GET /monitor/stats.
type VLLMPJHMonitorStats struct {
	Mode     string          `json:"mode"`
	Backends map[string]bool `json:"backends"`
	Registry struct {
		Active    int `json:"active"`
		History   int `json:"history"`
		Events    int `json:"events"`
		Completed int `json:"completed"`
	} `json:"registry"`
}

// VLLMPJHMonitorBackend represents a backend entry from GET /monitor/backends.
type VLLMPJHMonitorBackend struct {
	Role        string `json:"role"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Ready       bool   `json:"ready"`
	MetricsPath string `json:"metrics_path"`
}

// ParseVLLMPJHMonitorStats parses GET /monitor/stats JSON responses.
func ParseVLLMPJHMonitorStats(body []byte) (VLLMPJHMonitorStats, bool) {
	var out VLLMPJHMonitorStats
	if err := json.Unmarshal(body, &out); err != nil {
		return VLLMPJHMonitorStats{}, false
	}
	if out.Mode == "" && len(out.Backends) == 0 {
		return VLLMPJHMonitorStats{}, false
	}
	return out, true
}

// ParseVLLMPJHMonitorBackends parses GET /monitor/backends JSON responses.
func ParseVLLMPJHMonitorBackends(body []byte) (string, []VLLMPJHMonitorBackend, bool) {
	var doc struct {
		Mode     string                  `json:"mode"`
		Backends []VLLMPJHMonitorBackend `json:"backends"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", nil, false
	}
	if doc.Mode == "" && len(doc.Backends) == 0 {
		return "", nil, false
	}
	return doc.Mode, doc.Backends, true
}

// ParseVLLMPJHMonitorActive parses GET /monitor/active JSON responses.
func ParseVLLMPJHMonitorActive(body []byte) (mode string, count int, byAPI map[string]int, ok bool) {
	var doc struct {
		Mode  string         `json:"mode"`
		Count int            `json:"count"`
		ByAPI map[string]int `json:"by_api"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", 0, nil, false
	}
	if doc.Mode == "" && doc.ByAPI == nil {
		return "", 0, nil, false
	}
	return doc.Mode, doc.Count, doc.ByAPI, true
}

// ParseVLLMPJHMonitorRequests parses GET /monitor/requests JSON responses, returning
// recent completed/active samples (capped to recentCap), aggregated per-client-IP stats
// (capped to ipCap), and S2 attribution observations produced from the full bounded
// response before RecentRequests is truncated to UI samples (capped to 128).
func ParseVLLMPJHMonitorRequests(body []byte, recentCap, ipCap int) (recent []protocol.AIGatewayRequestSample, ips []protocol.AIGatewayClientIPStat, observations []protocol.AIGatewayIPObservation, ok bool) {
	var doc struct {
		Requests []struct {
			RequestID        string   `json:"request_id"`
			API              string   `json:"api"`
			Status           int      `json:"status"`
			ErrorCode        *string  `json:"error_code"`
			ClientIP         string   `json:"client_ip"`
			ElapsedMs        *float64 `json:"elapsed_ms"`
			TTFTMs           *float64 `json:"ttft_ms"`
			PrefillMs        *float64 `json:"prefill_ms"`
			DecodeMs         *float64 `json:"decode_ms"`
			PromptTokens     int      `json:"prompt_tokens"`
			CompletionTokens int      `json:"completion_tokens"`
			CachedTokens     int      `json:"cached_tokens"`
			CacheHitRatio    *float64 `json:"cache_hit_ratio"`
			Stream           bool     `json:"stream"`
			StartedAt        float64  `json:"started_at"`
			FinishedAt       *float64 `json:"finished_at"`
		} `json:"requests"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, nil, nil, false
	}
	if recentCap <= 0 {
		recentCap = 10
	}
	if ipCap <= 0 {
		ipCap = 32
	}

	byIP := make(map[string]*protocol.AIGatewayClientIPStat)
	for _, r := range doc.Requests {
		sample := protocol.AIGatewayRequestSample{
			RequestID:        r.RequestID,
			API:              r.API,
			Status:           r.Status,
			ClientIP:         strings.TrimSpace(r.ClientIP),
			PromptTokens:     r.PromptTokens,
			CompletionTokens: r.CompletionTokens,
			CachedTokens:     r.CachedTokens,
			Stream:           r.Stream,
		}
		if r.ErrorCode != nil {
			sample.ErrorCode = *r.ErrorCode
		}
		if r.ElapsedMs != nil {
			sample.ElapsedMs = *r.ElapsedMs
		}
		if r.TTFTMs != nil {
			sample.TTFTMs = *r.TTFTMs
		}
		if r.PrefillMs != nil {
			sample.PrefillMs = *r.PrefillMs
		}
		if r.DecodeMs != nil {
			sample.DecodeMs = *r.DecodeMs
		}
		if r.CacheHitRatio != nil {
			sample.CacheHitRatio = *r.CacheHitRatio
		}
		if r.FinishedAt != nil {
			sample.FinishedAtUnix = *r.FinishedAt
		} else {
			sample.FinishedAtUnix = r.StartedAt
		}
		recent = append(recent, sample)

		// S2 归因观察：从完整有界响应生成（早于 recentCap 截断），Master 按
		// (request ID, 完成时间) 指纹去重；无客户端 IP 的记录对 IP 归因无意义，跳过。
		if sample.ClientIP != "" && len(observations) < 128 {
			observations = append(observations, protocol.AIGatewayIPObservation{
				RequestID:        r.RequestID,
				ClientIP:         sample.ClientIP,
				FinishedAtUnix:   sample.FinishedAtUnix,
				Status:           r.Status,
				PromptTokens:     r.PromptTokens,
				CompletionTokens: r.CompletionTokens,
				// 完成时间缺失时用开始时间顶替（上方回退）：时间桶归因是尽力而为，
				// 显式标记 approximate，Master 据此把序列标为估算。
				Approximate: r.FinishedAt == nil,
			})
		}

		if sample.ClientIP != "" {
			st, exists := byIP[sample.ClientIP]
			if !exists {
				st = &protocol.AIGatewayClientIPStat{IP: sample.ClientIP}
				byIP[sample.ClientIP] = st
			}
			st.Requests++
			if r.Status >= 400 {
				st.Errors++
			}
			if r.PromptTokens > 0 {
				st.PromptTokens += uint64(r.PromptTokens)
			}
			if r.CompletionTokens > 0 {
				st.CompletionTokens += uint64(r.CompletionTokens)
			}
			if ts := int64(sample.FinishedAtUnix); ts > st.LastSeenUnix {
				st.LastSeenUnix = ts
			}
		}
	}

	// Keep the most recent requests (API returns newest-first or chronological; sort by FinishedAtUnix desc).
	sort.SliceStable(recent, func(i, j int) bool {
		return recent[i].FinishedAtUnix > recent[j].FinishedAtUnix
	})
	if len(recent) > recentCap {
		recent = recent[:recentCap]
	}

	if len(byIP) > 0 {
		ips = make([]protocol.AIGatewayClientIPStat, 0, len(byIP))
		for _, st := range byIP {
			ips = append(ips, *st)
		}
		sort.Slice(ips, func(i, j int) bool {
			if ips[i].Requests != ips[j].Requests {
				return ips[i].Requests > ips[j].Requests
			}
			return ips[i].IP < ips[j].IP
		})
		if len(ips) > ipCap {
			ips = ips[:ipCap]
		}
	}
	return recent, ips, observations, true
}

// ParseOpenAIModelsJSON parses OpenAI-compatible `GET /v1/models` responses (vLLM, SGLang, llama.cpp, Xinference, routers).
func ParseOpenAIModelsJSON(body []byte) []protocol.AIModelInfo {
	var doc struct {
		Data []struct {
			ID          string `json:"id"`
			OwnedBy     string `json:"owned_by"`
			Root        string `json:"root"`
			MaxModelLen int    `json:"max_model_len"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil
	}
	var out []protocol.AIModelInfo
	for _, item := range doc.Data {
		if strings.TrimSpace(item.ID) == "" {
			continue
		}
		out = append(out, protocol.AIModelInfo{
			ID:          item.ID,
			Name:        item.ID,
			RootPath:    item.Root,
			OwnedBy:     item.OwnedBy,
			MaxModelLen: item.MaxModelLen,
			Loaded:      true,
		})
	}
	return out
}

// ParseOllamaModels merges Ollama `GET /api/tags` (all installed models) and `GET /api/ps` (currently loaded models & VRAM).
func ParseOllamaModels(tagsBody, psBody []byte) []protocol.AIModelInfo {
	byName := make(map[string]*protocol.AIModelInfo)
	var order []string

	var tagsDoc struct {
		Models []struct {
			Name    string `json:"name"`
			Size    uint64 `json:"size"`
			Details struct {
				QuantizationLevel string `json:"quantization_level"`
			} `json:"details"`
		} `json:"models"`
	}
	if len(tagsBody) > 0 && json.Unmarshal(tagsBody, &tagsDoc) == nil {
		for _, m := range tagsDoc.Models {
			if m.Name == "" {
				continue
			}
			rec := &protocol.AIModelInfo{
				ID:           m.Name,
				Name:         m.Name,
				OwnedBy:      "ollama",
				SizeBytes:    m.Size,
				Quantization: m.Details.QuantizationLevel,
				Loaded:       false,
			}
			byName[m.Name] = rec
			order = append(order, m.Name)
		}
	}

	var psDoc struct {
		Models []struct {
			Name      string `json:"name"`
			Size      uint64 `json:"size"`
			SizeVRAM  uint64 `json:"size_vram"`
			ExpiresAt string `json:"expires_at"`
			Details   struct {
				QuantizationLevel string `json:"quantization_level"`
			} `json:"details"`
		} `json:"models"`
	}
	if len(psBody) > 0 && json.Unmarshal(psBody, &psDoc) == nil {
		for _, m := range psDoc.Models {
			if m.Name == "" {
				continue
			}
			rec, ok := byName[m.Name]
			if !ok {
				rec = &protocol.AIModelInfo{
					ID:           m.Name,
					Name:         m.Name,
					OwnedBy:      "ollama",
					SizeBytes:    m.Size,
					Quantization: m.Details.QuantizationLevel,
				}
				byName[m.Name] = rec
				order = append(order, m.Name)
			}
			rec.Loaded = true
			rec.VRAMBytes = m.SizeVRAM
			rec.ExpiresAt = m.ExpiresAt
		}
	}

	out := make([]protocol.AIModelInfo, 0, len(order))
	for _, k := range order {
		out = append(out, *byName[k])
	}
	// Put loaded models first.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Loaded != out[j].Loaded {
			return out[i].Loaded
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// ParseComfyUIQueue parses ComfyUI `GET /queue` JSON.
func ParseComfyUIQueue(body []byte) (running, pending int, ok bool) {
	var doc struct {
		QueueRunning []any `json:"queue_running"`
		QueuePending []any `json:"queue_pending"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return 0, 0, false
	}
	if doc.QueueRunning == nil && doc.QueuePending == nil {
		return 0, 0, false
	}
	return len(doc.QueueRunning), len(doc.QueuePending), true
}

// ClassifiedAIProcess holds engine/role/metadata extracted from a process cmdline & container context.
type ClassifiedAIProcess struct {
	Matched     bool
	Engine      string
	Role        string
	APIType     string
	Name        string
	Port        int
	TensorPar   int
	MaxModelLen int
	ModelHint   string
}

// ClassifyAIProcess inspects a process cmdline, container name, and listening port to identify AI engines & training jobs.
func ClassifyAIProcess(cmdline, containerName string, listenPort int, vramMB uint64) ClassifiedAIProcess {
	low := strings.ToLower(cmdline)
	cLow := strings.ToLower(containerName)

	// Skip host shell wrappers (e.g. `bash -c "chmod +x train_lora.py && ..."` or `setsid bash ...`)
	// that hold neither GPU memory nor a listening service port.
	if fields := strings.Fields(low); len(fields) > 0 && vramMB == 0 && listenPort == 0 {
		bin := fields[0]
		if idx := strings.LastIndex(bin, "/"); idx >= 0 {
			bin = bin[idx+1:]
		}
		switch bin {
		case "sh", "bash", "dash", "zsh", "setsid", "nohup", "sudo", "timeout", "env", "tail", "less", "cat", "grep", "vi", "vim", "nano":
			return ClassifiedAIProcess{}
		}
	}

	res := ClassifiedAIProcess{
		Port: listenPort,
	}
	if m := flagPortRe.FindStringSubmatch(cmdline); len(m) == 2 && res.Port == 0 {
		res.Port, _ = strconv.Atoi(m[1])
	}
	if m := flagTPRe.FindStringSubmatch(cmdline); len(m) == 2 {
		res.TensorPar, _ = strconv.Atoi(m[1])
	}
	if m := flagMaxLenRe.FindStringSubmatch(cmdline); len(m) == 2 {
		res.MaxModelLen, _ = strconv.Atoi(m[1])
	}
	if m := flagServedRe.FindStringSubmatch(cmdline); len(m) == 2 {
		res.ModelHint = m[1]
	}

	switch {
	case strings.Contains(low, "shim.gateway.app") || strings.Contains(low, "router_entry.py") || strings.Contains(low, "vllm-ascend-deploy") || strings.Contains(cLow, "vllm-ascend-deploy"):
		res.Matched = true
		res.Engine = "vllm-pjh"
		res.APIType = "vllm-pjh"
		res.Role = "router"
		if res.Port == 0 {
			res.Port = 8000
		}
		res.Name = pickServiceDisplayName(containerName, "vLLM-PJH", res.ModelHint, res.Role)
		return res

	case strings.Contains(low, "vllm serve") || strings.Contains(low, "vllm.entrypoints") || strings.Contains(low, "/bin/vllm"):
		res.Matched = true
		res.Engine = "vllm"
		res.APIType = "openai"
		res.Role = "inference"
		if strings.Contains(low, "kv_producer") || strings.Contains(cLow, "prefill") {
			res.Role = "prefill"
		} else if strings.Contains(low, "kv_consumer") || strings.Contains(cLow, "decode") {
			res.Role = "decode"
		}
		if res.Port == 0 {
			res.Port = 8000
		}
		res.Name = pickServiceDisplayName(containerName, "vLLM", res.ModelHint, res.Role)
		return res

	case strings.Contains(low, "sglang.launch_server") || strings.Contains(low, "sglang_router"):
		res.Matched = true
		res.Engine = "sglang"
		res.APIType = "openai"
		res.Role = "inference"
		if strings.Contains(low, "router") {
			res.Role = "router"
		}
		if res.Port == 0 {
			res.Port = 30000
		}
		res.Name = pickServiceDisplayName(containerName, "SGLang", res.ModelHint, res.Role)
		return res

	case strings.Contains(low, "ollama serve") || strings.HasSuffix(strings.Fields(low + " x")[0], "/ollama") || strings.HasPrefix(low, "ollama "):
		res.Matched = true
		res.Engine = "ollama"
		res.APIType = "ollama"
		res.Role = "inference"
		if res.Port == 0 {
			res.Port = 11434
		}
		res.Name = pickServiceDisplayName(containerName, "Ollama", "", "")
		return res

	case strings.Contains(low, "llama-server") || strings.Contains(low, "llama_cpp.server"):
		res.Matched = true
		res.Engine = "llama.cpp"
		res.APIType = "openai"
		res.Role = "inference"
		if res.Port == 0 {
			res.Port = 8080
		}
		res.Name = pickServiceDisplayName(containerName, "llama.cpp", res.ModelHint, "")
		return res

	case strings.Contains(low, "xinference"):
		res.Matched = true
		res.Engine = "xinference"
		res.APIType = "openai"
		res.Role = "inference"
		if res.Port == 0 {
			res.Port = 9997
		}
		res.Name = pickServiceDisplayName(containerName, "Xinference", "", "")
		return res

	case strings.Contains(low, "comfyui") || (strings.Contains(low, "main.py") && listenPort == 8188):
		res.Matched = true
		res.Engine = "comfyui"
		res.APIType = "comfyui"
		res.Role = "inference"
		if res.Port == 0 {
			res.Port = 8188
		}
		res.Name = pickServiceDisplayName(containerName, "ComfyUI", "", "")
		return res

	case strings.Contains(low, "tritonserver"):
		res.Matched = true
		res.Engine = "triton"
		res.APIType = "triton"
		res.Role = "inference"
		if res.Port == 0 {
			res.Port = 8000
		}
		res.Name = pickServiceDisplayName(containerName, "Triton", "", "")
		return res

	case strings.Contains(cLow, "router") && (strings.Contains(cLow, "vllm") || strings.Contains(cLow, "sglang") || strings.Contains(cLow, "llm") || listenPort > 0):
		res.Matched = true
		res.Engine = "router"
		res.APIType = "openai"
		res.Role = "router"
		res.Name = pickServiceDisplayName(containerName, "LLM Router", "", "")
		return res

	case isTrainingCmdline(low, cLow):
		res.Matched = true
		res.Engine = "training"
		res.APIType = "none"
		res.Role = "training"
		res.Name = pickTrainingName(containerName, cmdline)
		return res

	case vramMB >= 128 && (strings.Contains(low, "python") || strings.Contains(low, "torch") || strings.Contains(low, "uvicorn") || strings.Contains(low, "fastapi")):
		res.Matched = true
		res.Engine = "custom"
		res.APIType = "none"
		if listenPort > 0 {
			res.APIType = "openai"
			res.Role = "inference"
		} else {
			res.Role = "training"
		}
		res.Name = pickTrainingName(containerName, cmdline)
		return res
	}
	return res
}

func isTrainingCmdline(low, cLow string) bool {
	if strings.Contains(cLow, "train") || strings.Contains(cLow, "dpo") || strings.Contains(cLow, "sft") || strings.Contains(cLow, "lora") || strings.Contains(cLow, "finetune") {
		return true
	}
	for _, kw := range []string{"train_lora", "train.py", "finetune", "torchrun", "deepspeed", "accelerate launch", "llamafactory", "swift sft", "swift rlhf", "verl"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func pickServiceDisplayName(containerName, engineLabel, modelHint, role string) string {
	if strings.TrimSpace(containerName) != "" {
		return strings.TrimSpace(containerName)
	}
	if modelHint != "" {
		if role == "prefill" || role == "decode" {
			return engineLabel + " · " + modelHint + " (" + role + ")"
		}
		return engineLabel + " · " + modelHint
	}
	return engineLabel
}

func pickTrainingName(containerName, cmdline string) string {
	if strings.TrimSpace(containerName) != "" {
		return strings.TrimSpace(containerName)
	}
	for _, tok := range strings.Fields(cmdline) {
		if strings.HasSuffix(tok, ".py") {
			return filepath.Base(tok)
		}
	}
	fields := strings.Fields(cmdline)
	if len(fields) > 0 {
		return filepath.Base(fields[0])
	}
	return "GPU Workload"
}

func parseUintPrefix(s string) uint64 {
	s = strings.TrimSpace(s)
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0
	}
	v, _ := strconv.ParseUint(s[:end], 10, 64)
	return v
}
