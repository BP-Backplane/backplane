import type { WebOverviewNode, WebOverviewResponse, WebOverviewService, WebOverviewSummary } from "../types/backplane";
import { webSvcStatusBadge, type BadgeMeta } from "./webservices";

// ============================================================================
// Web 服务总览（WebOverviewView）纯函数：kind 标签/色调映射、异常优先排序、
// kind/status/关键词筛选、KPI 格式化。
// 对接冻结契约 GET /api/v1/webservices/overview（internal/master/weboverview_types.go），
// 类型定义见 types/backplane.ts 的 WebOverview* 分节。
// 注意：WebOverviewService.kind 是 string（后端不收紧枚举），未知值兜底「其他」。
// ============================================================================

export type WebOverviewKindFilter = "all" | "nginx" | "apache" | "php-fpm" | "mysql" | "tomcat" | "other";

export const WEB_OVERVIEW_KIND_FILTERS: Array<{ id: WebOverviewKindFilter; label: string }> = [
  { id: "all", label: "全部" },
  { id: "nginx", label: "Nginx" },
  { id: "apache", label: "Apache" },
  { id: "php-fpm", label: "PHP-FPM" },
  { id: "mysql", label: "MySQL" },
  { id: "tomcat", label: "Tomcat" },
  { id: "other", label: "其他" },
];

const WEB_OVERVIEW_KIND_META: Record<string, { label: string; cls: string }> = {
  nginx: { label: "Nginx", cls: "border-emerald-500/35 bg-emerald-500/15 text-emerald-300" },
  apache: { label: "Apache", cls: "border-red-500/35 bg-red-500/15 text-red-300" },
  "php-fpm": { label: "PHP-FPM", cls: "border-indigo-500/35 bg-indigo-500/15 text-indigo-300" },
  mysql: { label: "MySQL", cls: "border-sky-500/35 bg-sky-500/15 text-sky-300" },
  tomcat: { label: "Tomcat", cls: "border-amber-500/35 bg-amber-500/15 text-amber-300" },
};

/** 未知 kind 兜底「其他」（灰显），不收紧枚举 */
export function webOverviewKindMeta(kind: string): BadgeMeta {
  const known = WEB_OVERVIEW_KIND_META[kind];
  if (known) return known;
  return {
    label: "其他",
    cls: "border-zinc-700 bg-zinc-800/70 text-zinc-400",
  };
}

// ----------------------------------------------------------------------------
// 状态权重排序：down / degraded 等异常服务优先排前
// （状态语义与 webservices.ts webSvcStatusBadge 对齐）
// ----------------------------------------------------------------------------

const WEB_OVERVIEW_STATUS_WEIGHT: Record<string, number> = {
  down: 0,
  degraded: 1,
  partial: 2,
  healthy: 3,
};

/** 状态异常优先级权重：数值越小越异常、越靠前；未知状态按最异常处理 */
export function webOverviewStatusWeight(status: string): number {
  const w = WEB_OVERVIEW_STATUS_WEIGHT[status];
  // 未知状态（如后端未来新增）按 partial 之后、healthy 之前处理：保守靠前展示
  return w === undefined ? 1.5 : w;
}

/** 是否属于需要关注的异常状态（down / degraded / partial / 未知） */
export function webOverviewIsUnhealthy(status: string): boolean {
  return webOverviewStatusWeight(status) < 3;
}

/** 异常优先排序：权重升序，其次按节点/名称字典序保证稳定 */
export function sortWebOverviewServices(services: WebOverviewService[]): WebOverviewService[] {
  return [...(services ?? [])].sort((a, b) => {
    const w = webOverviewStatusWeight(a.status) - webOverviewStatusWeight(b.status);
    if (w !== 0) return w;
    if (a.node_id !== b.node_id) return a.node_id.localeCompare(b.node_id);
    return a.name.localeCompare(b.name);
  });
}

// ----------------------------------------------------------------------------
// 筛选：kind / status / 关键词（hostname/name/node_id 模糊匹配）
// ----------------------------------------------------------------------------

export type WebOverviewStatusFilter = "all" | "unhealthy" | WebOverviewService["status"];

export const WEB_OVERVIEW_STATUS_FILTERS: Array<{ id: WebOverviewStatusFilter; label: string }> = [
  { id: "all", label: "全部" },
  { id: "unhealthy", label: "异常" },
  { id: "healthy", label: "健康" },
  { id: "degraded", label: "降级" },
  { id: "down", label: "宕机" },
  { id: "partial", label: "部分" },
];

export function normalizeWebOverviewKindFilter(value: string): WebOverviewKindFilter {
  return WEB_OVERVIEW_KIND_FILTERS.some((f) => f.id === value) ? (value as WebOverviewKindFilter) : "all";
}

