import { describe, expect, it } from "vitest";
import type { WebOverviewNode, WebOverviewResponse, WebOverviewService } from "../types/backplane";
import {
  filterWebOverviewNodes,
  filterWebOverviewServices,
  formatOverviewQps,
  formatOverviewRss,
  normalizeWebOverviewKindFilter,
  normalizeWebOverviewResponse,
  sortWebOverviewServices,
  webOverviewIsUnhealthy,
  webOverviewKindMeta,
  webOverviewStatusWeight,
  WEB_OVERVIEW_KIND_FILTERS,
} from "./weboverview";

function svc(partial: Partial<WebOverviewService>): WebOverviewService {
  return {
    node_id: "n1",
    id: "s1",
    kind: "nginx",
    name: "nginx main",
    status: "healthy",
    status_source: "stub_status",
    collected_at_unix: 1750000000,
    requests_per_sec: 1,
    active_conns: 2,
    rss_bytes: 1024 * 1024,
    threads: 3,
    open_fds: 8,
    node_status: "online",
    ...partial,
  };
}

function node(partial: Partial<WebOverviewNode>): WebOverviewNode {
  return {
    node_id: "n1",
    status: "online",
    collected_at_unix: 1750000000,
    service_count: 0,
    healthy_count: 0,
    ...partial,
  };
}

describe("webOverviewKindMeta", () => {
  it("映射 5 个常见 kind", () => {
    expect(webOverviewKindMeta("nginx").label).toBe("Nginx");
    expect(webOverviewKindMeta("apache").label).toBe("Apache");
    expect(webOverviewKindMeta("php-fpm").label).toBe("PHP-FPM");
    expect(webOverviewKindMeta("mysql").label).toBe("MySQL");
    expect(webOverviewKindMeta("tomcat").label).toBe("Tomcat");
  });

  it("未知 kind 兜底「其他」，不抛错", () => {
    expect(webOverviewKindMeta("redis").label).toBe("其他");
    expect(webOverviewKindMeta("").label).toBe("其他");
  });
});

describe("webOverviewStatusWeight / 异常优先排序", () => {
  it("down < degraded < partial < healthy，未知状态保守靠前", () => {
    expect(webOverviewStatusWeight("down")).toBeLessThan(webOverviewStatusWeight("degraded"));
    expect(webOverviewStatusWeight("degraded")).toBeLessThan(webOverviewStatusWeight("partial"));
    expect(webOverviewStatusWeight("partial")).toBeLessThan(webOverviewStatusWeight("healthy"));
    // 未知状态应排在 healthy 之前（保守优先展示）
    expect(webOverviewStatusWeight("future_status")).toBeLessThan(webOverviewStatusWeight("healthy"));
  });

  it("webOverviewIsUnhealthy 判定 down/degraded/partial/未知为异常，healthy 不是", () => {
    expect(webOverviewIsUnhealthy("down")).toBe(true);
    expect(webOverviewIsUnhealthy("degraded")).toBe(true);
    expect(webOverviewIsUnhealthy("partial")).toBe(true);
    expect(webOverviewIsUnhealthy("weird")).toBe(true);
    expect(webOverviewIsUnhealthy("healthy")).toBe(false);
  });

  it("sortWebOverviewServices 异常优先，同级按 node_id/name 稳定排序", () => {
    const list = [
      svc({ id: "a", status: "healthy", name: "z" }),
      svc({ id: "b", status: "down", node_id: "n2", name: "b-down" }),
      svc({ id: "c", status: "degraded", node_id: "n1", name: "c-deg" }),
      svc({ id: "d", status: "down", node_id: "n1", name: "a-down" }),
    ];
    const sorted = sortWebOverviewServices(list);
    expect(sorted.map((s) => s.id)).toEqual(["d", "b", "c", "a"]);
  });

  it("sortWebOverviewServices 对空数组/undefined 安全", () => {
    expect(sortWebOverviewServices([])).toEqual([]);
    expect(sortWebOverviewServices(undefined as unknown as WebOverviewService[])).toEqual([]);
  });
});

