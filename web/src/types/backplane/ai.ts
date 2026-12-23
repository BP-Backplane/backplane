import type { GPUDynamicMetric } from "./host";

export interface AIGPUProcess {
  vendor?: string;
  gpu_index: number;
  pid: number;
  process_name?: string;
  vram_used_mb: number;
}

export interface AIModelInfo {
  id: string;
  name?: string;
  root_path?: string;
  owned_by?: string;
  max_model_len?: number;
  quantization?: string;
  size_bytes?: number;
  vram_bytes?: number;
  loaded?: boolean;
  expires_at?: string;
}

export interface AIMetricsSnapshot {
  requests_running: number;
  requests_waiting: number;
  kv_cache_usage_pct: number;
  prompt_tokens_total?: number;
  generation_tokens_total?: number;
  prompt_toks_per_sec: number;
  gen_toks_per_sec: number;
  avg_ttft_ms?: number;
  avg_e2e_ms?: number;
  spec_accept_rate_pct?: number;
  queue_pending?: number;
  queue_running?: number;
  has_prometheus_metrics?: boolean;
  avg_tpot_ms?: number;
  tpot_approx?: boolean;
  prefix_cache_hit_rate_pct?: number;
  avg_queue_time_ms?: number;
  /** 平均输入 prefill 延迟（IPL，vllm:request_prefill_time_seconds 均值；引擎未暴露时缺省）。 */
  avg_prefill_ms?: number;
  kv_offload_tokens_total?: number;
  preemption_total?: number;
  /** F-05：本快照是否携带可用引擎遥测（旧 Agent 缺省时视为可用）。 */
  sample_valid?: boolean;
  /** F-05：计入本窗口平均延迟的请求数（用于跨服务/跨桶加权平均）。 */
  ttft_sample_count?: number;
  tpot_sample_count?: number;
  /** F-05：两次抓取间检测到累计计数器重置（引擎重启），delta 已按新值计算。 */
  counter_reset_detected?: boolean;
  /** 网关累计请求数与错误率（如 vllm-pjh pd_proxy_requests_total）。 */
  requests_total?: number;
  request_errors_total?: number;
  error_rate_pct?: number;
  /** S1：本次抓取成功解析网关累计计数器（含零值）；Master 据此建立/复位差值基线。 */
  gateway_counters_valid?: boolean;
}

export interface AIGatewayRequestSample {
  request_id: string;
  api?: string;
  status: number;
  error_code?: string;
  client_ip?: string;
  elapsed_ms?: number;
  ttft_ms?: number;
  prefill_ms?: number;
  decode_ms?: number;
  prompt_tokens?: number;
  completion_tokens?: number;
  cached_tokens?: number;
  cache_hit_ratio?: number;
  stream?: boolean;
  finished_at_unix?: number;
}

export interface AIGatewayClientIPStat {
  ip: string;
  requests: number;
  errors?: number;
  prompt_tokens?: number;
  completion_tokens?: number;
  last_seen_unix: number;
}

export interface AIGatewayIPObservation {
  request_id?: string;
  client_ip?: string;
  finished_at_unix?: number;
  status?: number;
  prompt_tokens?: number;
  completion_tokens?: number;
}

export interface AIGatewayMonitor {
  mode?: string;
  active_count?: number;
  active_by_api?: Record<string, number>;
  backends_ready?: Record<string, boolean>;
  recent_requests?: AIGatewayRequestSample[];
  client_ips?: AIGatewayClientIPStat[];
  /** S2：网关逐请求客户端归因记录（Master 去重后持久化为 per-IP 网关计数）。 */
  ip_observations?: AIGatewayIPObservation[];
}

export type AIIPStatSource = "proxy" | "gateway";
export type AIIPStatsWindow = "30m" | "1h" | "24h" | "7d" | "all";

export interface AIIPStat {
  ip: string;
  requests: number;
  last_seen_unix: number;
  /** 计数来源：反向代理观察 / 网关上报；合并行（group_by=ip 且双来源）缺省。 */
  source?: AIIPStatSource;
  errors?: number;
  prompt_tokens?: number;
  completion_tokens?: number;
  /** 估算计数（旧 Agent 网关高水位快照 / 无窗口历史的导入序列）。 */
  approximate?: boolean;
}

export interface AIIPStatsResponse {
  service_id?: string;
  node_id?: string;
  proxy_base?: string;
  /** 镜像系统设置 ai.proxy_enabled；旧版 Master 不下发该字段时视为开启。 */
  proxy_enabled?: boolean;
  generated_unix: number;
  total_ips: number;
  total_requests: number;
  truncated?: boolean;
  stats: AIIPStat[];
  /** 回显查询窗口（缺省/all = lifetime 累计）。旧版 Master 不下发。 */
  window?: AIIPStatsWindow;
  /** 回显来源过滤（空 = 双来源合并）。 */
  source?: AIIPStatSource;
  from_unix?: number;
  to_unix?: number;
  total_rows?: number;
  /** 窗口历史不完整（旧文件导入无桶覆盖 / 历史被裁剪）。 */
  partial?: boolean;
}

export interface AIServiceCapabilities {
  can_stop: boolean;
  can_restart: boolean;
  can_logs: boolean;
  can_benchmark: boolean;
  can_manage_models: boolean;
}

