import { describe, expect, it } from "vitest";
import {
  RUNTIME_ENGINES,
  RUNTIME_ENGINE_FILTERS,
  RUNTIME_LOGS_TAIL_DEFAULT,
  RUNTIME_LOGS_TAIL_MAX,
  RUNTIME_OPS,
  RUNTIME_TAIL_OPTIONS,
  buildRuntimeControlRequest,
  buildRuntimeLogsRequest,
  filterAndSortInstances,
  formatRuntimeMem,
  isRuntimeEngine,
  isRuntimeOp,
  runtimeAllEnginesUnavailable,
  runtimeControlHint,
  runtimeEngineAvailState,
  runtimeEngineAvailStateText,
  runtimeEngineAvailStateTone,
  runtimeEngineDisplayList,
  runtimeEngineSupportsLogs,
  runtimeInstanceState,
  runtimeInstanceStateText,
  runtimeInstanceStateTone,
  runtimeMemPctTone,
  runtimeMemUsagePct,
  validateRuntimeInstanceId,
  validateRuntimeLogsTail,
} from "./runtime";
import type { RuntimeLogsRequest } from "./runtime";
import type { RuntimeEngineInfo, RuntimeInstance } from "../types/backplane";

// ---------------------------------------------------------------------------
// 测试夹具
// ---------------------------------------------------------------------------

function makeInstance(partial: Partial<RuntimeInstance> & Pick<RuntimeInstance, "id" | "name">): RuntimeInstance {
  return {
    engine: "docker",
    status: "running",
    cpu_pct: 1.5,
    mem_used_mb: 128,
    mem_limit_mb: 0,
    ...partial,
  };
}

function makeEngine(partial: Partial<RuntimeEngineInfo> & Pick<RuntimeEngineInfo, "engine">): RuntimeEngineInfo {
  return { available: true, version: "24.0.7", ...partial };
}

// ---------------------------------------------------------------------------
// 引擎白名单 / 日志支持判断
// ---------------------------------------------------------------------------

describe("isRuntimeEngine / isRuntimeOp / RUNTIME_ENGINES", () => {
  it("accepts exactly the 5 engine whitelist (case sensitive)", () => {
    for (const e of ["docker", "podman", "virsh", "qm", "pct"]) {
      expect(isRuntimeEngine(e)).toBe(true);
    }
    expect(isRuntimeEngine("Docker")).toBe(false); // 大小写敏感，对齐 Go
    expect(isRuntimeEngine("containerd")).toBe(false);
    expect(isRuntimeEngine("")).toBe(false);
    expect(RUNTIME_ENGINES).toHaveLength(5);
  });
  it("accepts exactly the 3 control ops", () => {
    for (const op of ["start", "stop", "restart"]) {
      expect(isRuntimeOp(op)).toBe(true);
    }
    expect(isRuntimeOp("rm")).toBe(false); // 红线：删除类动作永不入列
    expect(isRuntimeOp("destroy")).toBe(false);
    expect(isRuntimeOp("exec")).toBe(false);
    expect(RUNTIME_OPS).toHaveLength(3);
  });
});

