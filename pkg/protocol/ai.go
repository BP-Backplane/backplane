package protocol

// AIGPUProcess describes a single compute process holding memory on a specific GPU/NPU card.
type AIGPUProcess struct {
	Vendor      string `json:"vendor,omitempty"` // "nvidia", "metax", "huawei", "amd"
	GPUIndex    int    `json:"gpu_index"`
	PID         int    `json:"pid"`
	ProcessName string `json:"process_name,omitempty"`
	VRAMUsedMB  uint64 `json:"vram_used_mb"`
}

// AIModelInfo describes a model served or loaded by an inference engine (vLLM, Ollama, SGLang, llama.cpp, Triton, etc.).
type AIModelInfo struct {
	ID           string `json:"id"`
	Name         string `json:"name,omitempty"`
	RootPath     string `json:"root_path,omitempty"`
	OwnedBy      string `json:"owned_by,omitempty"`
	MaxModelLen  int    `json:"max_model_len,omitempty"`
	Quantization string `json:"quantization,omitempty"`
	SizeBytes    uint64 `json:"size_bytes,omitempty"`
	VRAMBytes    uint64 `json:"vram_bytes,omitempty"`
	Loaded       bool   `json:"loaded,omitempty"`
	ExpiresAt    string `json:"expires_at,omitempty"`
}

