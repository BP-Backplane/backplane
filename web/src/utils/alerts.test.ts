import { describe, expect, it } from "vitest";
import {
  EMPTY_ALERT_FILTER,
  STATUS_FILTERS,
  SEVERITY_FILTERS,
  alertTypeLabel,
  buildWebhookBody,
  countByStatus,
  filterAlertEvents,
  firingCount,
  formatUnixTime,
  isValidWebhookUrl,
  normalizeRuleDraft,
  parseNonNegativeInt,
  parseThreshold,
  relativeTimeLabel,
  ruleParamsSummary,
  rulePatchBody,
  severityLabel,
  severityTone,
  statusLabel,
  statusTone,
  webhookKindLabel,
  type AlertFilterState,
} from "./alerts";
import type { AlertEvent, AlertSeverity, AlertStatus, WebhookKind } from "../types/backplane";

function event(partial: Partial<AlertEvent>): AlertEvent {
  return {
    id: "e1",
    rule_id: "r1",
    rule_type: "cpu_high",
    node_id: "node-a",
    hostname: "host-a",
    severity: "warning",
    title: "CPU 高负载",
    detail: "load 9.5",
    status: "firing",
    triggered_at_unix: 1700000000,
    ...partial,
  };
}

describe("filterAlertEvents / matchesAlertFilter", () => {
  const events: AlertEvent[] = [
    event({ id: "1", status: "firing", severity: "critical", title: "CPU 高负载", detail: "load 9.5", hostname: "alpha", node_id: "node-x" }),
    event({ id: "2", status: "resolved", severity: "info", title: "节点离线", node_id: "node-b", hostname: "beta" }),
    event({ id: "3", status: "acked", severity: "warning", title: "温度过高", detail: "温度 82℃", node_id: "node-c", hostname: "gamma" }),
  ];
  const filter = (over: Partial<AlertFilterState>): AlertFilterState => ({ ...EMPTY_ALERT_FILTER, ...over });

  it("empty filter keeps all events (including empty list)", () => {
    expect(filterAlertEvents(events, EMPTY_ALERT_FILTER)).toHaveLength(3);
    expect(filterAlertEvents([], EMPTY_ALERT_FILTER)).toEqual([]);
  });
  it("status filter", () => {
    expect(filterAlertEvents(events, filter({ status: "firing" })).map((e) => e.id)).toEqual(["1"]);
    expect(filterAlertEvents(events, filter({ status: "resolved" })).map((e) => e.id)).toEqual(["2"]);
    expect(filterAlertEvents(events, filter({ status: "acked" })).map((e) => e.id)).toEqual(["3"]);
  });
  it("severity filter", () => {
    expect(filterAlertEvents(events, filter({ severity: "critical" })).map((e) => e.id)).toEqual(["1"]);
    expect(filterAlertEvents(events, filter({ severity: "info" })).map((e) => e.id)).toEqual(["2"]);
  });
  it("keyword matches title/detail/hostname/node_id case-insensitively", () => {
    expect(filterAlertEvents(events, filter({ keyword: "cpu" })).map((e) => e.id)).toEqual(["1"]);
    expect(filterAlertEvents(events, filter({ keyword: "82" })).map((e) => e.id)).toEqual(["3"]);
    expect(filterAlertEvents(events, filter({ keyword: "ALPHA" })).map((e) => e.id)).toEqual(["1"]);
    expect(filterAlertEvents(events, filter({ keyword: "node-b" })).map((e) => e.id)).toEqual(["2"]);
    expect(filterAlertEvents(events, filter({ keyword: "  " }))).toHaveLength(3); // 空白关键词视为未填
    expect(filterAlertEvents(events, filter({ keyword: "不存在" }))).toEqual([]);
  });
  it("filters combine with AND", () => {
    expect(filterAlertEvents(events, filter({ status: "firing", severity: "info" }))).toEqual([]);
    expect(filterAlertEvents(events, filter({ status: "firing", severity: "critical", keyword: "node-x" })).map((e) => e.id)).toEqual(["1"]);
  });
});

