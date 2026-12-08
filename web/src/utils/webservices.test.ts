import { describe, expect, it } from "vitest";
import type { WebSvcDiscovery, WebSvcMetric } from "../types/backplane";
import {
  buildWebSvcTargetPayload,
  commonWebSvcMetrics,
  coreWebSvcMetrics,
  emptyWebSvcTargetForm,
  filterWebSvcRowsByKind,
  formatCollectedAt,
  mergeWebSvcRows,
  normalizeWebSvcKind,
  normalizeWebSvcKindFilter,
  orderedWebSvcKinds,
  webSvcRowsStatusSummary,
  webSvcStatusBadge,
  webSvcStatusSourceBadge,
  webSvcTargetViewToForm,
  webservicesUnavailableHint,
  WEBSVC_KIND_FILTERS,
  validateWebSvcTargetForm,
  type WebSvcTargetFormInput,
} from "./webservices";

function discovery(partial: Partial<WebSvcDiscovery>): WebSvcDiscovery {
  return {
    id: "d1",
    kind: "nginx",
    name: "nginx main",
    pids: [1234],
    listen_ports: [80, 443],
    endpoints: ["http://127.0.0.1:80/nginx_status"],
    has_credentials: false,
    ...partial,
  };
}

function metric(partial: Partial<WebSvcMetric>): WebSvcMetric {
  return {
    id: "d1",
    kind: "nginx",
    name: "nginx main",
    status: "healthy",
    status_source: "stub_status",
    collected_at_unix: 1750000000,
    worker_count: 4,
    rss_bytes: 33 * 1024 * 1024,
    threads: 5,
    open_fds: 64,
    active_conns: 10,
    listen_queue: 0,
    max_children_reached: false,
    requests_total: 123456,
    requests_per_sec: 3.5,
    slow_queries: 0,
    threads_running: 0,
    max_connections: 0,
    connection_usage_pct: 0,
    buffer_pool_hit_pct: 0,
    busy_workers: 0,
    idle_workers: 0,
    reading: 1,
    writing: 2,
    waiting: 7,
    ...partial,
  };
}

describe("WEBSVC_KIND_FILTERS / normalization", () => {
  it("covers all five kinds plus all", () => {
    expect(WEBSVC_KIND_FILTERS.map((f) => f.id)).toEqual([
      "all",
      "nginx",
      "apache",
      "php-fpm",
      "mysql",
      "tomcat",
    ]);
  });

  it("normalizeWebSvcKindFilter falls back to all for unknown values", () => {
    expect(normalizeWebSvcKindFilter("mysql")).toBe("mysql");
    expect(normalizeWebSvcKindFilter("redis")).toBe("all");
    expect(normalizeWebSvcKindFilter("")).toBe("all");
  });

  it("normalizeWebSvcKind rejects unknown kinds", () => {
    expect(normalizeWebSvcKind("php-fpm")).toBe("php-fpm");
    expect(normalizeWebSvcKind("haproxy")).toBeNull();
  });

  it("orderedWebSvcKinds returns the canonical order", () => {
    expect(orderedWebSvcKinds()).toEqual(["nginx", "apache", "php-fpm", "mysql", "tomcat"]);
  });
});

describe("webSvcStatusBadge", () => {
  it("maps the four frozen statuses to distinct tones", () => {
    expect(webSvcStatusBadge("healthy").label).toBe("healthy");
    expect(webSvcStatusBadge("healthy").cls).toContain("emerald");
    expect(webSvcStatusBadge("degraded").cls).toContain("amber");
    expect(webSvcStatusBadge("down").cls).toContain("red");
    expect(webSvcStatusBadge("partial").cls).toContain("sky");
  });

  it("falls back to neutral badge for unknown status", () => {
    const badge = webSvcStatusBadge("weird");
    expect(badge.label).toBe("weird");
    expect(badge.cls).toContain("zinc");
    expect(webSvcStatusBadge("").label).toBe("unknown");
  });
});

describe("webSvcStatusSourceBadge", () => {
  it("recognizes known probe sources", () => {
    expect(webSvcStatusSourceBadge("stub_status").label).toBe("stub_status");
    expect(webSvcStatusSourceBadge("mod_status").cls).toContain("emerald");
    expect(webSvcStatusSourceBadge("mysqladmin").label).toBe("mysqladmin");
    expect(webSvcStatusSourceBadge("process_probe").label).toBe("进程探测");
    expect(webSvcStatusSourceBadge("process_probe").cls).toContain("zinc");
    expect(webSvcStatusSourceBadge("unavailable").cls).toContain("red");
    expect(webSvcStatusSourceBadge("status_socket").cls).toContain("sky");
  });

  it("falls back for unknown sources", () => {
    const badge = webSvcStatusSourceBadge("haproxy_socket");
    expect(badge.label).toBe("haproxy_socket");
    expect(badge.cls).toContain("zinc");
    expect(webSvcStatusSourceBadge("").label).toBe("unknown");
  });
});