describe("filterWebOverviewServices", () => {
  const list = [
    svc({ id: "s1", kind: "nginx", status: "healthy", hostname: "web-01" }),
    svc({ id: "s2", kind: "mysql", status: "down", node_id: "n2", hostname: "db-02", name: "mysql primary" }),
    svc({ id: "s3", kind: "redis", status: "degraded", node_id: "n3", name: "redis cache" }),
  ];

  it("kind 筛选：常见 kind 精确匹配", () => {
    expect(filterWebOverviewServices(list, { kind: "nginx" }).map((s) => s.id)).toEqual(["s1"]);
    expect(filterWebOverviewServices(list, { kind: "mysql" }).map((s) => s.id)).toEqual(["s2"]);
  });

  it("kind=other 命中未知 kind", () => {
    expect(filterWebOverviewServices(list, { kind: "other" }).map((s) => s.id)).toEqual(["s3"]);
  });

  it("status=unhealthy 命中 down/degraded，排除 healthy", () => {
    expect(filterWebOverviewServices(list, { status: "unhealthy" }).map((s) => s.id).sort()).toEqual(["s2", "s3"]);
    expect(filterWebOverviewServices(list, { status: "healthy" }).map((s) => s.id)).toEqual(["s1"]);
  });

  it("关键词模糊匹配 hostname / name / node_id", () => {
    expect(filterWebOverviewServices(list, { keyword: "web-01" }).map((s) => s.id)).toEqual(["s1"]);
    expect(filterWebOverviewServices(list, { keyword: "MYSQL PRIMARY" }).map((s) => s.id)).toEqual(["s2"]);
    expect(filterWebOverviewServices(list, { keyword: "n3" }).map((s) => s.id)).toEqual(["s3"]);
  });

  it("组合筛选：kind + status + keyword", () => {
    expect(filterWebOverviewServices(list, { kind: "mysql", status: "down" }).map((s) => s.id)).toEqual(["s2"]);
    expect(filterWebOverviewServices(list, { kind: "mysql", status: "unhealthy", keyword: "primary" }).map((s) => s.id)).toEqual(["s2"]);
  });

  it("all + 空关键词等价于原样返回；空数组安全", () => {
    expect(filterWebOverviewServices(list, {}).length).toBe(3);
    expect(filterWebOverviewServices([], { kind: "other" })).toEqual([]);
  });
});

describe("filterWebOverviewNodes", () => {
  const nodes = [
    node({ node_id: "n1", hostname: "web-01" }),
    node({ node_id: "n2", hostname: "db-02" }),
    node({ node_id: "n3", hostname: "edge-03" }),
  ];
  const services = [
    svc({ node_id: "n2", name: "mysql primary" }),
    svc({ node_id: "n3", name: "redis cache" }),
  ];

  it("空关键词返回全部", () => {
    expect(filterWebOverviewNodes(nodes, services, "").map((n) => n.node_id)).toEqual(["n1", "n2", "n3"]);
    expect(filterWebOverviewNodes(nodes, services, "   ").map((n) => n.node_id)).toEqual(["n1", "n2", "n3"]);
  });

  it("匹配 hostname / node_id", () => {
    expect(filterWebOverviewNodes(nodes, services, "db-02").map((n) => n.node_id)).toEqual(["n2"]);
    expect(filterWebOverviewNodes(nodes, services, "N3").map((n) => n.node_id)).toEqual(["n3"]);
  });

  it("服务 name 命中时也保留对应节点行", () => {
    expect(filterWebOverviewNodes(nodes, services, "mysql").map((n) => n.node_id)).toEqual(["n2"]);
  });

  it("空节点列表安全", () => {
    expect(filterWebOverviewNodes([], services, "mysql")).toEqual([]);
  });
});

describe("KPI 格式化", () => {
  it("formatOverviewQps 千分位与小数策略", () => {
    expect(formatOverviewQps(0)).toBe("0");
    expect(formatOverviewQps(3.14)).toBe("3.1");
    expect(formatOverviewQps(9.95)).toBe("10");
    expect(formatOverviewQps(1234.5)).toBe("1,235");
    expect(formatOverviewQps(NaN)).toBe("0");
  });

  it("formatOverviewRss 字节转 MB/GB", () => {
    expect(formatOverviewRss(0)).toBe("0 MB");
    expect(formatOverviewRss(-1)).toBe("0 MB");
    expect(formatOverviewRss(512 * 1024 * 1024)).toBe("512.0 MB");
    expect(formatOverviewRss(3 * 1024 * 1024 * 1024)).toBe("3.00 GB");
    expect(formatOverviewRss(NaN)).toBe("0 MB");
  });
});

describe("normalizeWebOverviewResponse 空安全", () => {
  it("null/undefined/缺字段均给默认值", () => {
    const base = normalizeWebOverviewResponse(null);
    expect(base.nodes).toEqual([]);
    expect(base.services).toEqual([]);
    expect(base.summary.total_nodes).toBe(0);
    expect(base.collected_at_unix).toBe(0);

    const partial = normalizeWebOverviewResponse({ nodes: [node({})] } as Partial<WebOverviewResponse>);
    expect(partial.nodes.length).toBe(1);
    expect(partial.services).toEqual([]);
    expect(partial.summary.total_qps).toBe(0);
  });

  it("normalizeWebOverviewKindFilter 非法值回退 all；过滤器表含 other", () => {
    expect(normalizeWebOverviewKindFilter("mysql")).toBe("mysql");
    expect(normalizeWebOverviewKindFilter("redis")).toBe("all");
    expect(WEB_OVERVIEW_KIND_FILTERS.some((f) => f.id === "other")).toBe(true);
  });
});