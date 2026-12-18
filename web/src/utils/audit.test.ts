import { describe, expect, it } from "vitest";
import {
  AUDIT_CATEGORIES,
  ALL_CATEGORY_FILTERS,
  STATUS_FILTERS,
  REDACTED_PLACEHOLDER,
  auditRelativeTimeLabel,
  auditStatusTone,
  auditStatusLabel,
  authMethodLabel,
  authMethodTone,
  buildAuditParams,
  buildAuditQuery,
  categoryLabel,
  categoryTone,
  clampLimit,
  clampOffset,
  formatAuditTime,
  isRedactedValue,
  orderedDetailEntries,
  type CategoryFilterId,
} from "./audit";
import type { AuditCategory, AuditStatus } from "../types/backplane";

// 与本地时区无关的确定性时间断言辅助
const EXPECTED_TIME_RE = /^\d{4}\/\d{2}\/\d{2} \d{2}:\d{2}:\d{2}$/;

describe("分类标签与 tone", () => {
  it("AUDIT_CATEGORIES 包含 11 个分类", () => {
    expect(AUDIT_CATEGORIES).toHaveLength(11);
    expect(new Set(AUDIT_CATEGORIES).size).toBe(AUDIT_CATEGORIES.length);
  });

  it("每个分类都有非空中文 label 与 tone 样式", () => {
    for (const c of AUDIT_CATEGORIES) {
      expect(categoryLabel(c)).not.toBe(c); // 不应原样返回英文 id
      expect(categoryLabel(c).length).toBeGreaterThan(0);
      expect(categoryTone(c)).toContain("border-");
      expect(categoryTone(c)).toContain("text-");
    }
  });

  it("分类 label 语义抽查", () => {
    expect(categoryLabel("service")).toBe("服务管理");
    expect(categoryLabel("sources")).toBe("软件源");
    expect(categoryLabel("ai_endpoints")).toBe("AI 端点");
    expect(categoryLabel("webservices")).toBe("Web 服务");
    expect(categoryLabel("alerts")).toBe("告警操作");
    expect(categoryLabel("bmc_power")).toBe("BMC 电源");
    expect(categoryLabel("node_meta")).toBe("节点元数据");
    expect(categoryLabel("tokens")).toBe("令牌");
    expect(categoryLabel("net_probe")).toBe("网络探测");
    expect(categoryLabel("runtime")).toBe("容器与 VM");
  });

  it("未知分类原样返回且 tone 落到默认样式", () => {
    expect(categoryLabel("unknown_cat")).toBe("unknown_cat");
    expect(categoryTone("unknown_cat")).toContain("zinc");
  });

  it("ALL_CATEGORY_FILTERS 首项为 all 且覆盖所有分类", () => {
    expect(ALL_CATEGORY_FILTERS[0].id).toBe("all");
    expect(ALL_CATEGORY_FILTERS).toHaveLength(12);
    const ids = new Set(ALL_CATEGORY_FILTERS.map((f) => f.id));
    for (const c of AUDIT_CATEGORIES) expect(ids.has(c)).toBe(true);
  });

  it("STATUS_FILTERS 为 全部/成功/失败 三档", () => {
    expect(STATUS_FILTERS.map((f) => f.id)).toEqual(["all", "success", "failed"]);
    expect(STATUS_FILTERS.map((f) => f.label)).toEqual(["全部状态", "成功", "失败"]);
  });
});

describe("状态标签与 tone（2 状态全覆盖）", () => {
  const statuses: AuditStatus[] = ["success", "failed"];

  it("每个状态都有中文 label 与 tone 样式", () => {
    for (const s of statuses) {
      expect(auditStatusLabel(s)).not.toBe(s);
      expect(auditStatusLabel(s).length).toBeGreaterThan(0);
      expect(auditStatusTone(s)).toContain("border-");
      expect(auditStatusTone(s)).toContain("text-");
    }
  });

  it("成功=成功 / 失败=失败，且成功绿失败红", () => {
    expect(auditStatusLabel("success")).toBe("成功");
    expect(auditStatusLabel("failed")).toBe("失败");
    expect(auditStatusTone("success")).toContain("emerald");
    expect(auditStatusTone("failed")).toContain("rose");
  });

  it("未知状态原样返回且 tone 落到默认样式", () => {
    expect(auditStatusLabel("weird")).toBe("weird");
    expect(auditStatusTone("weird")).toContain("rose");
  });
});