describe("webservicesUnavailableHint", () => {
  it("returns null when no reason", () => {
    expect(webservicesUnavailableHint(undefined)).toBeNull();
    expect(webservicesUnavailableHint("")).toBeNull();
    expect(webservicesUnavailableHint("   ")).toBeNull();
  });

  it("maps credential-related reasons to guidance about read-only credentials", () => {
    const hint = webservicesUnavailableHint("no credentials configured for this target");
    expect(hint).toContain("尚未配置只读凭据");
    expect(hint).toContain("进程/端口探测数据");
  });

  it("maps timeout / connect / 403 / 404 / parse / missing / unsupported reasons", () => {
    expect(webservicesUnavailableHint("dial tcp 10.0.0.2:9101: connect: connection refused")).toContain("无法连接状态端点");
    expect(webservicesUnavailableHint("probe timeout after 5s")).toContain("状态探测超时");
    expect(webservicesUnavailableHint("HTTP 403 Forbidden")).toContain("403");
    expect(webservicesUnavailableHint("HTTP 404 page not found")).toContain("404");
    expect(webservicesUnavailableHint("failed to parse stub_status output")).toContain("解析失败");
    expect(webservicesUnavailableHint("no such process: php-fpm")).toContain("未找到目标服务");
    expect(webservicesUnavailableHint("platform unsupported for jmx probes")).toContain("不支持");
  });

  it("routes 'target not found' / 'service not found' to the service-missing branch, not the 404 branch", () => {
    // 回归：两个 reason 同时命中 "not found"，必须明确归属到「未找到目标服务」而非 404
    expect(webservicesUnavailableHint("target not found: t1")).toContain("未找到目标服务");
    expect(webservicesUnavailableHint("service not found: php-fpm")).toContain("未找到目标服务");
    // 纯 404（无 "not found" 关键词）仍落 404 分支
    expect(webservicesUnavailableHint("HTTP 404 status endpoint disabled")).toContain("404");
  });

  it("passes through unrecognized reasons verbatim", () => {
    expect(webservicesUnavailableHint("some exotic probe failure")).toBe("some exotic probe failure");
  });
});

describe("buildWebSvcTargetPayload (credential masking)", () => {
  function form(partial: Partial<WebSvcTargetFormInput>): WebSvcTargetFormInput {
    return { ...emptyWebSvcTargetForm(), ...partial };
  }

  it("omits empty fields and preserves node id", () => {
    const payload = buildWebSvcTargetPayload("node-1", form({ name: " main nginx " }));
    expect(payload).toEqual({
      id: "",
      node_id: "node-1",
      kind: "nginx",
      name: "main nginx",
      enabled: true,
    });
    expect(payload.password).toBeUndefined();
    expect(payload.port).toBeUndefined();
  });

  it("omits password when left blank so server keeps existing value", () => {
    const payload = buildWebSvcTargetPayload(
      "node-1",
      form({
        id: "t1",
        name: "mysql prod",
        kind: "mysql",
        host: "db.internal",
        port: "3306",
        username: "monitor_ro",
        password: "",
      })
    );
    expect("password" in payload).toBe(false);
    expect(payload.host).toBe("db.internal");
    expect(payload.port).toBe(3306);
    expect(payload.username).toBe("monitor_ro");
  });

  it("includes password only when provided", () => {
    const payload = buildWebSvcTargetPayload(
      "node-1",
      form({ name: "mysql", kind: "mysql", host: "h", password: "s3cret" })
    );
    expect(payload.password).toBe("s3cret");
  });

  it("trims fields and drops invalid ports", () => {
    const ok = buildWebSvcTargetPayload("n", form({ name: "x", host: " h ", port: " 8080 " }));
    expect(ok.host).toBe("h");
    expect(ok.port).toBe(8080);
    const bad = buildWebSvcTargetPayload("n", form({ name: "x", host: "h", port: "99999" }));
    expect(bad.port).toBeUndefined();
    const neg = buildWebSvcTargetPayload("n", form({ name: "x", host: "h", port: "0" }));
    expect(neg.port).toBeUndefined();
  });

  it("keeps api_key when trimmed non-empty", () => {
    const payload = buildWebSvcTargetPayload("n", form({ name: "x", host: "h", api_key: " ak " }));
    expect(payload.api_key).toBe("ak");
  });
});

