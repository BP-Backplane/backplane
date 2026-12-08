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
	Engine        string                `json:"engine"`                  // "vllm", "sglang", "ollama", "llama.cpp", "xinference", "comfyui", "triton", "router", "training", "custom"
	Role          string                `json:"role"`                    // "inference", "prefill", "decode", "router", "training"
	Source        string                `json:"source"`                  // "docker", "systemd", "process", "manual"
	Status        string                `json:"status"`                  // "healthy", "running", "degraded", "stopped", "error"
	PID           int                   `json:"pid,omitempty"`
	ContainerName string                `json:"container_name,omitempty"`
	ContainerID   string                `json:"container_id,omitempty"`
	Image         string                `json:"image,omitempty"`
	SystemdUnit   string                `json:"systemd_unit,omitempty"`
	ListenAddr    string                `json:"listen_addr,omitempty"`
	Port          int                   `json:"port,omitempty"`
	Endpoint      string                `json:"endpoint,omitempty"`
	APIType       string                `json:"api_type,omitempty"` // "openai", "ollama", "triton", "comfyui", "none"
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
	Error         string                `json:"error,omitempty"`
	ManualID      string                `json:"manual_id,omitempty"`
}

// ManualAIEndpoint is persisted by Master so users can register non-standard / authenticated AI endpoints.
type ManualAIEndpoint struct {
	ID      string `json:"id"`
	NodeID  string `json:"node_id"`
	Name    string `json:"name"`
	Engine  string `json:"engine"`            // "vllm", "ollama", "sglang", "llama.cpp", "openai", "comfyui", "triton", "custom"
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
}