describe("buildAuditParams / buildAuditQuery", () => {
  it("空筛选全部跳过，仅下发 clamp 后的 limit/offset", () => {
    expect(buildAuditParams({})).toEqual({ limit: "100", offset: "0" });
    expect(buildAuditParams({ category: "all", status: "all", node_id: "", q: "  " })).toEqual({
      limit: "100",
      offset: "0",
    });
    // 非法分类值非空时仍原样下发（后端会自行过滤）
    expect(buildAuditParams({ category: "bogus" as CategoryFilterId }).category).toBe("bogus");
    expect(buildAuditQuery({})).toBe("limit=100&offset=0");
  });

  it("完整筛选按契约 snake_case 拼参且值经 URL 编码", () => {
    const params = buildAuditParams({
      category: "bmc_power",
      node_id: "node-01",
      status: "failed",
      q: "ipmi 关机",
      limit: 20,
      offset: 40,
    });
    expect(params).toEqual({
      category: "bmc_power",
      node_id: "node-01",
      status: "failed",
      q: "ipmi 关机",
      limit: "20",
      offset: "40",
    });
    const qs = buildAuditQuery(params && {
      category: "bmc_power",
      node_id: "node-01",
      status: "failed",
      q: "a b&c=d",
    });
    expect(qs).toContain("category=bmc_power");
    expect(qs).toContain("q=a+b%26c%3Dd");
  });

  it("筛选值前后空白被 trim（trim 后为合法值）", () => {
    const params = buildAuditParams({
      category: "  service  " as CategoryFilterId,
      node_id: " node-9 ",
      q: "  reload ",
    });
    expect(params.category).toBe("service");
    expect(params.node_id).toBe("node-9");
    expect(params.q).toBe("reload");
  });

  it("limit clamp 边界：<=1 取 1，>=500 取 500，非法取默认 100", () => {
    expect(clampLimit(1)).toBe(1);
    expect(clampLimit(0)).toBe(1);
    expect(clampLimit(-5)).toBe(1);
    expect(clampLimit(500)).toBe(500);
    expect(clampLimit(501)).toBe(500);
    expect(clampLimit(10_000)).toBe(500);
    expect(clampLimit(250.7)).toBe(250);
    expect(clampLimit(undefined)).toBe(100);
    expect(clampLimit(NaN)).toBe(100);
    expect(clampLimit(Infinity)).toBe(100);
  });

  it("buildAuditParams 中 limit/offset 始终 clamp 后下发", () => {
    expect(buildAuditParams({ limit: 0 }).limit).toBe("1");
    expect(buildAuditParams({ limit: 999 }).limit).toBe("500");
    expect(buildAuditParams({ offset: -3 }).offset).toBe("0");
  });

  it("offset clamp：负数取 0，小数取整，非法取 0", () => {
    expect(clampOffset(0)).toBe(0);
    expect(clampOffset(-1)).toBe(0);
    expect(clampOffset(10.9)).toBe(10);
    expect(clampOffset(undefined)).toBe(0);
    expect(clampOffset(NaN)).toBe(0);
  });

  it("query string 不含前导 ?", () => {
    expect(buildAuditQuery({ category: "tokens" })).not.toMatch(/^\?/);
    expect(buildAuditQuery({ category: "tokens" }).startsWith("category=tokens&")).toBe(true);
  });

  it("F-02 归因参数：actor/credential_id trim 后非空才下发，since_ts/until_ts 取整且 >0 才下发", () => {
    const params = buildAuditParams({
      actor: "  admin  ",
      credential_id: " tok-9 ",
      since_ts: 1733000000.9,
      until_ts: 1733003600,
    });
    expect(params).toEqual({
      actor: "admin",
      credential_id: "tok-9",
      since_ts: "1733000000",
      until_ts: "1733003600",
      limit: "100",
      offset: "0",
    });
    // 空串/0/负数/NaN 跳过
    expect(
      buildAuditParams({ actor: "  ", credential_id: "", since_ts: 0, until_ts: -5 })
    ).toEqual({ limit: "100", offset: "0" });
    expect(buildAuditParams({ since_ts: Number.NaN }).since_ts).toBeUndefined();
    // query string 拼接顺序与编码
    const qs = buildAuditQuery({ actor: "a b", credential_id: "x&y", since_ts: 10, until_ts: 20 });
    expect(qs).toContain("actor=a+b");
    expect(qs).toContain("credential_id=x%26y");
    expect(qs).toContain("since_ts=10");
    expect(qs).toContain("until_ts=20");
  });
});