describe("validateWebSvcTargetForm", () => {
  function form(partial: Partial<WebSvcTargetFormInput>): WebSvcTargetFormInput {
    return { ...emptyWebSvcTargetForm(), ...partial };
  }

  it("requires a name", () => {
    expect(validateWebSvcTargetForm(form({ name: "  " }))).toContain("名称");
  });

  it("requires at least one probe method", () => {
    expect(validateWebSvcTargetForm(form({ name: "nginx" }))).toContain("探测方式");
    expect(validateWebSvcTargetForm(form({ name: "nginx", status_url: "http://x/s" }))).toBeNull();
    expect(validateWebSvcTargetForm(form({ name: "nginx", socket_path: "/run/php-fpm.sock" }))).toBeNull();
    expect(validateWebSvcTargetForm(form({ name: "nginx", host: "10.0.0.1" }))).toBeNull();
  });

  it("rejects malformed ports", () => {
    expect(validateWebSvcTargetForm(form({ name: "x", host: "h", port: "abc" }))).toContain("端口");
    expect(validateWebSvcTargetForm(form({ name: "x", host: "h", port: "-1" }))).toContain("端口");
  });
});

describe("webSvcTargetViewToForm", () => {
  it("never pre-fills password / api_key and restores editable fields", () => {
    const f = webSvcTargetViewToForm({
      id: "t1",
      node_id: "n1",
      kind: "mysql",
      name: "mysql prod",
      host: "db",
      port: 3306,
      username: "ro",
      has_password: true,
      enabled: false,
      api_key: "ak",
    });
    expect(f.id).toBe("t1");
    expect(f.password).toBe("");
    // api_key 与密码一致为 write-only 语义：视图即使带回也不回填
    expect(f.api_key).toBe("");
    expect(f.port).toBe("3306");
    expect(f.enabled).toBe(false);
    expect(f.status_url).toBe("");
  });

  it("omits optional fields safely", () => {
    const f = webSvcTargetViewToForm({ id: "t2", node_id: "n1", kind: "nginx", name: "n", has_password: false, enabled: true });
    expect(f.port).toBe("");
    expect(f.socket_path).toBe("");
  });
});

describe("coreWebSvcMetrics", () => {
  it("nginx shows active conns, reading/writing/waiting and rps", () => {
    const m = coreWebSvcMetrics(metric({ kind: "nginx" }));
    const keys = m.map((x) => x.key);
    expect(keys).toEqual(["active_conns", "conn_detail", "rps"]);
    expect(m[1].value).toBe("1 / 2 / 7");
    expect(m[2].value).toBe("3.5 req/s");
  });

  it("apache shows busy/idle workers and rps with saturation tone", () => {
    const m = coreWebSvcMetrics(metric({ kind: "apache", busy_workers: 8, idle_workers: 0 }));
    expect(m[0].value).toBe("8 / 0");
    expect(m[0].tone).toBe("warn");
  });

  it("php-fpm shows listen queue, max children and workers", () => {
    const m = coreWebSvcMetrics(
      metric({ kind: "php-fpm", listen_queue: 5, max_children_reached: true, worker_count: 12 })
    );
    expect(m[0].key).toBe("listen_queue");
    expect(m[0].tone).toBe("warn");
    expect(m[1].value).toBe("已达上限");
    expect(m[1].tone).toBe("bad");
    expect(m[2].value).toBe("12");
  });

  it("mysql shows the six metrics with usage tones", () => {
    const m = coreWebSvcMetrics(
      metric({
        kind: "mysql",
        threads_running: 3,
        active_conns: 90,
        max_connections: 100,
        connection_usage_pct: 90,
        slow_queries: 7,
        buffer_pool_hit_pct: 99.1,
      })
    );
    const byKey = new Map(m.map((x) => [x.key, x]));
    expect(byKey.get("threads_running")?.value).toBe("3");
    expect(byKey.get("conns")?.value).toBe("90 / 100");
    expect(byKey.get("conns")?.tone).toBe("bad");
    expect(byKey.get("usage")?.value).toBe("90.0%");
    expect(byKey.get("slow_queries")?.value).toBe("7");
    expect(byKey.get("bp_hit")?.value).toBe("99.1%");
  });

  it("mysql warns on moderate usage and low buffer pool hit rate", () => {
    const m = coreWebSvcMetrics(
      metric({
        kind: "mysql",
        connection_usage_pct: 70,
        buffer_pool_hit_pct: 80,
        active_conns: 70,
        max_connections: 100,
      })
    );
    const byKey = new Map(m.map((x) => [x.key, x]));
    expect(byKey.get("conns")?.tone).toBe("warn");
    expect(byKey.get("bp_hit")?.tone).toBe("warn");
  });

  it("mysql hides zero buffer pool hit rate", () => {
    const m = coreWebSvcMetrics(metric({ kind: "mysql", buffer_pool_hit_pct: 0 }));
    expect(m.find((x) => x.key === "bp_hit")?.value).toBe("-");
  });

  it("tomcat shows threads, active conns and rss", () => {
    const m = coreWebSvcMetrics(metric({ kind: "tomcat", threads: 25, active_conns: 4, rss_bytes: 512 * 1024 * 1024 }));
    const byKey = new Map(m.map((x) => [x.key, x]));
    expect(byKey.get("threads")?.value).toBe("25");
    expect(byKey.get("active_conns")?.value).toBe("4");
    expect(byKey.get("rss")?.value).toBe("512 MiB");
  });
});