export interface AIServiceRecord {
  id: string;
  node_id?: string;
  hostname?: string;
  name: string;
  engine: string;
  role: string;
  source: string;
  status: string;
  pid?: number;
  container_name?: string;
  container_id?: string;
  image?: string;
  systemd_unit?: string;
  listen_addr?: string;
  port?: number;
  endpoint?: string;
  api_type?: string;
  tensor_parallel?: number;
  max_model_len?: number;
  models?: AIModelInfo[];
  gpu_vendor?: string;
  gpu_indices?: number[];
  vram_used_mb?: number;
  gpu_processes?: AIGPUProcess[];
  metrics?: AIMetricsSnapshot;
  cpu_pct?: number;
  rss_bytes?: number;
  uptime_sec?: number;
  cmdline?: string;
  capabilities: AIServiceCapabilities;
  gateway?: AIGatewayMonitor;
  error?: string;
  manual_id?: string;
}

export interface ManualAIEndpoint {
  id: string;
  node_id: string;
  name: string;
  engine: string;
  url: string;
  api_key?: string;
  has_key?: boolean;
  created_at?: string;
}

export interface AIBenchmarkResult {
  ok: boolean;
  endpoint: string;
  model: string;
  api_type: string;
  http_status: number;
  ttft_ms: number;
  total_ms: number;
  completion_tokens: number;
  toks_per_sec: number;
  output_preview?: string;
  error?: string;
}

export interface AITrendPoint {
  timestamp_unix: number;
  gpu_util_avg_pct: number;
  vram_used_mb: number;
  vram_total_mb: number;
  vram_util_pct: number;
  gen_toks_per_sec: number;
  prompt_toks_per_sec: number;
  requests_running: number;
  requests_waiting: number;
  kv_cache_avg_pct: number;
  active_services: number;
  training_jobs: number;
  avg_ttft_ms?: number;
  avg_tpot_ms?: number;
  avg_prefill_ms?: number;
  avg_e2e_ms?: number;
  prefix_cache_hit_rate_pct?: number;
  avg_queue_time_ms?: number;
  kv_offload_tokens_total?: number;
  preemption_total?: number;
}

export interface AIOverviewSummary {
  total_services: number;
  inference_services: number;
  training_jobs: number;
  healthy_services: number;
  degraded_services: number;
  loaded_models: number;
  total_gpus: number;
  gpu_util_avg_pct: number;
  vram_used_mb: number;
  vram_total_mb: number;
  vram_util_pct: number;
  gen_toks_per_sec: number;
  prompt_toks_per_sec: number;
  requests_running: number;
  requests_waiting: number;
  kv_cache_avg_pct: number;
  nodes_with_ai: number;
  online_nodes: number;
}

export interface AINodeSummary {
  node_id: string;
  hostname: string;
  status: string;
  collected_at_unix: number;
  error?: string;
  gpu_count: number;
  gpu_util_avg_pct: number;
  vram_used_mb: number;
  vram_total_mb: number;
  service_count: number;
  training_count: number;
  gpus?: GPUDynamicMetric[];
  gpu_processes?: AIGPUProcess[];
}

export interface AIOverviewResponse {
  collected_at_unix: number;
  summary: AIOverviewSummary;
  services: AIServiceRecord[];
  nodes: AINodeSummary[];
  trends: AITrendPoint[];
  manual_endpoints: ManualAIEndpoint[];
}

export interface AINodeDetailResponse {
  node_id: string;
  hostname: string;
  status: string;
  collected_at_unix: number;
  error?: string;
  summary: AIOverviewSummary;
  services: AIServiceRecord[];
  gpus?: GPUDynamicMetric[];
  gpu_processes?: AIGPUProcess[];
  trends: AITrendPoint[];
  manual_endpoints: ManualAIEndpoint[];
}

/** F-05 每服务持久化历史：GET /api/v1/ai/history 的单个聚合点。 */
export interface AIHistoryPoint {
  timestamp_unix: number;
  sample_count: number;
  valid_samples: number;
  coverage_pct: number;
  /** 该桶无任何采样（服务缺失/轮询失败），missing != zero。 */
  gap?: boolean;
  avg_ttft_ms?: number;
  max_ttft_ms?: number;
  avg_tpot_ms?: number;
  avg_e2e_ms?: number;
  avg_prefill_ms?: number;
  avg_queue_time_ms?: number;
  gen_toks_per_sec?: number;
  prompt_toks_per_sec?: number;
  requests_running?: number;
  requests_waiting?: number;
  kv_cache_usage_pct?: number;
  prefix_cache_hit_rate_pct?: number;
  preemption_total?: number;
  /** S1 网关窗口增量：该桶网关有效采样数（计数器可用且区间一致）。 */
  gateway_valid_samples?: number;
  /** S1 网关窗口请求增量合计。 */
  requests_delta?: number;
  /** S1 网关窗口错误增量合计。 */
  request_errors_delta?: number;
  /** S1 网关窗口加权错误率（%）；分母（请求增量）为 0 时缺省。 */
  error_rate_pct?: number;
}

export interface AIHistoryResponse {
  node_id?: string;
  service_id?: string;
  range: string;
  step_sec: number;
  generated_unix: number;
  points: AIHistoryPoint[];
}

/** F-05 回归检测单条结论。 */
export interface AIRegressionFinding {
  service_id: string;
  service_name?: string;
  node_id?: string;
  metric: "ttft" | "tpot" | "throughput" | "queue" | "preemption" | "cache_hit" | "telemetry" | string;
  severity: "info" | "warn" | "critical";
  current: number;
  baseline: number;
  change_pct: number;
  message: string;
  current_coverage_pct: number;
  baseline_coverage_pct: number;
}

export interface AIRegressionsResponse {
  window: string;
  baseline: string;
  generated_unix: number;
  insufficient_data?: boolean;
  message?: string;
  findings: AIRegressionFinding[];
}
