// ---- S3 任务中心（Job Center）----

export type JobType = "service_control" | "hardware_snapshot" | "ai_snapshot" | "package_check";

export type JobStatus =
  | "queued"
  | "running"
  | "succeeded"
  | "partial"
  | "failed"
  | "cancelling"
  | "cancelled"
  | "interrupted";

export type JobNodeStatus =
  | "pending"
  | "running"
  | "succeeded"
  | "failed"
  | "timed_out"
  | "offline"
  | "unsupported"
  | "cancelled"
  | "interrupted";

export interface JobProgress {
  total: number;
  pending: number;
  running: number;
  succeeded: number;
  failed: number;
  completed: number;
}

export interface JobParams {
  unit?: string;
  operation?: string;
  manager?: string;
}

export interface JobNodeResult {
  node_id: string;
  hostname?: string;
  status: JobNodeStatus;
  started_at_unix?: number;
  finished_at_unix?: number;
  duration_ms?: number;
  output?: string;
  error_code?: string;
  error?: string;
  truncated?: boolean;
  data?: {
    service?: { unit: string; operation: string; confirmed?: boolean; state?: string };
    hardware?: {
      topology_collected_at_unix?: number;
      health?: { category: string; state: string; detail?: string }[];
      findings?: { check: string; severity: string; summary: string; detail?: string }[];
    };
    ai?: {
      collected_at_unix: number;
      services?: {
        name?: string;
        engine?: string;
        health?: string;
        ready?: boolean;
        model_count?: number;
        requests_running?: number;
        requests_waiting?: number;
        ttft_ms?: number;
        tpot_ms?: number;
        throughput_tps?: number;
        kv_cache_pct?: number;
        gateway_active?: number;
      }[];
      gpus?: { name?: string; util_pct?: number; mem_used_mb?: number; mem_total_mb?: number; ecc_errors?: number; temp_c?: number }[];
    };
    package?: {
      manager: string;
      supported: boolean;
      checked_at_unix: number;
      available_count: number;
      packages?: { name: string; installed_version?: string; new_version?: string; arch?: string }[];
      cache_age_sec?: number;
      truncated?: boolean;
      list_truncated?: boolean;
      unavailable_reason?: string;
    };
  };
}

export interface BatchJob {
  id: string;
  type: JobType;
  group: string;
  status: JobStatus;
  created_by: string;
  created_at_unix: number;
  started_at_unix?: number;
  finished_at_unix?: number;
  concurrency: number;
  timeout_sec: number;
  params: JobParams;
  progress: JobProgress;
  results?: JobNodeResult[];
}