describe("countByStatus / firingCount", () => {
  it("counts per status and all", () => {
    const counts = countByStatus([
      event({ status: "firing" }),
      event({ status: "firing" }),
      event({ status: "acked" }),
      event({ status: "resolved" }),
    ]);
    expect(counts.all).toBe(4);
    expect(counts.firing).toBe(2);
    expect(counts.acked).toBe(1);
    expect(counts.resolved).toBe(1);
  });
  it("empty list yields all-zero counts", () => {
    const counts = countByStatus([]);
    for (const f of STATUS_FILTERS) expect(counts[f.id]).toBe(0);
    expect(counts.all).toBe(0);
    expect(counts.firing).toBe(0);
  });
  it("every declared status/severity filter has stable ids", () => {
    for (const f of STATUS_FILTERS) expect(["all", "firing", "acked", "resolved"]).toContain(f.id);
    for (const f of SEVERITY_FILTERS) expect(["all", "info", "warning", "critical"]).toContain(f.id);
  });
  it("firingCount only counts firing events", () => {
    expect(firingCount([event({ status: "firing" }), event({ status: "acked" }), event({ status: "resolved" })])).toBe(1);
    expect(firingCount([])).toBe(0);
  });
});

describe("中文标签与样式映射", () => {
  it("severity labels/tones cover all severities", () => {
    const severities: AlertSeverity[] = ["info", "warning", "critical"];
    for (const s of severities) {
      expect(severityLabel(s)).toBeTruthy();
      expect(severityTone(s)).toContain("border-");
    }
    expect(severityLabel("critical")).toBe("严重");
    expect(severityTone("warning")).toBe(severityTone("warning"));
    // 非法 severity 不崩溃：label 原样、tone 回退 info
    expect(severityLabel("bogus")).toBe("bogus");
    expect(severityTone("bogus")).toBe(severityTone("info"));
  });
  it("status labels/tones cover all statuses", () => {
    const statuses: AlertStatus[] = ["firing", "resolved", "acked"];
    for (const s of statuses) {
      expect(statusLabel(s)).toBeTruthy();
      expect(statusTone(s)).toContain("border-");
    }
    expect(statusLabel("firing")).toBe("触发中");
    expect(statusTone("bogus")).toBe(statusTone("resolved"));
  });
  it("alert type labels", () => {
    expect(alertTypeLabel("node_offline")).toBe("节点离线");
    expect(alertTypeLabel("disk_io_saturation")).toBeTruthy();
    expect(alertTypeLabel("unknown_type")).toBe("unknown_type");
  });
  it("webhook kind labels", () => {
    expect(webhookKindLabel("feishu")).toBe("飞书");
    expect(webhookKindLabel("dingtalk")).toBe("钉钉");
    expect(webhookKindLabel("slack")).toBe("Slack");
    expect(webhookKindLabel("generic")).toBeTruthy();
    expect(webhookKindLabel("bogus")).toBe("bogus");
  });
});

