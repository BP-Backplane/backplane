import type { ConsoleRole } from "../components/ConsoleAuth";
import type { AINodeDetailResponse, NodeTopologyResponse } from "../types/backplane";

export interface NodeAIPresence {
  hasAI: boolean;
  serviceCount: number;
}

/**
 * 判断节点 AI 详情接口响应中是否包含任何已检测或手动配置的 AI 相关服务/计算任务。
 */
export function detailHasAIServices(detail: Pick<AINodeDetailResponse, "services" | "manual_endpoints" | "gpu_processes">): boolean {
  return (
    (detail.services?.length ?? 0) > 0 ||
    (detail.manual_endpoints?.length ?? 0) > 0 ||
    (detail.gpu_processes?.length ?? 0) > 0
  );
}

/**
 * 优先采用针对当前节点的最新探测覆盖值；否则直接依据拓扑快照返回的 AI 存在状态。
 */
export function resolveNodeAIPresence(
  topo: Pick<NodeTopologyResponse, "has_ai_services" | "ai_service_count">,
  override?: NodeAIPresence | null
): NodeAIPresence {
  if (override) {
    return override;
  }
  return {
    hasAI: Boolean(topo.has_ai_services),
    serviceCount: topo.ai_service_count ?? 0,
  };
}

/**
 * 根据控制台角色与节点 AI 服务存在性解析当前有效标签页。
 * 当确认节点无 AI 服务时，`ai` 视图自动回退至 `topology`。
 */
export function resolveEffectiveNodeTab<T extends string>(params: {
  activeTab: T;
  role: ConsoleRole;
  hasAIServices: boolean;
  aiKnown: boolean;
}): T | "topology" {
  const { activeTab, role, hasAIServices, aiKnown } = params;
  if (role !== "admin" && (activeTab === "terminal" || activeTab === "files")) {
    return "topology";
  }
  if (activeTab === "ai" && aiKnown && !hasAIServices) {
    return "topology";
  }
  return activeTab;
}
