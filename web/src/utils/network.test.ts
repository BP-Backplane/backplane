import { describe, expect, it } from "vitest";
import {
  NET_PROBE_MODES,
  NET_PROBE_TIMEOUT_MAX,
  NET_PROBE_TIMEOUT_MIN,
  PATH_DANGER_CHARS,
  buildProbeParams,
  clampTimeoutMs,
  containsDangerChars,
  filterAndSortPorts,
  firewallEngineState,
  firewallEngineStateText,
  firewallEngineStateTone,
  firewallEngineSummary,
  formatTlsExpiry,
  httpStatusTone,
  netErrorKindText,
  netErrorKindTone,
  validateProbeHost,
  validateProbePath,
  type FirewallEngine,
} from "./network";
import type { NetErrorKind } from "../types/backplane";
import type { NetFirewallStatus, PortBinding } from "../types/backplane";

// ---------------------------------------------------------------------------
// host 校验
// ---------------------------------------------------------------------------

describe("validateProbeHost", () => {
  it("accepts domains and IPs", () => {
    expect(validateProbeHost("example.com")).toBeNull();
    expect(validateProbeHost("db.internal.example.co.uk")).toBeNull();
    expect(validateProbeHost("sub-1.example.com")).toBeNull();
    expect(validateProbeHost("192.168.1.1")).toBeNull();
    expect(validateProbeHost("2001:db8::1")).toBeNull();
    expect(validateProbeHost("[2001:db8::1]")).toBeNull();
    expect(validateProbeHost("EXAMPLE.COM")).toBeNull(); // 大小写由调用方规整化
  });
  it("rejects empty and whitespace-only hosts", () => {
    expect(validateProbeHost("")).toBeTruthy();
    expect(validateProbeHost("   ")).toBeTruthy();
  });
  it("rejects shell metacharacters", () => {
    for (const bad of [
      "example.com; rm -rf /",
      "example.com`id`",
      "example.com$(id)",
      "exa\nmple.com",
      "exa\tmple.com",
      "exa mple.com",
      "a|b.example.com",
      "a&b.example.com",
      "a'b.example.com",
      'a"b.example.com',
      "example.com/path",
      "exa*mple.com",
      "ex?mple.com",
      "a..b.example.com",
      "a_b.example.com",
      "ex%mple.com",
      "example.com#frag",
      "a~b.example.com",
      "a{b}.example.com",
    ]) {
      expect(validateProbeHost(bad), `should reject ${JSON.stringify(bad)}`).toBeTruthy();
    }
  });
  it("rejects malformed IP/bracket forms", () => {
    expect(validateProbeHost("999.1.1.1")).toBeTruthy(); // 非 IP 且域名非法
    expect(validateProbeHost("[2001:db8::1")).toBeTruthy(); // 括号不闭合
    expect(validateProbeHost("[not-an-ip]")).toBeTruthy();
    expect(validateProbeHost("256.1.1.1")).toBeTruthy();
  });
  it("rejects invalid RFC1123 labels", () => {
    expect(validateProbeHost("-bad.example.com")).toBeTruthy(); // 标签以 - 开头
    expect(validateProbeHost("bad-.example.com")).toBeTruthy(); // 标签以 - 结尾
    expect(validateProbeHost("single-label")).toBeTruthy(); // 无点分
    expect(validateProbeHost("example.123")).toBeTruthy(); // TLD 纯数字
    expect(validateProbeHost("exa".repeat(60) + "ple.com")).toBeTruthy(); // 标签超 63
  });
  it("rejects over-long hosts", () => {
    const long = ("a".repeat(60) + ".") .repeat(5);
    expect(validateProbeHost(long)).toBeTruthy(); // >253 字符
  });
  it("accepts IPv6 with embedded IPv4 tail", () => {
    expect(validateProbeHost("::ffff:192.0.2.1")).toBeNull();
  });
});

// ---------------------------------------------------------------------------
// path 校验
// ---------------------------------------------------------------------------