describe("凭据归因标签（F-02）", () => {
  it("authMethodLabel：pat/cookie/缺省/未知值", () => {
    expect(authMethodLabel("pat")).toBe("PAT 令牌");
    expect(authMethodLabel("cookie")).toBe("控制台会话");
    expect(authMethodLabel(undefined)).toBe("会话");
    expect(authMethodLabel("weird")).toBe("weird");
  });

  it("authMethodTone：pat 紫色徽标，cookie/未知中性色", () => {
    expect(authMethodTone("pat")).toContain("violet");
    expect(authMethodTone("cookie")).toContain("zinc");
    expect(authMethodTone(undefined)).toContain("zinc");
  });
});

describe("时间格式化", () => {
  it("formatAuditTime 0/undefined/负数显示 -", () => {
    expect(formatAuditTime()).toBe("-");
    expect(formatAuditTime(0)).toBe("-");
    expect(formatAuditTime(-1)).toBe("-");
  });

  it("formatAuditTime 输出本地 YYYY/MM/DD HH:MM:SS", () => {
    expect(formatAuditTime(1700000000)).toMatch(EXPECTED_TIME_RE);
    const d = new Date(1700000000 * 1000);
    const pad = (n: number) => String(n).padStart(2, "0");
    expect(formatAuditTime(1700000000)).toBe(
      `${d.getFullYear()}/${pad(d.getMonth() + 1)}/${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
    );
  });

  it("auditRelativeTimeLabel 分钟/小时/天/刚刚分档，未来时间按 0 处理", () => {
    const base = 1_700_000_000;
    expect(auditRelativeTimeLabel(base - 5, base)).toBe("刚刚");
    expect(auditRelativeTimeLabel(base - 59, base)).toBe("刚刚");
    expect(auditRelativeTimeLabel(base - 60, base)).toBe("1 分钟前");
    expect(auditRelativeTimeLabel(base - 3599, base)).toBe("59 分钟前");
    expect(auditRelativeTimeLabel(base - 3600, base)).toBe("1 小时前");
    expect(auditRelativeTimeLabel(base - 86399, base)).toBe("23 小时前");
    expect(auditRelativeTimeLabel(base - 86400, base)).toBe("1 天前");
    expect(auditRelativeTimeLabel(base + 100, base)).toBe("刚刚");
  });
});

describe("detail 脱敏识别与有序展示", () => {
  it("isRedactedValue 识别 <redacted> 占位符（含嵌套子串）", () => {
    expect(isRedactedValue(REDACTED_PLACEHOLDER)).toBe(true);
    expect(isRedactedValue(`password=${REDACTED_PLACEHOLDER}`)).toBe(true);
    expect(isRedactedValue("plain-value")).toBe(false);
    expect(isRedactedValue("")).toBe(false);
  });

  it("orderedDetailEntries 空/undefined 返回 []", () => {
    expect(orderedDetailEntries()).toEqual([]);
    expect(orderedDetailEntries(undefined)).toEqual([]);
    expect(orderedDetailEntries({})).toEqual([]);
  });

  it("orderedDetailEntries 按 key 字典序排序并标记脱敏", () => {
    const entries = orderedDetailEntries({
      user: "root",
      password: REDACTED_PLACEHOLDER,
      method: "ipmitool",
      token: `Bearer ${REDACTED_PLACEHOLDER}`,
    });
    expect(entries.map((e) => e.key)).toEqual(["method", "password", "token", "user"]);
    expect(entries[1]).toEqual({ key: "password", value: REDACTED_PLACEHOLDER, redacted: true });
    expect(entries[2]).toEqual({ key: "token", value: `Bearer ${REDACTED_PLACEHOLDER}`, redacted: true });
    expect(entries[0]).toEqual({ key: "method", value: "ipmitool", redacted: false });
    expect(entries[3]).toEqual({ key: "user", value: "root", redacted: false });
  });
});

describe("类型完备性（冻结契约）", () => {
  it("AuditCategory 与 AuditStatus 的标签映射覆盖每个取值", () => {
    const labels: Record<AuditCategory, string> = {
      service: categoryLabel("service"),
      sources: categoryLabel("sources"),
      ai_endpoints: categoryLabel("ai_endpoints"),
      webservices: categoryLabel("webservices"),
      alerts: categoryLabel("alerts"),
      bmc_power: categoryLabel("bmc_power"),
      node_meta: categoryLabel("node_meta"),
      tokens: categoryLabel("tokens"),
      net_probe: categoryLabel("net_probe"),
      runtime: categoryLabel("runtime"),
      operations: categoryLabel("operations"),
    };
    expect(Object.keys(labels)).toHaveLength(11);
    const statusLabels: Record<AuditStatus, string> = {
      success: auditStatusLabel("success"),
      failed: auditStatusLabel("failed"),
    };
    expect(Object.keys(statusLabels)).toHaveLength(2);
  });
});