// AIMetricsSnapshot captures real-time inference metrics scraped from Prometheus /metrics or engine APIs.
type AIMetricsSnapshot struct {
	RequestsRunning       int     `json:"requests_running"`
	RequestsWaiting       int     `json:"requests_waiting"`
	KVCacheUsagePct       float64 `json:"kv_cache_usage_pct"`
	PromptTokensTotal     float64 `json:"prompt_tokens_total,omitempty"`
	GenerationTokensTotal float64 `json:"generation_tokens_total,omitempty"`
	PromptToksPerSec      float64 `json:"prompt_toks_per_sec"`
	GenToksPerSec         float64 `json:"gen_toks_per_sec"`
	AvgTTFTMs             float64 `json:"avg_ttft_ms,omitempty"`
	AvgE2EMs              float64 `json:"avg_e2e_ms,omitempty"`
	SpecAcceptRatePct     float64 `json:"spec_accept_rate_pct,omitempty"`
	QueuePending          int     `json:"queue_pending,omitempty"`
	QueueRunning          int     `json:"queue_running,omitempty"`
	HasPrometheusMetrics  bool    `json:"has_prometheus_metrics,omitempty"`
	// AvgTPOTMs is time-per-output-token in milliseconds. Sourced from the engine's
	// time_per_output_token_seconds sum/count when available (vLLM/SGLang), otherwise
	// approximated as (E2E latency - TTFT) / generation tokens; TPOTApprox marks the latter.
	AvgTPOTMs  float64 `json:"avg_tpot_ms,omitempty"`
	TPOTApprox bool    `json:"tpot_approx,omitempty"`
	// PrefixCacheHitRatePct is prefix-cache hit ratio (hits/queries*100), from
	// vllm:prefix_cache_queries_total/hits_total or sglang:prefix_cache_* counters.
	PrefixCacheHitRatePct float64 `json:"prefix_cache_hit_rate_pct,omitempty"`
	// AvgQueueTimeMs is mean queue/scheduling wait time from queue_time_seconds sum/count.
	AvgQueueTimeMs float64 `json:"avg_queue_time_ms,omitempty"`
	// AvgPrefillMs is mean input-prefill latency (IPL) from vllm:request_prefill_time_seconds
	// sum/count; 0 when the engine does not expose the histogram.
	AvgPrefillMs float64 `json:"avg_prefill_ms,omitempty"`
	// KVOffloadTokensTotal is cumulative tokens offloaded to external KV storage
	// (e.g. Mooncake/LMCache connector counters matching kv_cache_offload* or *_offload_tokens_total).
	KVOffloadTokensTotal float64 `json:"kv_offload_tokens_total,omitempty"`
	// PreemptionTotal is cumulative preemption count (vllm:num_preemptions_total / sglang:num_preemptions).
	PreemptionTotal float64 `json:"preemption_total,omitempty"`
	// PreemptionsDelta is the preemption increment within this scrape window, derived
	// from the cumulative counter with reset handling (constant counter -> 0, reset ->
	// the new value alone, never negative). Master archives this per-sample so history
	// buckets hold window increments, not cumulative totals. Old Agents omit it and
	// Master falls back to differencing PreemptionTotal itself.
	PreemptionsDelta float64 `json:"preemptions_delta,omitempty"`

	// --- F-05 data-quality fields (omitempty: old Agents simply omit them) ---

	// SampleValid marks the snapshot as carrying usable engine telemetry. Master's
	// persistent AI history uses it to separate real samples from "service seen but
	// no metrics" observations (missing != zero).
	SampleValid bool `json:"sample_valid,omitempty"`
	// TTFTSampleCount/TPOTSampleCount are the number of requests folded into the
	// average latency in this scrape window; Master uses them to compute load-weighted
	// means when aggregating across services or time buckets. Nil distinguishes a legacy
	// Agent (no per-window histogram counts; Master falls back to equal per-service
	// weight) from an explicit current-window observation of 0 new requests (idle service:
	// weight 0, excluded from active latency averaging; the Agent keeps reporting the
	// lifetime average but flags the empty window via these pointers).
	TTFTSampleCount *int `json:"ttft_sample_count,omitempty"`
	TPOTSampleCount *int `json:"tpot_sample_count,omitempty"`
	// CounterResetDetected is true when any cumulative counter regressed between
	// scrapes (engine restart / counter reset). Deltas for reset counters are taken
	// from the new value alone so no negative throughput or artificial spikes appear.
	CounterResetDetected bool `json:"counter_reset_detected,omitempty"`
	// WaitingValid marks that the queue-waiting gauge (num_requests_waiting /
	// num_queue_reqs / requests_deferred, or an equivalently parsed engine queue
	// count) was actually present in this scrape, including an observed zero.
	// Absent gauge leaves RequestsWaiting at an unverifiable default 0; Master's
	// queue regression recovery requires an observable gauge (old Agents omit it).
	WaitingValid bool `json:"waiting_valid,omitempty"`
	// GenToksValid marks that a generation-throughput measurement source (the
	// cumulative generation-token counter or an engine rate metric) was available
	// in this scrape, including measured zero-rate intervals under load. Master's
	// throughput denominator counts measured-zero intervals; old Agents omit it.
	GenToksValid bool `json:"gen_toks_valid,omitempty"`
	// PreemptValid marks that the preemption counter (num_preemptions_total /
	// num_preemptions) was actually parsed in this scrape, including an observed
	// zero. Master's preemption regression recovery requires fresh preemption
	// evidence; a disappearing counter must not resolve an active alert.
	PreemptValid bool `json:"preempt_valid,omitempty"`

	// Gateway-level request/error totals (e.g. vllm-pjh pd_proxy_requests_total).
	RequestsTotal      float64 `json:"requests_total,omitempty"`
	RequestErrorsTotal float64 `json:"request_errors_total,omitempty"`
	ErrorRatePct       float64 `json:"error_rate_pct,omitempty"`
	// GatewayCountersValid marks that the gateway cumulative request/error counter
	// pair was successfully parsed in this scrape, including when the value is zero.
	// Master uses it to seed/reset its per-series delta baseline; old Agents omit
	// it and Master falls back to nonzero cumulative counters.
	GatewayCountersValid bool `json:"gateway_counters_valid,omitempty"`
}

// AIGatewayRequestSample captures one recent request from a gateway/router monitor (e.g. vllm-pjh /monitor/requests).
type AIGatewayRequestSample struct {
	RequestID        string  `json:"request_id"`
	API              string  `json:"api,omitempty"`
	Status           int     `json:"status"`
	ErrorCode        string  `json:"error_code,omitempty"`
	ClientIP         string  `json:"client_ip,omitempty"`
	ElapsedMs        float64 `json:"elapsed_ms,omitempty"`
	TTFTMs           float64 `json:"ttft_ms,omitempty"`
	PrefillMs        float64 `json:"prefill_ms,omitempty"`
	DecodeMs         float64 `json:"decode_ms,omitempty"`
	PromptTokens     int     `json:"prompt_tokens,omitempty"`
	CompletionTokens int     `json:"completion_tokens,omitempty"`
	CachedTokens     int     `json:"cached_tokens,omitempty"`
	CacheHitRatio    float64 `json:"cache_hit_ratio,omitempty"`
	Stream           bool    `json:"stream,omitempty"`
	FinishedAtUnix   float64 `json:"finished_at_unix,omitempty"`
}