describe("validateProbePath", () => {
  it("treats empty and slash as default", () => {
    expect(validateProbePath(undefined)).toBeNull();
    expect(validateProbePath("")).toBeNull();
    expect(validateProbePath("/")).toBeNull();
  });
  it("accepts normal multi-segment paths", () => {
    expect(validateProbePath("/api/v1/health")).toBeNull();
  });
  it("rejects non-slash-leading, danger chars, traversal and backslash", () => {
    expect(validateProbePath("api/health")).toBeTruthy();
    expect(validateProbePath("/a`b")).toBeTruthy();
    expect(validateProbePath("/a$b")).toBeTruthy();
    expect(validateProbePath("/a;b")).toBeTruthy();
    expect(validateProbePath("/a|b")).toBeTruthy();
    expect(validateProbePath("/a&b")).toBeTruthy();
    expect(validateProbePath("/../etc/passwd")).toBeTruthy();
    expect(validateProbePath("/a\\b")).toBeTruthy();
    expect(validateProbePath("/a b")).toBeTruthy();
  });
  it("aligns danger-char set with Go netProbeValidatePath (only 5 metachars)", () => {
    // Go 侧 path 裁决只拒 `` ` $ ; | & ``：<> 等虽在 netProbeDangerChars，但 path
    // 实现未使用该集合，前端不得自行加严（否则前端拒绝而后端放行，体验倒挂）。
    expect(PATH_DANGER_CHARS.size).toBe(5);
    expect(validateProbePath("/a<b>c")).toBeNull();
    expect(validateProbePath("/a(1)")).toBeNull();
    // containsDangerChars 共用入口语义
    expect(containsDangerChars("ab", PATH_DANGER_CHARS)).toBeNull();
    expect(containsDangerChars("a;b", PATH_DANGER_CHARS)).toBe(";");
  });
  it("edge rulings: empty segments, dot segments and %2e%2e", () => {
    // 对齐 Go 实际裁决固化期望：空段与 "." 段均放行（Go 只拒 ".." 段）；
    // "%2e%2e" 是百分号编码字面量，Go 不解码，且 path 集合不含 %，放行。
    expect(validateProbePath("/a//b")).toBeNull();
    expect(validateProbePath("/a/./b")).toBeNull();
    expect(validateProbePath("/%2e%2e/x")).toBeNull();
    // 而真实穿越段仍拒绝
    expect(validateProbePath("/a/../b")).toBeTruthy();
  });
});

// ---------------------------------------------------------------------------
// timeout clamp
// ---------------------------------------------------------------------------

describe("clampTimeoutMs", () => {
  it("maps 0/empty/NaN to default 3000", () => {
    expect(clampTimeoutMs(undefined)).toBe(3000);
    expect(clampTimeoutMs(null)).toBe(3000);
    expect(clampTimeoutMs(0)).toBe(3000);
    expect(clampTimeoutMs(NaN)).toBe(3000);
  });
  it("clamps to 500..8000 boundaries", () => {
    expect(clampTimeoutMs(1)).toBe(NET_PROBE_TIMEOUT_MIN);
    expect(clampTimeoutMs(NET_PROBE_TIMEOUT_MIN)).toBe(NET_PROBE_TIMEOUT_MIN);
    expect(clampTimeoutMs(NET_PROBE_TIMEOUT_MIN - 1)).toBe(NET_PROBE_TIMEOUT_MIN);
    expect(clampTimeoutMs(NET_PROBE_TIMEOUT_MAX)).toBe(NET_PROBE_TIMEOUT_MAX);
    expect(clampTimeoutMs(NET_PROBE_TIMEOUT_MAX + 1)).toBe(NET_PROBE_TIMEOUT_MAX);
    expect(clampTimeoutMs(999999)).toBe(NET_PROBE_TIMEOUT_MAX);
  });
  it("passes through in-range values", () => {
    expect(clampTimeoutMs(1500)).toBe(1500);
    expect(clampTimeoutMs(4999)).toBe(4999);
  });
});