export function filterWebOverviewServices(
  services: WebOverviewService[],
  opts: { kind?: WebOverviewKindFilter; status?: WebOverviewStatusFilter; keyword?: string }
): WebOverviewService[] {
  const kind = opts.kind ?? "all";
  const status = opts.status ?? "all";
  const keyword = (opts.keyword ?? "").trim().toLowerCase();
  return (services ?? []).filter((s) => {
    if (kind !== "all") {
      if (kind === "other") {
        if (!["nginx", "apache", "php-fpm", "mysql", "tomcat"].includes(s.kind)) {
          // 命中「其他」
        } else {
          return false;
        }
      } else if (s.kind !== kind) {
        return false;
      }
    }
    if (status !== "all") {
      if (status === "unhealthy") {
        if (!webOverviewIsUnhealthy(s.status)) return false;
      } else if (s.status !== status) {
        return false;
      }
    }
    if (keyword) {
      const hay = `${s.hostname ?? ""} ${s.name} ${s.node_id}`.toLowerCase();
      if (!hay.includes(keyword)) return false;
    }
    return true;
  });
}

/** 按服务关键词模糊筛选节点行（匹配 hostname / node_id / 该节点下任一服务 name） */
export function filterWebOverviewNodes(
  nodes: WebOverviewNode[],
  services: WebOverviewService[],
  keyword: string
): WebOverviewNode[] {
  const kw = (keyword ?? "").trim().toLowerCase();
  const list = nodes ?? [];
  if (!kw) return list;
  const svcHit = new Set<string>();
  for (const s of services ?? []) {
    const hay = `${s.name} ${s.hostname ?? ""} ${s.node_id}`.toLowerCase();
    if (hay.includes(kw)) svcHit.add(s.node_id);
  }
  return list.filter((n) => {
    const hay = `${n.hostname ?? ""} ${n.node_id}`.toLowerCase();
    return hay.includes(kw) || svcHit.has(n.node_id);
  });
}

// ----------------------------------------------------------------------------
// KPI 格式化
// ----------------------------------------------------------------------------

/** 四舍五入到 1 位小数（Math.round 语义，避免 toFixed 的二进制舍入坑，如 9.95 → 10.0） */
function round1HalfUp(v: number): number {
  return Math.round(v * 10) / 10;
}

/** QPS 数字格式化：<10 保留 1 位小数（四舍五入后 >=10 自动进位），>=10 取整，千分位 */
export function formatOverviewQps(qps: number): string {
  const v = Number.isFinite(qps) ? qps : 0;
  if (v <= 0) return "0";
  if (v < 10) {
    const r = round1HalfUp(v);
    if (r >= 10) return Math.round(r).toLocaleString("en-US");
    return r.toFixed(1);
  }
  return Math.round(v).toLocaleString("en-US");
}

/** RSS 字节转 MB/GB（1024 进制，与 AIServicesView 的 MiB/GiB 风格对齐） */
export function formatOverviewRss(bytes: number): string {
  const v = Number.isFinite(bytes) ? bytes : 0;
  if (v <= 0) return "0 MB";
  if (v < 1024 * 1024 * 1024) return `${(v / (1024 * 1024)).toFixed(1)} MB`;
  return `${(v / (1024 * 1024 * 1024)).toFixed(2)} GB`;
}

// ----------------------------------------------------------------------------
// 空安全归一化：响应字段缺失时给默认值（接口未就绪 / 部分字段可选）
// ----------------------------------------------------------------------------

export function emptyWebOverviewSummary(): WebOverviewSummary {
  return {
    total_nodes: 0,
    online_nodes: 0,
    configured_targets: 0,
    total_services: 0,
    healthy_services: 0,
    unhealthy_services: 0,
    total_qps: 0,
    total_active_conns: 0,
  };
}

export function normalizeWebOverviewResponse(raw: Partial<WebOverviewResponse> | null | undefined): WebOverviewResponse {
  return {
    collected_at_unix: raw?.collected_at_unix ?? 0,
    summary: raw?.summary ?? emptyWebOverviewSummary(),
    nodes: raw?.nodes ?? [],
    services: raw?.services ?? [],
  };
}

// 节点状态徽标（online/offline/degraded）——与节点列表风格一致
export function webOverviewNodeBadge(status: string): BadgeMeta {
  switch (status) {
    case "online":
      return { label: "online", cls: "border-emerald-500/40 bg-emerald-500/15 text-emerald-300" };
    case "offline":
      return { label: "offline", cls: "border-red-500/40 bg-red-500/15 text-red-300" };
    case "degraded":
      return { label: "degraded", cls: "border-amber-500/40 bg-amber-500/15 text-amber-300" };
    default:
      return webSvcStatusBadge(status);
  }
}

export { webSvcStatusBadge };
export type { BadgeMeta };