describe("runtimeEngineSupportsLogs", () => {
  it("only docker/podman support logs", () => {
    expect(runtimeEngineSupportsLogs("docker")).toBe(true);
    expect(runtimeEngineSupportsLogs("podman")).toBe(true);
    expect(runtimeEngineSupportsLogs("virsh")).toBe(false);
    expect(runtimeEngineSupportsLogs("qm")).toBe(false);
    expect(runtimeEngineSupportsLogs("pct")).toBe(false);
    expect(runtimeEngineSupportsLogs("")).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// 引擎可用性展示态
// ---------------------------------------------------------------------------

describe("runtimeEngineAvailState / runtimeAllEnginesUnavailable", () => {
  it("maps available flag to two display states", () => {
    expect(runtimeEngineAvailState(makeEngine({ engine: "docker" }))).toBe("available");
    expect(runtimeEngineAvailState(makeEngine({ engine: "docker", available: false }))).toBe("unavailable");
    expect(runtimeEngineAvailStateText("available")).toBe("可用");
    expect(runtimeEngineAvailStateText("unavailable")).toBe("未检测到");
    // 配色必须显著不同
    expect(runtimeEngineAvailStateTone("available")).not.toBe(runtimeEngineAvailStateTone("unavailable"));
  });
  it("detects the all-unavailable empty state", () => {
    expect(runtimeAllEnginesUnavailable(null)).toBe(true);
    expect(runtimeAllEnginesUnavailable(undefined)).toBe(true);
    expect(runtimeAllEnginesUnavailable([])).toBe(true);
    expect(runtimeAllEnginesUnavailable([makeEngine({ engine: "docker", available: false })])).toBe(true);
    expect(runtimeAllEnginesUnavailable([makeEngine({ engine: "docker", available: false }), makeEngine({ engine: "virsh", available: false })])).toBe(true);
    expect(runtimeAllEnginesUnavailable([makeEngine({ engine: "docker" })])).toBe(false);
  });
  it("display list is fixed 5-engine order with missing engines filled", () => {
    const list = runtimeEngineDisplayList([makeEngine({ engine: "podman" }), makeEngine({ engine: "docker", available: false })]);
    expect(list.map((e) => e.engine)).toEqual(["docker", "podman", "virsh", "qm", "pct"]);
    expect(list[0].available).toBe(false); // 引擎真实态保留，不被默认值覆盖
    expect(list[2]).toEqual({ engine: "virsh", available: false, version: "" }); // 缺失引擎补空态
    expect(runtimeEngineDisplayList(null)).toHaveLength(5);
  });
});

// ---------------------------------------------------------------------------
// 实例状态归一化
// ---------------------------------------------------------------------------

describe("runtimeInstanceState", () => {
  it("normalizes running-family states", () => {
    for (const s of ["running", "RUNNING", " up ", "active", "running (ephemeral)"]) {
      expect(runtimeInstanceState(s)).toBe("running");
    }
  });
  it("normalizes stopped-family states", () => {
    for (const s of ["stopped", "exited", "Exited (137) 5 minutes ago", "dead", "inactive", "not-running", "shutoff"]) {
      // 注意："Exited (137) ..." 带括号不在归一表内，单独按 other 断言见下
      if (s.startsWith("Exited")) {
        expect(runtimeInstanceState(s)).toBe("other");
      } else {
        expect(runtimeInstanceState(s)).toBe("stopped");
      }
    }
  });
  it("treats paused and unknown as other", () => {
    expect(runtimeInstanceState("paused")).toBe("other");
    expect(runtimeInstanceState("paused (user)")).toBe("other");
    expect(runtimeInstanceState("zombie")).toBe("other");
    expect(runtimeInstanceState("")).toBe("other");
    expect(runtimeInstanceState(null)).toBe("other");
    expect(runtimeInstanceState(undefined)).toBe("other");
  });
  it("has distinct labels and tones for all three states", () => {
    expect(runtimeInstanceStateText("running")).toBe("运行中");
    expect(runtimeInstanceStateText("stopped")).toBe("已停止");
    expect(runtimeInstanceStateText("other")).toBe("其他");
    const tones = new Set([
      runtimeInstanceStateTone("running"),
      runtimeInstanceStateTone("stopped"),
      runtimeInstanceStateTone("other"),
    ]);
    expect(tones.size).toBe(3);
  });
});

describe("runtimeControlHint", () => {
  const running = makeInstance({ id: "a1", name: "web", status: "running" });
  const stopped = makeInstance({ id: "a2", name: "db", status: "exited" });
  const paused = makeInstance({ id: "a3", name: "cache", status: "paused" });
  it("start is blocked only while running", () => {
    expect(runtimeControlHint(running, "start")).toBeTruthy();
    expect(runtimeControlHint(stopped, "start")).toBeNull();
    expect(runtimeControlHint(paused, "start")).toBeNull();
  });
  it("stop/restart are blocked only while stopped", () => {
    expect(runtimeControlHint(stopped, "stop")).toBeTruthy();
    expect(runtimeControlHint(stopped, "restart")).toBeTruthy();
    expect(runtimeControlHint(running, "stop")).toBeNull();
    expect(runtimeControlHint(running, "restart")).toBeNull();
    expect(runtimeControlHint(paused, "stop")).toBeNull();
    expect(runtimeControlHint(paused, "restart")).toBeNull();
  });
});

// ---------------------------------------------------------------------------
// 实例 ID 安全校验（对齐 Go ValidateRuntimeInstanceID）
// ---------------------------------------------------------------------------

describe("validateRuntimeInstanceId", () => {
  it("accepts whitelist-shaped ids", () => {
    for (const ok of ["a", "0", "web-01", "my_container", "vm.100", "abc_def.12-34", "A".repeat(128)]) {
      expect(validateRuntimeInstanceId(ok), `should accept ${ok}`).toBeNull();
    }
  });
  it("rejects empty, overlong and non-whitelist chars", () => {
    expect(validateRuntimeInstanceId("")).toBeTruthy();
    expect(validateRuntimeInstanceId("A".repeat(129))).toBeTruthy(); // 超长 >128
    for (const bad of [
      "web;rm", // shell 元字符
      "web$(id)",
      "web&&ls",
      "web|nc",
      "web`id`",
      "web name", // 空白
      "web\nname", // 换行
      "web\tservice",
      "容器", // 非 ASCII
      "web#1",
      "web/01",
      'web"1',
      "web%00",
    ]) {
      expect(validateRuntimeInstanceId(bad), `should reject ${JSON.stringify(bad)}`).toBeTruthy();
    }
  });
  it("rejects - prefix (option injection guard)", () => {
    expect(validateRuntimeInstanceId("-rf")).toBeTruthy();
    expect(validateRuntimeInstanceId("--rm")).toBeTruthy();
    expect(validateRuntimeInstanceId("-")).toBeTruthy();
  });
});

// ---------------------------------------------------------------------------
// tail 校验（对齐 Go ValidateRuntimeLogsRequest：0/缺省 → 100，越界拒绝）
// ---------------------------------------------------------------------------

describe("validateRuntimeLogsTail", () => {
  it("defaults undefined/null/0/empty to 100", () => {
    expect(validateRuntimeLogsTail(undefined)).toBe(RUNTIME_LOGS_TAIL_DEFAULT);
    expect(validateRuntimeLogsTail(null)).toBe(RUNTIME_LOGS_TAIL_DEFAULT);
    expect(validateRuntimeLogsTail(0)).toBe(RUNTIME_LOGS_TAIL_DEFAULT);
    expect(validateRuntimeLogsTail("")).toBe(RUNTIME_LOGS_TAIL_DEFAULT);
    expect(validateRuntimeLogsTail("0")).toBe(RUNTIME_LOGS_TAIL_DEFAULT);
  });
  it("passes through valid tail values including boundaries", () => {
    expect(validateRuntimeLogsTail(1)).toBe(1);
    expect(validateRuntimeLogsTail(200)).toBe(200);
    expect(validateRuntimeLogsTail(RUNTIME_LOGS_TAIL_MAX)).toBe(RUNTIME_LOGS_TAIL_MAX);
    expect(validateRuntimeLogsTail("500")).toBe(500);
    expect(RUNTIME_TAIL_OPTIONS).toEqual([100, 200, 500]);
  });
  it("rejects negatives, over-max and non-integers without silent clamp", () => {
    for (const bad of [-1, "-100", "501", "1000", 500.5, "abc", "1e3", "12abc", NaN, Infinity]) {
      const r = validateRuntimeLogsTail(bad);
      expect(typeof r, `should reject ${String(bad)}`).toBe("object");
      if (typeof r === "object") expect(r.error).toBeTruthy();
    }
  });
});

// ---------------------------------------------------------------------------
// buildRuntimeLogsRequest / buildRuntimeControlRequest（注入拦截）
// ---------------------------------------------------------------------------

describe("buildRuntimeLogsRequest", () => {
  it("builds a valid request with engine whitelist and normalized tail", () => {
    const r = buildRuntimeLogsRequest({ engine: "docker", container: "web-01", tail: 200 });
    expect(r.ok).toBe(true);
    if (r.ok) {
      const req: RuntimeLogsRequest = r.params;
      expect(req).toEqual({ engine: "docker", container: "web-01", tail: 200 });
    }
    const d = buildRuntimeLogsRequest({ engine: "podman", container: "db" });
    expect(d.ok).toBe(true);
    if (d.ok) expect(d.params.tail).toBe(RUNTIME_LOGS_TAIL_DEFAULT);
  });
  it("rejects VM engines (no container log semantics)", () => {
    for (const engine of ["virsh", "qm", "pct", "containerd", ""]) {
      const r = buildRuntimeLogsRequest({ engine, container: "web-01" });
      expect(r.ok, `engine ${engine}`).toBe(false);
      if (!r.ok) expect(r.error).toBeTruthy();
    }
  });
  it("blocks option-injection and shell metachar container ids", () => {
    for (const bad of ["-rf", "web;rm -rf", "web$(id)", "web && ls", "web`id`", "web name", ""]) {
      const r = buildRuntimeLogsRequest({ engine: "docker", container: bad });
      expect(r.ok, `container ${JSON.stringify(bad)}`).toBe(false);
    }
  });
  it("blocks out-of-range tail with Chinese error", () => {
    const r = buildRuntimeLogsRequest({ engine: "docker", container: "web-01", tail: 501 });
    expect(r.ok).toBe(false);
    if (!r.ok) expect(r.error).toContain("501");
  });
});

describe("buildRuntimeControlRequest", () => {
  it("builds a valid request for whitelisted engine/op/instance", () => {
    const r = buildRuntimeControlRequest({ engine: "pct", op: "restart", instance: "vm.101" });
    expect(r.ok).toBe(true);
    if (r.ok) expect(r.params).toEqual({ engine: "pct", op: "restart", instance: "vm.101" });
  });
  it("rejects non-whitelisted engine", () => {
    const r = buildRuntimeControlRequest({ engine: "containerd", op: "stop", instance: "x1" });
    expect(r.ok).toBe(false);
    if (!r.ok) expect(r.error).toContain("containerd");
  });
  it("rejects rm/destroy/exec ops (deletion guard)", () => {
    for (const op of ["rm", "destroy", "exec", "kill", ""]) {
      const r = buildRuntimeControlRequest({ engine: "docker", op, instance: "x1" });
      expect(r.ok, `op ${op}`).toBe(false);
    }
  });
  it("blocks dangerous instance ids before hitting the wire", () => {
    for (const bad of ["-rf", "x1;rm", "x1$(id)", "x1|sh", "x 1", ""]) {
      const r = buildRuntimeControlRequest({ engine: "docker", op: "stop", instance: bad });
      expect(r.ok, `instance ${JSON.stringify(bad)}`).toBe(false);
    }
  });
});

// ---------------------------------------------------------------------------
// 实例筛选与排序
// ---------------------------------------------------------------------------

describe("filterAndSortInstances", () => {
  const web = makeInstance({ id: "d1", name: "web-01", engine: "docker", status: "running" });
  const db = makeInstance({ id: "d2", name: "db-01", engine: "docker", status: "exited" });
  const lxc = makeInstance({ id: "101", name: "ct-web", engine: "pct", status: "running", image: undefined });
  const paused = makeInstance({ id: "d3", name: "cache-01", engine: "docker", status: "paused", image: "redis:7" });

  it("engine filter keeps only matching engine", () => {
    const r = filterAndSortInstances([web, db, lxc, paused], { engine: "pct" });
    expect(r.map((i) => i.id)).toEqual(["101"]);
  });
  it("state filter uses normalized three states", () => {
    const running = filterAndSortInstances([web, db, lxc, paused], { state: "running" });
    expect(running.map((i) => i.name).sort()).toEqual(["ct-web", "web-01"]);
    const stopped = filterAndSortInstances([web, db, lxc, paused], { state: "stopped" });
    expect(stopped.map((i) => i.name)).toEqual(["db-01"]);
    const other = filterAndSortInstances([web, db, lxc, paused], { state: "other" });
    expect(other.map((i) => i.name)).toEqual(["cache-01"]);
  });
  it("keyword matches name/id/image/status case-insensitively", () => {
    expect(filterAndSortInstances([web, db, lxc, paused], { keyword: "REDIS" }).map((i) => i.id)).toEqual(["d3"]);
    expect(filterAndSortInstances([web, db, lxc, paused], { keyword: "d2" }).map((i) => i.name)).toEqual(["db-01"]);
    expect(filterAndSortInstances([web, db, lxc, paused], { keyword: "paused" }).map((i) => i.name)).toEqual(["cache-01"]);
    expect(filterAndSortInstances([web], { keyword: "  " }).map((i) => i.name)).toEqual(["web-01"]); // 空白全放行
  });
  it("sorts running first, then other, then stopped; stable by engine then name", () => {
    const mixed = [db, lxc, paused, web];
    const r = filterAndSortInstances(mixed, {});
    // running（web-01 引擎 docker 先于 pct 的 ct-web）→ other → stopped
    expect(r.map((i) => i.name)).toEqual(["web-01", "ct-web", "cache-01", "db-01"]);
  });
  it("empty input returns empty list (empty-state friendly)", () => {
    expect(filterAndSortInstances([], {})).toEqual([]);
  });
});

// ---------------------------------------------------------------------------
// 内存格式化与占比
// ---------------------------------------------------------------------------

describe("formatRuntimeMem / runtimeMemUsagePct / runtimeMemPctTone", () => {
  it("formats used/limit with unlimited marker", () => {
    expect(formatRuntimeMem(128, 0)).toBe("128 MB / 未设限");
    expect(formatRuntimeMem(128, 512)).toBe("128 MB / 512 MB");
    expect(formatRuntimeMem(2048, 4096)).toBe("2.0 GB / 4.0 GB");
    expect(formatRuntimeMem(0, 0)).toBe("0 MB / 未设限");
    expect(formatRuntimeMem(1024, 0)).toBe("1.0 GB / 未设限");
    expect(formatRuntimeMem(NaN, NaN)).toBe("0 MB / 未设限");
  });
  it("computes usage pct with limit guard and 100 clamp", () => {
    expect(runtimeMemUsagePct(128, 0)).toBeNull(); // 未设限
    expect(runtimeMemUsagePct(128, -1)).toBeNull();
    expect(runtimeMemUsagePct(128, 512)).toBeCloseTo(25);
    expect(runtimeMemUsagePct(0, 512)).toBe(0);
    expect(runtimeMemUsagePct(600, 512)).toBe(100); // 超 100% 收敛
    expect(runtimeMemUsagePct(NaN, 512)).toBe(0);
  });
  it("assigns tone thresholds", () => {
    expect(runtimeMemPctTone(null)).toBe("normal");
    expect(runtimeMemPctTone(25)).toBe("normal");
    expect(runtimeMemPctTone(74.9)).toBe("normal");
    expect(runtimeMemPctTone(75)).toBe("warn");
    expect(runtimeMemPctTone(89)).toBe("warn");
    expect(runtimeMemPctTone(90)).toBe("bad");
    expect(runtimeMemPctTone(100)).toBe("bad");
  });
});

// ---------------------------------------------------------------------------
// 筛选下拉元数据自洽
// ---------------------------------------------------------------------------

describe("RUNTIME_ENGINE_FILTERS", () => {
  it("covers all + 5 engines", () => {
    expect(RUNTIME_ENGINE_FILTERS).toHaveLength(6);
    expect(RUNTIME_ENGINE_FILTERS[0].id).toBe("all");
    const ids = RUNTIME_ENGINE_FILTERS.slice(1).map((f) => f.id);
    for (const e of RUNTIME_ENGINES) expect(ids).toContain(e);
  });
});