/**
 * 节点控制通道公共请求客户端（NodeNetworkView / NodeRuntimeView 去重抽取）。
 *
 * 统一封装 `POST /api/v1/nodes/{id}/command`：超时 Abort 保护、ok:false 拒收、
 * 可选外层键解包（dataKey）与 legacy fallback。行为对齐两份旧实现：
 *   - NodeNetworkView 旧版：直读 json.data，nodeId 不转义，默认 25s 超时；
 *   - NodeRuntimeView 旧版：优先解包 data[action]（缺键回落整个 data），
 *     nodeId 走 encodeURIComponent，超时按 action 分级（25s/20s/65s）。
 */

// 控制通道 fetch 的防卡死超时（毫秒）：节点侧命令可能慢，但 UI 绝不能无限等待。
const DEFAULT_COMMAND_TIMEOUT_MS = 25_000;

export interface PostNodeCommandOptions {
  /** 自定义超时（毫秒），默认 25s；NodeRuntimeView 按 action 分级设定。 */
  timeoutMs?: number;
  /**
   * 外层数据键解包（仅显式传入时启用，如 "runtime_list" / action 同名键）：
   * Go 侧 CommandResponse.Data 为 map，约定形如 {"runtime_list": ...}；
   * 优先读 json.data[dataKey]，兼容未封装的旧后端直接返回负载本体
   * （data[dataKey] 缺失时回落整个 data）。
   */
  dataKey?: string;
}

/** 带超时保护的节点命令通道 POST，返回解析后的负载（解包规则见 PostNodeCommandOptions）。 */
export async function postNodeCommand<T>(
  nodeId: string,
  action: string,
  params?: unknown,
  options?: PostNodeCommandOptions
): Promise<T | null> {
  const controller = new AbortController();
  const timer = window.setTimeout(() => controller.abort(), options?.timeoutMs ?? DEFAULT_COMMAND_TIMEOUT_MS);
  try {
    const resp = await fetch(`/api/v1/nodes/${encodeURIComponent(nodeId)}/command`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ action, params }),
      signal: controller.signal,
    });
    const json = await resp.json().catch(() => null);
    if (!resp.ok || !json?.ok) {
      throw new Error(json?.error || `指令失败 (HTTP ${resp.status})`);
    }
    let payload: unknown;
    if (options?.dataKey !== undefined) {
      // 解包外层键（如 data.runtime_list），兼容未封装时回落整个 data
      const data = json.data as Record<string, unknown> | T | null | undefined;
      payload = (data as Record<string, unknown> | null | undefined)?.[options.dataKey] ?? data;
    } else {
      payload = json.data;
    }
    return (payload as T) ?? null;
  } finally {
    window.clearTimeout(timer);
  }
}

// 跨浏览器可靠的 abort 判定：依赖 DOMException.name 而非文案（Chrome 的
// abort 文案为 "The user aborted a request."，不含 "aborted" 关键字）。
export function isAbortError(err: unknown): boolean {
  return (err as { name?: string } | null)?.name === "AbortError";
}