// AIGatewayClientIPStat summarizes per-client-IP activity reported by a gateway (e.g. vllm-pjh /monitor/requests).
type AIGatewayClientIPStat struct {
	IP               string `json:"ip"`
	Requests         uint64 `json:"requests"`
	Errors           uint64 `json:"errors,omitempty"`
	PromptTokens     uint64 `json:"prompt_tokens,omitempty"`
	CompletionTokens uint64 `json:"completion_tokens,omitempty"`
	LastSeenUnix     int64  `json:"last_seen_unix"`
}

// AIGatewayMonitor holds gateway-level observability details (mode, backend readiness, active/recent requests, client IPs).
type AIGatewayMonitor struct {
	Mode           string                   `json:"mode,omitempty"`
	ActiveCount    int                      `json:"active_count,omitempty"`
	ActiveByAPI    map[string]int           `json:"active_by_api,omitempty"`
	BackendsReady  map[string]bool          `json:"backends_ready,omitempty"`
	RecentRequests []AIGatewayRequestSample `json:"recent_requests,omitempty"`
	ClientIPs      []AIGatewayClientIPStat  `json:"client_ips,omitempty"`
	// IPObservations is the S2 lightweight attribution feed: one record per recently
	// completed request, produced from the bounded gateway response before
	// RecentRequests is truncated to UI samples. Master ingests these once per poll
	// and deduplicates by (node, service, request ID, completion timestamp) to build
	// persistent per-IP gateway counters. Old Agents omit it; Master then falls back
	// to deduplicated recent_requests + client_ips high-watermark estimation.
	IPObservations []AIGatewayIPObservation `json:"ip_observations,omitempty"`
}

// AIGatewayIPObservation attributes one recently completed gateway request to a client IP.
type AIGatewayIPObservation struct {
	RequestID        string  `json:"request_id,omitempty"`
	ClientIP         string  `json:"client_ip,omitempty"`
	FinishedAtUnix   float64 `json:"finished_at_unix,omitempty"`
	Status           int     `json:"status,omitempty"`
	PromptTokens     int     `json:"prompt_tokens,omitempty"`
	CompletionTokens int     `json:"completion_tokens,omitempty"`
	// Approximate marks observations whose completion time is unavailable and was
	// substituted with the request start time: the time bucket attribution is
	// best-effort and Master marks the resulting series approximate.
	Approximate bool `json:"approximate,omitempty"`
}

// AI IP stat source constants (S2).
const (
	// AIIPSourceProxy marks counters observed by Master's AI reverse proxy.
	AIIPSourceProxy = "proxy"
	// AIIPSourceGateway marks counters ingested from gateway-reported observations.
	AIIPSourceGateway = "gateway"
)

// AIIPStat is one client-IP request counter row served by GET /api/v1/ai/ip-stats.
// Source distinguishes Master proxy observations (AIIPSourceProxy) from gateway
// reports (AIIPSourceGateway); the same address observed by both sources produces
// two rows and combined counts are observations, not guaranteed unique inference
// requests.
type AIIPStat struct {
	IP               string `json:"ip"`
	Requests         uint64 `json:"requests"`
	LastSeenUnix     int64  `json:"last_seen_unix"`
	Source           string `json:"source,omitempty"`
	Errors           uint64 `json:"errors,omitempty"`
	PromptTokens     uint64 `json:"prompt_tokens,omitempty"`
	CompletionTokens uint64 `json:"completion_tokens,omitempty"`
	// Approximate marks rows whose accounting is estimated (legacy Agent gateway
	// high-watermark snapshots, or imported legacy counters without window history).
	Approximate bool `json:"approximate,omitempty"`
}