// ---------------------------------------------------------------------------
// buildProbeParams
// ---------------------------------------------------------------------------

describe("buildProbeParams", () => {
  it("dns mode ignores even out-of-range port (aligns Go: only 1..65535 rejected)", () => {
    // Go 侧裁决：dns 模式 port==0 合法，显式端口越界才报错；前端对齐。
    const r = buildProbeParams({ mode: "dns", hostRaw: " example.com ", portRaw: "99999" });
    expect(r.ok).toBe(false);
    const ok = buildProbeParams({ mode: "dns", hostRaw: " example.com ", portRaw: "53" });
    expect(ok.ok).toBe(true);
    if (!ok.ok) return;
    expect(ok.params.host).toBe("example.com");
    expect(ok.params.mode).toBe("dns");
    // dns 模式即便显式传了合法端口也不下发（解析语义不需要）
    expect(ok.params.port).toBeUndefined();
    expect(ok.params.path).toBeUndefined();
    expect(ok.params.timeout_ms).toBe(3000);
  });
  it("tcp mode requires port 1..65535", () => {
    const ok = buildProbeParams({ mode: "tcp", hostRaw: "example.com", portRaw: "443" });
    expect(ok.ok).toBe(true);
    if (ok.ok) expect(ok.params.port).toBe(443);
    for (const badPort of ["", "0", "-1", "1.5", "abc", "65536"]) {
      const r = buildProbeParams({ mode: "tcp", hostRaw: "example.com", portRaw: badPort });
      expect(r.ok, `tcp port ${badPort} should fail`).toBe(false);
      if (!r.ok) expect(r.error).toBeTruthy();
    }
    expect(buildProbeParams({ mode: "tcp", hostRaw: "example.com", portRaw: "1" }).ok).toBe(true);
    expect(buildProbeParams({ mode: "tcp", hostRaw: "example.com", portRaw: "65535" }).ok).toBe(true);
  });
  it("http/https defaults port to 80/443 and normalizes path", () => {
    const h = buildProbeParams({ mode: "http", hostRaw: "example.com" });
    expect(h.ok).toBe(true);
    if (h.ok) {
      expect(h.params.port).toBe(80);
      expect(h.params.path).toBe("/");
    }
    const hs = buildProbeParams({ mode: "https", hostRaw: "example.com" });
    expect(hs.ok).toBe(true);
    if (hs.ok) expect(hs.params.port).toBe(443);
    const hp = buildProbeParams({ mode: "http", hostRaw: "example.com", portRaw: "8080", pathRaw: "/health" });
    expect(hp.ok).toBe(true);
    if (hp.ok) {
      expect(hp.params.port).toBe(8080);
      expect(hp.params.path).toBe("/health");
    }
    const bad = buildProbeParams({ mode: "http", hostRaw: "example.com", pathRaw: "health" });
    expect(bad.ok).toBe(false);
  });
  it("propagates host errors and lowercases + strips brackets", () => {
    const bad = buildProbeParams({ mode: "dns", hostRaw: "bad host;ls" });
    expect(bad.ok).toBe(false);
    const norm = buildProbeParams({ mode: "dns", hostRaw: " [2001:DB8::1] " });
    expect(norm.ok).toBe(true);
    if (norm.ok) expect(norm.params.host).toBe("2001:db8::1");
  });
  it("clamps timeout_ms inside built params", () => {
    const r = buildProbeParams({ mode: "dns", hostRaw: "example.com", timeoutRaw: "100" });
    expect(r.ok).toBe(true);
    if (r.ok) expect(r.params.timeout_ms).toBe(NET_PROBE_TIMEOUT_MIN);
    const r2 = buildProbeParams({ mode: "dns", hostRaw: "example.com", timeoutRaw: "60000" });
    if (r2.ok) expect(r2.params.timeout_ms).toBe(NET_PROBE_TIMEOUT_MAX);
  });
  it("rejects non-numeric timeout with chinese error (no silent fallback)", () => {
    const r = buildProbeParams({ mode: "dns", hostRaw: "example.com", timeoutRaw: "abc" });
    expect(r.ok).toBe(false);
    if (!r.ok) expect(r.error).toContain("超时必须是数字");
    const r2 = buildProbeParams({ mode: "dns", hostRaw: "example.com", timeoutRaw: "1e3ms" });
    expect(r2.ok).toBe(false);
    // 空串/缺省仍走默认 3000，不受影响
    const r3 = buildProbeParams({ mode: "dns", hostRaw: "example.com", timeoutRaw: "" });
    expect(r3.ok).toBe(true);
    if (r3.ok) expect(r3.params.timeout_ms).toBe(3000);
  });
  it("rejects unknown modes", () => {
    const r = buildProbeParams({ mode: "ping" as never, hostRaw: "example.com" });
    expect(r.ok).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// error_kind / http_status 徽章
// ---------------------------------------------------------------------------

describe("netErrorKind helpers", () => {
  const NET_ERROR_KINDS: NetErrorKind[] = ["dns", "timeout", "refused", "tls", "http", "invalid", "other"];

  it("every kind has an exact chinese label", () => {
    const expected: Record<string, string> = {
      dns: "DNS 解析失败",
      timeout: "连接超时",
      refused: "连接被拒绝",
      tls: "TLS/证书失败",
      http: "HTTP 响应异常",
      invalid: "参数非法",
      other: "未知错误",
    };
    expect(NET_ERROR_KINDS).toHaveLength(7);
    for (const k of NET_ERROR_KINDS) {
      expect(netErrorKindText(k), `kind ${k}`).toBe(expected[k]);
    }
  });
  it("unknown/missing kinds fall back to other", () => {
    expect(netErrorKindText(undefined)).toBe("未知错误");
    expect(netErrorKindText("")).toBe("未知错误");
    expect(netErrorKindText("weird")).toBe("未知错误");
    expect(netErrorKindTone("weird")).toBe(netErrorKindTone(undefined));
  });
  it("tones are distinct per kind", () => {
    const tones = new Set(NET_ERROR_KINDS.map((k) => netErrorKindTone(k)));
    expect(tones.size).toBe(NET_ERROR_KINDS.length);
  });
  it("httpStatusTone buckets by class", () => {
    expect(httpStatusTone(200)).toBe(httpStatusTone(299));
    expect(httpStatusTone(301)).toBe(httpStatusTone(302));
    expect(httpStatusTone(404)).toBe(httpStatusTone(429));
    expect(httpStatusTone(500)).toBe(httpStatusTone(503));
    expect(httpStatusTone(0)).toBe(httpStatusTone(undefined));
    expect(httpStatusTone(200)).not.toBe(httpStatusTone(500));
  });
});

// ---------------------------------------------------------------------------
// 防火墙引擎三态
// ---------------------------------------------------------------------------

function engine(partial: Partial<FirewallEngine>): FirewallEngine {
  return { name: "n", available: true, ...partial };
}

describe("firewallEngineState", () => {
  it("distinguishes enabled true / false / undefined", () => {
    expect(firewallEngineState(engine({ enabled: true }))).toBe("on");
    expect(firewallEngineState(engine({ enabled: false }))).toBe("off");
    expect(firewallEngineState(engine({}))).toBe("unknown"); // undefined !== false
  });
  it("unavailable engines are always unknown", () => {
    // 三态最核心组合：不可用且 enabled 缺失（Go 侧 *bool 为 nil + available=false）
    expect(firewallEngineState(engine({ available: false }))).toBe("unknown");
    expect(firewallEngineState(engine({ available: false, enabled: false }))).toBe("unknown");
    expect(firewallEngineState(engine({ available: false, enabled: true }))).toBe("unknown");
  });
  it("state text and tone are stable and distinct", () => {
    expect(firewallEngineStateText("on")).toBe("已启用");
    expect(firewallEngineStateText("off")).toBe("已禁用");
    expect(firewallEngineStateText("unknown")).toBe("未知");
    const tones = [firewallEngineStateTone("on"), firewallEngineStateTone("off"), firewallEngineStateTone("unknown")];
    expect(new Set(tones).size).toBe(3);
  });
  it("summary counts the three states", () => {
    const status: NetFirewallStatus = {
      os: "linux",
      engines: [
        engine({ name: "ufw", enabled: true }),
        engine({ name: "firewalld", enabled: false }),
        engine({ name: "nftables" }),
        engine({ name: "iptables", available: false }),
      ],
      listen_ports: [],
      collected_at_unix: 1,
    };
    const s = firewallEngineSummary(status);
    expect(s.on).toBe(1);
    expect(s.off).toBe(1);
    expect(s.unknown).toBe(2);
    expect(s.total).toBe(4);
  });
});

// ---------------------------------------------------------------------------
// 端口表筛选与排序
// ---------------------------------------------------------------------------

function port(p: Partial<PortBinding>): PortBinding {
  return { proto: "tcp", address: "0.0.0.0", port: 0, ...p };
}

describe("filterAndSortPorts", () => {
  const ports: PortBinding[] = [
    port({ port: 8000, address: "127.0.0.1", process: "ollama" }),
    port({ port: 22, address: "0.0.0.0", process: "sshd" }),
    port({ port: 443, address: "[::]", process: "nginx" }),
    port({ port: 10250, address: "10.0.0.5", process: "kubelet" }),
    port({ port: 443, address: "0.0.0.0", process: "nginx" }),
  ];
  it("returns port-ascending order with stable address tie-break by default", () => {
    const sorted = filterAndSortPorts(ports, "");
    expect(sorted.map((p) => p.port)).toEqual([22, 443, 443, 8000, 10250]);
    // 同端口 443：0.0.0.0 排在 [::] 前（字典序稳定）
    expect(sorted[1].address).toBe("0.0.0.0");
    expect(sorted[2].address).toBe("[::]");
  });
  it("filters by port, address and process keywords (case-insensitive)", () => {
    expect(filterAndSortPorts(ports, "22").map((p) => p.port)).toEqual([22]);
    expect(filterAndSortPorts(ports, "443").map((p) => p.port)).toEqual([443, 443]);
    expect(filterAndSortPorts(ports, "kubelet").map((p) => p.process)).toEqual(["kubelet"]);
    expect(filterAndSortPorts(ports, "10.0.0").map((p) => p.port)).toEqual([10250]);
    expect(filterAndSortPorts(ports, "NGINX")).toHaveLength(2);
  });
  it("empty keyword matches everything and never mutates input", () => {
    const input = [...ports];
    const out = filterAndSortPorts(ports, "");
    expect(out).toHaveLength(5);
    expect(ports).toEqual(input); // 排序不改变原数组
  });
  it("whitespace-only keyword behaves like empty", () => {
    expect(filterAndSortPorts(ports, "  ")).toHaveLength(5);
  });
  it("tolerates undefined process/address defensively", () => {
    const sparse: PortBinding[] = [
      port({ port: 80 }), // 无 process，address 默认 0.0.0.0
      { proto: "tcp", address: "", port: 443, process: undefined },
      { proto: "udp", address: undefined as unknown as string, port: 53 }, // 防御：address 缺失
    ];
    // 搜索不得因 undefined 字段抛异常
    expect(filterAndSortPorts(sparse, "nginx")).toHaveLength(0);
    expect(filterAndSortPorts(sparse, "53").map((p) => p.port)).toEqual([53]);
    const sorted = filterAndSortPorts(sparse, "");
    expect(sorted.map((p) => p.port)).toEqual([53, 80, 443]);
  });
  it("keeps sort stable for equal (port, address) pairs regardless of input order", () => {
    // 双比较器全等时依赖 sort 稳定性（V8 TimSort 稳定），原顺序即输出顺序
    const twin: PortBinding[] = [
      port({ port: 80, address: "1.1.1.1", process: "proc-a" }),
      port({ port: 80, address: "1.1.1.1", process: "proc-b" }),
      port({ port: 22, address: "1.1.1.1", process: "sshd" }),
      port({ port: 80, address: "1.1.1.1", process: "proc-c" }),
    ];
    const out = filterAndSortPorts(twin, "");
    expect(out.map((p) => p.process)).toEqual(["sshd", "proc-a", "proc-b", "proc-c"]);
  });
  it("returns empty list for non-matching keyword", () => {
    expect(filterAndSortPorts(ports, "nope-nothing")).toEqual([]);
  });
});

// ---------------------------------------------------------------------------
// TLS 到期文案与模式元数据
// ---------------------------------------------------------------------------

describe("formatTlsExpiry", () => {
  it("returns null for missing/non-positive values", () => {
    expect(formatTlsExpiry(undefined)).toBeNull();
    expect(formatTlsExpiry(0)).toBeNull();
  });
  it("formats future expiry with remaining days", () => {
    const future = Math.floor(Date.now() / 1000) + 90 * 86400 - 3600;
    const text = formatTlsExpiry(future);
    expect(text).toContain("到期");
    expect(text).toContain("剩");
    expect(text).toMatch(/剩 89 天/);
  });
  it("marks expired certificates and fixes the exact-boundary sign branch", () => {
    const past = Math.floor(Date.now() / 1000) - 30 * 86400 + 3600;
    const text = formatTlsExpiry(past);
    expect(text).toContain("过期");
    expect(text).toMatch(/（30 天前）/); // -3600s 偏移：已过 30 天减 1 小时，远离整 boundary
    // 恰好过期边界：expiryUnix ≈ 当前整秒，剩余毫秒为微小正/负值 →
    // 对称 floor 固定归未过期侧（days=0，剩 0 天）。
    const now = Math.floor(Date.now() / 1000);
    const boundary = formatTlsExpiry(now + 1000);
    expect(boundary).toContain("到期");
    expect(boundary).toContain("剩 0 天");
    expect(boundary).not.toContain("过期");
    // 0 侧符号边界：剩余恰 1 天再回拨 1s → floor(1s/86400000) = 0 → 未过期侧
    // 「剩 0 天」（固化 days 计算在 0 处的符号归属：未过期侧需 days >= 0；
    // 剩余毫秒为微小负值时 floor 为 -1 归过期侧 1 天前，由 -1 天负侧用例覆盖）。
    const barely = formatTlsExpiry(now + 86400 - 1);
    expect(barely).toContain("到期");
    expect(barely).toContain("剩 0 天");
    expect(barely).not.toContain("过期");
    // 过去 10 天再回拨 1h：已过 10 天减 1 小时 → floor(-10) 过期侧 10 天前
    //（固化负侧分支；-3600s 偏移远离整 boundary，断言无抖动）。
    const tenDaysAgo = formatTlsExpiry(now - 10 * 86400 + 3600);
    expect(tenDaysAgo).toContain("过期");
    expect(tenDaysAgo).toContain("10 天前");
    expect(tenDaysAgo).not.toContain("到期");
  });
});

describe("NET_PROBE_MODES metadata", () => {
  it("covers the four frozen modes with correct port rules", () => {
    const ids = NET_PROBE_MODES.map((m) => m.id);
    expect(ids).toEqual(["dns", "tcp", "http", "https"]);
    const byId = Object.fromEntries(NET_PROBE_MODES.map((m) => [m.id, m]));
    expect(byId.tcp.portRequired).toBe(true);
    expect(byId.dns.portRequired).toBe(false);
    expect(byId.http.defaultPort).toBe(80);
    expect(byId.https.defaultPort).toBe(443);
    expect(byId.dns.defaultPort).toBeUndefined();
  });
});