describe("规则参数校验与归一化", () => {
  const base = {
    type: "cpu_high" as const,
    severity: "warning",
    threshold: "90",
    duration_sec: "300",
    cooldown_sec: "600",
    window: "",
    min_requests: "",
    metric: "",
    service_id: "",
  };

  it("valid draft normalizes to numbers", () => {
    const res = normalizeRuleDraft(base);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.rule).toEqual({ severity: "warning", threshold: 90, duration_sec: 300, cooldown_sec: 600 });
  });
  it("illegal severity fails", () => {
    const res = normalizeRuleDraft({ ...base, severity: "fatal" });
    expect(res.ok).toBe(false);
    if (res.ok) return;
    expect(res.errors.some((e) => e.includes("级别非法"))).toBe(true);
  });
  it("threshold out-of-range or non-numeric fails", () => {
    expect(normalizeRuleDraft({ ...base, threshold: "-1" }).ok).toBe(false);
    expect(normalizeRuleDraft({ ...base, threshold: "abc" }).ok).toBe(false);
    expect(normalizeRuleDraft({ ...base, threshold: "NaN" }).ok).toBe(false);
    expect(normalizeRuleDraft({ ...base, threshold: "Infinity" }).ok).toBe(false);
    // 留空合法（表示规则无阈值语义）；小数合法
    const empty = normalizeRuleDraft({ ...base, threshold: "" });
    expect(empty.ok).toBe(true);
    if (empty.ok) expect(empty.rule.threshold).toBeUndefined();
    expect(normalizeRuleDraft({ ...base, threshold: "88.5" }).ok).toBe(true);
  });
  it("negative / non-integer duration & cooldown fail", () => {
    expect(normalizeRuleDraft({ ...base, duration_sec: "-1" }).ok).toBe(false);
    expect(normalizeRuleDraft({ ...base, duration_sec: "1.5" }).ok).toBe(false);
    expect(normalizeRuleDraft({ ...base, cooldown_sec: "-30" }).ok).toBe(false);
    expect(normalizeRuleDraft({ ...base, cooldown_sec: "x" }).ok).toBe(false);
    // 0 是合法非负整数
    const zero = normalizeRuleDraft({ ...base, duration_sec: "0" });
    expect(zero.ok).toBe(true);
    if (zero.ok) expect(zero.rule.duration_sec).toBe(0);
  });
  it("multiple errors are all reported", () => {
    const res = normalizeRuleDraft({ ...base, severity: "bad", threshold: "-5", duration_sec: "-1", cooldown_sec: "x" });
    expect(res.ok).toBe(false);
    if (res.ok) return;
    expect(res.errors.length).toBeGreaterThanOrEqual(4);
  });
  it("parseNonNegativeInt boundary", () => {
    expect(parseNonNegativeInt("0")).toBe(0);
    expect(parseNonNegativeInt("12")).toBe(12);
    expect(parseNonNegativeInt("")).toBeNull();
    expect(parseNonNegativeInt("  7 ")).toBe(7);
    expect(parseNonNegativeInt("-1")).toBeNull();
    expect(parseNonNegativeInt("1.0")).toBeNull();
    expect(parseNonNegativeInt("abc")).toBeNull();
  });
  it("parseThreshold boundary", () => {
    expect(parseThreshold("").ok).toBe(true);
    expect(parseThreshold("0").ok).toBe(true);
    expect(parseThreshold("-0.5").ok).toBe(false);
    expect(parseThreshold("1e3").ok).toBe(true);
  });
  it("rulePatchBody emits snake_case with only set fields", () => {
    const res = normalizeRuleDraft(base);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(rulePatchBody(res.rule)).toEqual({
      severity: "warning",
      threshold: 90,
      duration_sec: 300,
      cooldown_sec: 600,
    });
    expect(rulePatchBody({ severity: "info" })).toEqual({ severity: "info" });
  });
  it("rulePatchBody keeps explicit threshold 0 in the patch body", () => {
    // 阈值 0 是合法值，必须原样下发（不能被当作缺省字段丢弃）
    const res = normalizeRuleDraft({ ...base, threshold: "0" });
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    const body = rulePatchBody(res.rule);
    expect(body.threshold).toBe(0);
    expect("threshold" in body).toBe(true);
    expect(rulePatchBody(res.rule)).toMatchObject({ threshold: 0 });
  });

  it("AI error-rate rule requires window in whitelist and threshold in (0,100]", () => {
    const ok = normalizeRuleDraft({ ...base, type: "ai_error_rate_high", threshold: "5", window: "5m", min_requests: "20" });
    expect(ok.ok).toBe(true);
    if (!ok.ok) return;
    expect(ok.rule).toMatchObject({ window: "5m", threshold: 5, min_requests: 20 });

    expect(normalizeRuleDraft({ ...base, type: "ai_error_rate_high", threshold: "5", window: "2h" }).ok).toBe(false);
    expect(normalizeRuleDraft({ ...base, type: "ai_error_rate_high", threshold: "0", window: "5m" }).ok).toBe(false);
    expect(normalizeRuleDraft({ ...base, type: "ai_error_rate_high", threshold: "101", window: "5m" }).ok).toBe(false);
    expect(normalizeRuleDraft({ ...base, type: "ai_error_rate_high", threshold: "", window: "5m" }).ok).toBe(false);
    expect(normalizeRuleDraft({ ...base, type: "ai_error_rate_high", threshold: "5", window: "5m", min_requests: "0" }).ok).toBe(false);
    expect(normalizeRuleDraft({ ...base, type: "ai_error_rate_high", threshold: "5", window: "5m", min_requests: "1.5" }).ok).toBe(false);
  });

  it("AI regression rule validates window and metric", () => {
    const ok = normalizeRuleDraft({ ...base, type: "ai_regression", threshold: "", window: "1h", metric: "ttft", service_id: "qwen" });
    expect(ok.ok).toBe(true);
    if (!ok.ok) return;
    expect(ok.rule).toMatchObject({ window: "1h", metric: "ttft", service_id: "qwen" });

    expect(normalizeRuleDraft({ ...base, type: "ai_regression", threshold: "", window: "5m" }).ok).toBe(false);
    expect(normalizeRuleDraft({ ...base, type: "ai_regression", threshold: "", window: "1h", metric: "bogus" }).ok).toBe(false);
    // 留空 metric = 全部指标，合法
    expect(normalizeRuleDraft({ ...base, type: "ai_regression", threshold: "", window: "1h", metric: "" }).ok).toBe(true);
  });

  it("rulePatchBody includes AI fields when set", () => {
    const res = normalizeRuleDraft({ ...base, type: "ai_error_rate_high", threshold: "5", window: "15m", min_requests: "50", service_id: "svc" });
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(rulePatchBody(res.rule)).toEqual({
      severity: "warning",
      threshold: 5,
      duration_sec: 300,
      cooldown_sec: 600,
      window: "15m",
      min_requests: 50,
      service_id: "svc",
    });
  });

  it("AI filters clear explicitly: empty service_id/metric and null min_requests serialize (P1-03)", () => {
    // 错误率规则：min_requests 留空 => 显式 null 清除（服务端回落默认），
    // service_id 留空 => 显式空串清除。缺省省略会让服务端保留既有过滤。
    const er = normalizeRuleDraft({ ...base, type: "ai_error_rate_high", threshold: "5", window: "5m", min_requests: "", service_id: "" });
    expect(er.ok).toBe(true);
    if (!er.ok) return;
    expect(er.rule.min_requests).toBeNull();
    expect(er.rule.service_id).toBe("");
    const erBody = rulePatchBody(er.rule);
    expect("min_requests" in erBody).toBe(true);
    expect(erBody.min_requests).toBeNull();
    expect(erBody.service_id).toBe("");

    // 回归规则：metric 留空 => 显式空串清除（全部指标）。
    const rg = normalizeRuleDraft({ ...base, type: "ai_regression", threshold: "", window: "1h", metric: "", service_id: "" });
    expect(rg.ok).toBe(true);
    if (!rg.ok) return;
    expect(rg.rule.metric).toBe("");
    expect(rg.rule.service_id).toBe("");
    const rgBody = rulePatchBody(rg.rule);
    expect("metric" in rgBody).toBe(true);
    expect(rgBody.metric).toBe("");
    expect(rgBody.service_id).toBe("");
  });
});