// AIIPStatsResponse is served by GET /api/v1/ai/ip-stats.
type AIIPStatsResponse struct {
	ServiceID string `json:"service_id,omitempty"`
	NodeID    string `json:"node_id,omitempty"`
	ProxyBase string `json:"proxy_base,omitempty"`
	// ProxyEnabled mirrors system setting ai.proxy_enabled; when false the proxy entry
	// (ProxyBase) is withheld and /api/v1/ai/proxy/* answers 403. Historical counters are still returned.
	ProxyEnabled bool       `json:"proxy_enabled"`
	Generated    int64      `json:"generated_unix"`
	TotalIPs     int        `json:"total_ips"`
	TotalReqs    uint64     `json:"total_requests"`
	Truncated    bool       `json:"truncated,omitempty"`
	Stats        []AIIPStat `json:"stats"`
	// Window is the requested aggregation window ("" / "all" = lifetime counters).
	Window string `json:"window,omitempty"`
	// Source echoes the source filter ("" = both sources combined).
	Source string `json:"source,omitempty"`
	// FromUnix/ToUnix delimit the effective window ([from, now]); omitted for lifetime.
	FromUnix  int64 `json:"from_unix,omitempty"`
	ToUnix    int64 `json:"to_unix,omitempty"`
	TotalRows int   `json:"total_rows,omitempty"`
	// Partial marks windowed results whose history is incomplete (legacy import
	// without bucket coverage, or evicted/truncated history).
	Partial bool `json:"partial,omitempty"`
}

// AIServiceCapabilities tells the UI which remote actions are supported for a given AI service.
type AIServiceCapabilities struct {
	CanStop         bool `json:"can_stop"`
	CanRestart      bool `json:"can_restart"`
	CanLogs         bool `json:"can_logs"`
	CanBenchmark    bool `json:"can_benchmark"`
	CanManageModels bool `json:"can_manage_models"`
}

// AIServiceRecord represents one discovered or manually registered AI inference/training service on a node.
type AIServiceRecord struct {
	ID            string                `json:"id"`
	NodeID        string                `json:"node_id,omitempty"`
	Hostname      string                `json:"hostname,omitempty"`
	Name          string                `json:"name"`
	Engine        string                `json:"engine"` // "vllm", "vllm-pjh", "sglang", "ollama", "llama.cpp", "xinference", "comfyui", "triton", "router", "training", "custom"
	Role          string                `json:"role"`   // "inference", "prefill", "decode", "router", "training"
	Source        string                `json:"source"` // "docker", "systemd", "process", "manual"
	Status        string                `json:"status"` // "healthy", "running", "degraded", "stopped", "error"
	PID           int                   `json:"pid,omitempty"`
	ContainerName string                `json:"container_name,omitempty"`
	ContainerID   string                `json:"container_id,omitempty"`
	Image         string                `json:"image,omitempty"`
	SystemdUnit   string                `json:"systemd_unit,omitempty"`
	ListenAddr    string                `json:"listen_addr,omitempty"`
	Port          int                   `json:"port,omitempty"`
	Endpoint      string                `json:"endpoint,omitempty"`
	APIType       string                `json:"api_type,omitempty"` // "openai", "vllm-pjh", "ollama", "triton", "comfyui", "none"
	TensorPar     int                   `json:"tensor_parallel,omitempty"`
	MaxModelLen   int                   `json:"max_model_len,omitempty"`
	Models        []AIModelInfo         `json:"models,omitempty"`
	GPUVendor     string                `json:"gpu_vendor,omitempty"`
	GPUIndices    []int                 `json:"gpu_indices,omitempty"`
	VRAMUsedMB    uint64                `json:"vram_used_mb,omitempty"`
	GPUProcesses  []AIGPUProcess        `json:"gpu_processes,omitempty"`
	Metrics       *AIMetricsSnapshot    `json:"metrics,omitempty"`
	CPUPct        float64               `json:"cpu_pct,omitempty"`
	RSSBytes      uint64                `json:"rss_bytes,omitempty"`
	UptimeSec     uint64                `json:"uptime_sec,omitempty"`
	Cmdline       string                `json:"cmdline,omitempty"`
	Capabilities  AIServiceCapabilities `json:"capabilities"`
	Gateway       *AIGatewayMonitor     `json:"gateway,omitempty"`
	Error         string                `json:"error,omitempty"`
	ManualID      string                `json:"manual_id,omitempty"`
}