describe("commonWebSvcMetrics", () => {
  it("shows worker count, rss and open fds for every kind", () => {
    const m = commonWebSvcMetrics(metric({ worker_count: 3, rss_bytes: 1024, open_fds: 12 }));
    const byKey = new Map(m.map((x) => [x.key, x]));
    expect(byKey.get("worker_count")?.value).toBe("3");
    expect(byKey.get("rss_bytes")?.value).toBe("1.0 KiB");
    expect(byKey.get("open_fds")?.value).toBe("12");
  });
});

describe("mergeWebSvcRows", () => {
  it("merges discovery with matching metric by id", () => {
    const rows = mergeWebSvcRows([discovery({})], [metric({})]);
    expect(rows).toHaveLength(1);
    expect(rows[0].hasMetric).toBe(true);
    expect(rows[0].metric?.status).toBe("healthy");
    expect(rows[0].discovery?.pids).toEqual([1234]);
  });

  it("marks discoveries without metrics as partial placeholder", () => {
    const rows = mergeWebSvcRows([discovery({})], []);
    expect(rows[0].hasMetric).toBe(false);
    expect(rows[0].status).toBe("partial");
    expect(rows[0].metric).toBeUndefined();
  });

  it("keeps orphan metrics without discovery (custom target)", () => {
    const rows = mergeWebSvcRows([], [metric({ id: "t9", name: "custom nginx" })]);
    expect(rows).toHaveLength(1);
    expect(rows[0].id).toBe("t9");
    expect(rows[0].name).toBe("custom nginx");
    expect(rows[0].hasMetric).toBe(true);
  });

  it("sorts rows by canonical kind order then name", () => {
    const rows = mergeWebSvcRows(
      [
        discovery({ id: "a", kind: "tomcat", name: "tc" }),
        discovery({ id: "b", kind: "mysql", name: "zz mysql" }),
        discovery({ id: "c", kind: "mysql", name: "aa mysql" }),
      ],
      []
    );
    expect(rows.map((r) => r.name)).toEqual(["aa mysql", "zz mysql", "tc"]);
  });

  it("filterWebSvcRowsByKind filters and pass-through all", () => {
    const rows = mergeWebSvcRows(
      [discovery({ id: "a", kind: "nginx" }), discovery({ id: "b", kind: "mysql" })],
      []
    );
    expect(filterWebSvcRowsByKind(rows, "all")).toHaveLength(2);
    expect(filterWebSvcRowsByKind(rows, "mysql")).toHaveLength(1);
    expect(filterWebSvcRowsByKind(rows, "mysql")[0].id).toBe("b");
  });

  it("webSvcRowsStatusSummary tallies statuses", () => {
    const rows = mergeWebSvcRows(
      [discovery({ id: "a", status: "healthy" }), discovery({ id: "b", status: "down" }), discovery({ id: "c" })],
      [metric({ id: "a", status: "healthy" }), metric({ id: "b", status: "down" }), metric({ id: "c", status: "degraded" })]
    );
    expect(webSvcRowsStatusSummary(rows)).toEqual({ healthy: 1, degraded: 1, down: 1, partial: 0 });
  });
});

describe("formatCollectedAt", () => {
  const now = 1750000060 * 1000;

  it("handles missing timestamps", () => {
    expect(formatCollectedAt(undefined)).toBe("尚未采集");
    expect(formatCollectedAt(0)).toBe("尚未采集");
  });

  it("formats relative ages", () => {
    expect(formatCollectedAt(1750000058, now)).toBe("刚刚更新");
    expect(formatCollectedAt(1750000030, now)).toBe("30 秒前");
    expect(formatCollectedAt(1750000000, now)).toBe("1 分钟前");
    expect(formatCollectedAt(1750000060 - 7200, now)).toBe("2 小时前");
  });

  it("clamps future timestamps to zero seconds", () => {
    expect(formatCollectedAt(1750000100, now)).toBe("刚刚更新");
  });
});