describe("Webhook 表单构造", () => {
  const base = {
    name: "值班群通知",
    kind: "feishu" as WebhookKind,
    url: "https://open.feishu.cn/open-apis/bot/v2/hook/abc",
    enabled: true,
    events: ["firing", "resolved"],
    secret: "",
    signing_secret: "",
    has_secret: false,
    has_signing_secret: false,
  };

  it("valid new webhook produces snake_case body", () => {
    const res = buildWebhookBody(base);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.body).toEqual({
      name: "值班群通知",
      kind: "feishu",
      url: base.url,
      enabled: true,
      events: ["firing", "resolved"],
    });
    expect("secret" in res.body).toBe(false);
  });
  it("editing with blank secrets omits the keys (no overwrite)", () => {
    const res = buildWebhookBody({ ...base, has_secret: true, has_signing_secret: true });
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect("secret" in res.body).toBe(false);
    expect("signing_secret" in res.body).toBe(false);
  });
  it("whitespace-only secret is treated as blank", () => {
    const res = buildWebhookBody({ ...base, has_secret: true, secret: "   " });
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect("secret" in res.body).toBe(false);
  });
  it("filled secrets are included and trimmed", () => {
    const res = buildWebhookBody({ ...base, secret: " s3cret ", signing_secret: "sign1" });
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.body.secret).toBe("s3cret");
    expect(res.body.signing_secret).toBe("sign1");
  });
  it("empty name fails", () => {
    expect(buildWebhookBody({ ...base, name: "" }).ok).toBe(false);
    expect(buildWebhookBody({ ...base, name: "   " }).ok).toBe(false);
  });
  it("URL must be parseable http/https", () => {
    expect(buildWebhookBody({ ...base, url: "" }).ok).toBe(false);
    expect(buildWebhookBody({ ...base, url: "open.feishu.cn/hook" }).ok).toBe(false); // 缺协议
    expect(buildWebhookBody({ ...base, url: "ftp://example.com" }).ok).toBe(false);
    expect(buildWebhookBody({ ...base, url: "http://example.com/hook" }).ok).toBe(true); // http 允许
    expect(buildWebhookBody({ ...base, url: "https://example.com" }).ok).toBe(true);
    expect(buildWebhookBody({ ...base, url: "not a url" }).ok).toBe(false);
  });
  it("events are trimmed and emptied removed; illegal kind fails", () => {
    const res = buildWebhookBody({ ...base, events: [" firing ", "", "resolved"] });
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.body.events).toEqual(["firing", "resolved"]);
    expect(buildWebhookBody({ ...base, kind: "pagerduty" as WebhookKind }).ok).toBe(false);
  });
  it("isValidWebhookUrl boundary", () => {
    expect(isValidWebhookUrl("https://a.b/c")).toBe(true);
    expect(isValidWebhookUrl("http://127.0.0.1:8080")).toBe(true);
    expect(isValidWebhookUrl("")).toBe(false);
    expect(isValidWebhookUrl("example.com")).toBe(false);
    expect(isValidWebhookUrl("file:///etc/passwd")).toBe(false);
  });
});

describe("展示辅助函数", () => {
  it("formatUnixTime handles zero/undefined", () => {
    expect(formatUnixTime(undefined)).toBe("-");
    expect(formatUnixTime(0)).toBe("-");
    expect(formatUnixTime(1700000000)).toMatch(/^\d{2}:\d{2}:\d{2}$/);
  });
  it("relativeTimeLabel buckets", () => {
    const now = 1700000000;
    expect(relativeTimeLabel(now, now)).toBe("刚刚");
    expect(relativeTimeLabel(now - 120, now)).toBe("2 分钟前");
    expect(relativeTimeLabel(now - 7200, now)).toBe("2 小时前");
    expect(relativeTimeLabel(now - 172800, now)).toBe("2 天前");
    expect(relativeTimeLabel(now + 999, now)).toBe("刚刚"); // 未来时间按 0 处理
  });
  it("ruleParamsSummary renders set fields only", () => {
    expect(ruleParamsSummary({ threshold: 90, duration_sec: 300, cooldown_sec: undefined })).toBe("阈值 90 / 持续 300s");
    expect(ruleParamsSummary({ threshold: undefined })).toBe("无参数");
  });
});