// ManualAIEndpoint is persisted by Master so users can register non-standard / authenticated AI endpoints.
type ManualAIEndpoint struct {
	ID      string `json:"id"`
	NodeID  string `json:"node_id"`
	Name    string `json:"name"`
	Engine  string `json:"engine"`            // "vllm", "vllm-pjh", "ollama", "sglang", "llama.cpp", "openai", "comfyui", "triton", "custom"
	URL     string `json:"url"`               // e.g. "http://127.0.0.1:8000"
	APIKey  string `json:"api_key,omitempty"` // optional Bearer token (masked in read responses)
	HasKey  bool   `json:"has_key,omitempty"`
	Created string `json:"created_at,omitempty"`
}

// AIServicesSnapshot is returned by the agent's `ai_services_list` command.
type AIServicesSnapshot struct {
	CollectedAtUnix int64              `json:"collected_at_unix"`
	Services        []AIServiceRecord  `json:"services"`
	GPUProcesses    []AIGPUProcess     `json:"gpu_processes,omitempty"`
	GPUs            []GPUDynamicMetric `json:"gpus,omitempty"`
}

// AIBenchmarkResult captures a live streaming inference speed & latency probe.
type AIBenchmarkResult struct {
	OK               bool    `json:"ok"`
	Endpoint         string  `json:"endpoint"`
	Model            string  `json:"model"`
	APIType          string  `json:"api_type"`
	HTTPStatus       int     `json:"http_status"`
	TTFTMs           float64 `json:"ttft_ms"`
	TotalMs          float64 `json:"total_ms"`
	CompletionTokens int     `json:"completion_tokens"`
	ToksPerSec       float64 `json:"toks_per_sec"`
	OutputPreview    string  `json:"output_preview,omitempty"`
	Error            string  `json:"error,omitempty"`
}

// AITrendPoint represents one timestamped sample in Master's 30-minute in-memory AI monitoring ring buffer.
type AITrendPoint struct {
	TimestampUnix    int64   `json:"timestamp_unix"`
	GPUUtilAvgPct    float64 `json:"gpu_util_avg_pct"`
	VRAMUsedMB       uint64  `json:"vram_used_mb"`
	VRAMTotalMB      uint64  `json:"vram_total_mb"`
	VRAMUtilPct      float64 `json:"vram_util_pct"`
	GenToksPerSec    float64 `json:"gen_toks_per_sec"`
	PromptToksPerSec float64 `json:"prompt_toks_per_sec"`
	RequestsRunning  int     `json:"requests_running"`
	RequestsWaiting  int     `json:"requests_waiting"`
	KVCacheAvgPct    float64 `json:"kv_cache_avg_pct"`
	ActiveServices   int     `json:"active_services"`
	TrainingJobs     int     `json:"training_jobs"`
	// AvgTTFTMs/AvgTPOTMs/AvgQueueTimeMs are means over services reporting the metric (0 when none);
	// PrefixCacheHitRatePct is the mean hit rate; KVOffloadTokensTotal/PreemptionTotal are summed counters.
	AvgTTFTMs float64 `json:"avg_ttft_ms,omitempty"`
	AvgTPOTMs float64 `json:"avg_tpot_ms,omitempty"`
	// AvgPrefillMs is the mean input-prefill latency (IPL) across services reporting it.
	AvgPrefillMs float64 `json:"avg_prefill_ms,omitempty"`
	// AvgE2EMs is the mean end-to-end request latency across services reporting it.
	AvgE2EMs              float64 `json:"avg_e2e_ms,omitempty"`
	PrefixCacheHitRatePct float64 `json:"prefix_cache_hit_rate_pct,omitempty"`
	AvgQueueTimeMs        float64 `json:"avg_queue_time_ms,omitempty"`
	KVOffloadTokensTotal  float64 `json:"kv_offload_tokens_total,omitempty"`
	PreemptionTotal       float64 `json:"preemption_total,omitempty"`
}
