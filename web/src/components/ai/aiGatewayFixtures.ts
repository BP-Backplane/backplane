// S5 · vllm-pjh 网关监控共享测试夹具（AIServiceCard.test / AIServicesView.test 共用）。
import type { ComponentProps } from "react";
import type { AIServiceRecord } from "../../types/backplane";
import { AIServiceCard } from "./AIServiceCard";

/** PD 分离网关服务夹具：degraded 状态 + prefill ready / decode not-ready。 */
export const gatewayService: AIServiceRecord = {
  id: "manual:gw-1",
  node_id: "node-a",
  hostname: "ascend-01",
  name: "DeepSeek Gateway",
  engine: "vllm-pjh",
  role: "router",
  source: "manual",
  status: "degraded",
  capabilities: {
    can_stop: false,
    can_restart: false,
    can_logs: false,
    can_benchmark: true,
    can_manage_models: false,
  },
  gateway: {
    mode: "pd",
    active_count: 3,
    backends_ready: {
      prefill: true,
      decode: false,
    },
    client_ips: [
      {
        ip: "10.0.0.8",
        requests: 25,
        errors: 2,
        last_seen_unix: 1760000000,
      },
    ],
    recent_requests: [
      {
        request_id: "r1",
        status: 503,
        error_code: "backend_unavailable",
        client_ip: "10.0.0.8",
        elapsed_ms: 420,
      },
    ],
  },
};

/** 非网关服务（无 gateway 字段）。 */
export const plainService: AIServiceRecord = {
  id: "svc-plain",
  node_id: "node-a",
  hostname: "ascend-01",
  name: "vllm-main",
  engine: "vllm",
  role: "inference",
  source: "docker",
  status: "running",
  capabilities: {
    can_stop: true,
    can_restart: true,
    can_logs: true,
    can_benchmark: true,
    can_manage_models: true,
  },
};

export function cardDefaults(overrides: Partial<ComponentProps<typeof AIServiceCard>> = {}) {
  return {
    showNodeLink: false,
    copiedId: null,
    cmdExpanded: false,
    onCopy: () => undefined,
    onToggleCmd: () => undefined,
    onBenchmark: () => undefined,
    onManageModels: () => undefined,
    onLogs: () => undefined,
    onControl: () => undefined,
    onDeleteManual: () => undefined,
    onSelectNode: () => undefined,
    ...overrides,
  };
}