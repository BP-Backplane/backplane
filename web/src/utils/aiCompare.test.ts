import { describe, expect, it } from "vitest";
import type { AIMetricsSnapshot, AIServiceRecord } from "../types/backplane";
import {
  AI_COMPARE_MAX,
  AI_COMPARE_MIN,
  buildCompareSnapshots,
  compareBestWorst,
  formatCompareValue,
  selectionGuidance,
  serviceCompareKey,
  sortCompareSnapshots,
} from "./aiCompare";

function svc(partial: Partial<AIServiceRecord> & { id: string }): AIServiceRecord {
  return {
    name: partial.name ?? partial.id,
    engine: "vllm",
    role: "inference",
    source: "docker",
    status: "running",
    capabilities: { can_stop: true, can_restart: true, can_logs: false, can_benchmark: false, can_manage_models: false },
    ...partial,
  };
}

function metrics(p: Partial<AIMetricsSnapshot>): AIMetricsSnapshot {
  return {
    requests_running: 0,
    requests_waiting: 0,
    kv_cache_usage_pct: 0,
    prompt_toks_per_sec: 0,
    gen_toks_per_sec: 0,
    has_prometheus_metrics: true,
    ...p,
  };
}

describe("selectionGuidance：2–6 边界校验", () => {
  it("少于 2 个服务时给出明确指引", () => {
    for (const n of [0, 1]) {
      const g = selectionGuidance(n);
      expect(g).not.toBeNull();
      expect(g).toContain(`请至少选择 ${AI_COMPARE_MIN} 个`);
      expect(g).toContain(`当前已选 ${n} 个`);
    }
  });

  it("2–6 个服务时指引为空", () => {
    for (const n of [2, 3, 4, 5, 6]) {
      expect(selectionGuidance(n)).toBeNull();
    }
  });

  it("超过 6 个服务时给出移除指引", () => {
    const g = selectionGuidance(8);
    expect(g).not.toBeNull();
    expect(g).toContain(`最多支持 ${AI_COMPARE_MAX} 个`);
    expect(g).toContain("请移除 2 个");
  });

  it("buildCompareSnapshots 对越界数量抛错", () => {
    expect(() => buildCompareSnapshots([svc({ id: "a" })])).toThrow(/数量超限/);
    const many = Array.from({ length: 7 }, (_, i) => svc({ id: `x${i}` }));
    expect(() => buildCompareSnapshots(many)).toThrow(/数量超限/);
    expect(buildCompareSnapshots(many.slice(0, 2))).toHaveLength(2);
  });
});

describe("buildCompareSnapshots：快照归一化", () => {
  it("优先取已加载模型，其次取第一个模型", () => {
    const ollama = svc({
      id: "o1",
      engine: "ollama",
      models: [
        { id: "qwen-unloaded", loaded: false },
        { id: "qwen-loaded", loaded: true },
      ],
    });
    const snap = buildCompareSnapshots([ollama, svc({ id: "s1" })])[0];
    expect(snap.model).toBe("qwen-loaded");

    const vllm = svc({ id: "s2", models: [{ id: "m-a" }, { id: "m-b" }] });
    expect(buildCompareSnapshots([vllm, svc({ id: "s1" })])[0].model).toBe("m-a");
  });

  it("映射单服务遥测指标（区别于节点级聚合）", () => {
    const s = svc({
      id: "s1",
      node_id: "n1",
      hostname: "gpu-node-1",
      vram_used_mb: 2048,
      metrics: metrics({
        gen_toks_per_sec: 42.5,
        prompt_toks_per_sec: 120.25,
        avg_ttft_ms: 88,
        avg_tpot_ms: 12.3,
        avg_e2e_ms: 5000,
        requests_waiting: 3,
        requests_running: 7,
        kv_cache_usage_pct: 66.6,
        avg_prefill_ms: 15.5,
        avg_queue_time_ms: 200,
        spec_accept_rate_pct: 71.1,
      }),
    });
    const snap = buildCompareSnapshots([s, svc({ id: "s2" })])[0];
    expect(snap.serviceKey).toBe("n1:s1");
    expect(snap.name).toBe("s1");
    expect(snap.node).toBe("gpu-node-1");
    expect(snap.engine).toBe("vllm");
    expect(snap.hasPrometheus).toBe(true);
    expect(snap.values.decodeTokPerSec).toBe(42.5);
    expect(snap.values.promptTokPerSec).toBe(120.25);
    expect(snap.values.ttftMs).toBe(88);
    expect(snap.values.tpotMs).toBe(12.3);
    expect(snap.values.e2eMs).toBe(5000);
    expect(snap.values.queuedRequests).toBe(3);
    expect(snap.values.runningRequests).toBe(7);
    expect(snap.values.kvCachePct).toBe(66.6);
    expect(snap.values.prefillMs).toBe(15.5);
    expect(snap.values.queueTimeMs).toBe(200);
    expect(snap.values.specAcceptRatePct).toBe(71.1);
    expect(snap.values.vramUsedMb).toBe(2048);
  });

  it("未暴露 Prometheus 指标时所有遥测值为缺失（—）", () => {
    const s = svc({ id: "s1", engine: "triton", metrics: metrics({ has_prometheus_metrics: false, gen_toks_per_sec: 9 }) });
    const snap = buildCompareSnapshots([s, svc({ id: "s2" })])[0];
    expect(snap.hasPrometheus).toBe(false);
    expect(snap.values.decodeTokPerSec).toBeNull();
    expect(formatCompareValue(snap, "decodeTokPerSec")).toEqual({ text: "—", missing: true, estimated: false });
  });

  it("tpot_approx 标记估算值（~ / 估算），绝不与聚合历史混用", () => {
    const s = svc({ id: "s1", metrics: metrics({ avg_tpot_ms: 9.9, tpot_approx: true }) });
    const snap = buildCompareSnapshots([s, svc({ id: "s2" })])[0];
    expect(snap.estimated.tpotMs).toBe(true);
    const f = formatCompareValue(snap, "tpotMs");
    expect(f.estimated).toBe(true);
    expect(f.text).toBe("~9.9 ms");
    expect(formatCompareValue(snap, "decodeTokPerSec").estimated).toBe(false);
  });

  it("serviceCompareKey 组合 node 与 id", () => {
    expect(serviceCompareKey(svc({ id: "a", node_id: "n1" }))).toBe("n1:a");
    expect(serviceCompareKey(svc({ id: "a" }))).toBe(":a");
  });
});

describe("sortCompareSnapshots：按指标排序，缺失值排最后", () => {
  function snapshots() {
    return buildCompareSnapshots([
      svc({ id: "b", name: "beta", metrics: metrics({ gen_toks_per_sec: 10 }) }),
      svc({ id: "c", name: "gamma" }), // 无 metrics → 缺失
      svc({ id: "a", name: "alpha", metrics: metrics({ gen_toks_per_sec: 50 }) }),
    ]);
  }

  it("asc：按值升序，缺失值排最后", () => {
    const out = sortCompareSnapshots(snapshots(), { key: "decodeTokPerSec", dir: "asc" });
    expect(out.map((s) => s.name)).toEqual(["beta", "alpha", "gamma"]);
    expect(out[2].values.decodeTokPerSec).toBeNull();
  });

  it("desc：按值降序，缺失值仍排最后", () => {
    const out = sortCompareSnapshots(snapshots(), { key: "decodeTokPerSec", dir: "desc" });
    expect(out.map((s) => s.name)).toEqual(["alpha", "beta", "gamma"]);
    expect(out[0].values.decodeTokPerSec).toBe(50);
  });

  it("按名称排序时缺失遥测值不影响", () => {
    const out = sortCompareSnapshots(snapshots(), { key: "name", dir: "asc" });
    expect(out.map((s) => s.name)).toEqual(["alpha", "beta", "gamma"]);
  });

  it("估算值参与正常数值排序", () => {
    const snaps = buildCompareSnapshots([
      svc({ id: "x", name: "x", metrics: metrics({ avg_tpot_ms: 5, tpot_approx: true }) }),
      svc({ id: "y", name: "y", metrics: metrics({ avg_tpot_ms: 20 }) }),
    ]);
    const out = sortCompareSnapshots(snaps, { key: "tpotMs", dir: "asc" });
    expect(out.map((s) => s.name)).toEqual(["x", "y"]);
    expect(out[0].estimated.tpotMs).toBe(true);
    expect(out[1].estimated.tpotMs).toBeUndefined();
  });
});

describe("compareBestWorst：最佳/最差标注", () => {
  it("higher 方向：吞吐最高为最佳，最低为最差", () => {
    const snaps = buildCompareSnapshots([
      svc({ id: "a", name: "a", metrics: metrics({ gen_toks_per_sec: 30 }) }),
      svc({ id: "b", name: "b", metrics: metrics({ gen_toks_per_sec: 80 }) }),
      svc({ id: "c", name: "c" }),
    ]);
    expect(compareBestWorst(snaps, "decodeTokPerSec")).toEqual({ bestKey: ":b", worstKey: ":a" });
  });

  it("lower 方向：TTFT 最低为最佳", () => {
    const snaps = buildCompareSnapshots([
      svc({ id: "a", name: "a", metrics: metrics({ avg_ttft_ms: 120 }) }),
      svc({ id: "b", name: "b", metrics: metrics({ avg_ttft_ms: 40 }) }),
    ]);
    expect(compareBestWorst(snaps, "ttftMs")).toEqual({ bestKey: ":b", worstKey: ":a" });
  });

  it("neutral 指标与全缺失时返回 null", () => {
    const snaps = buildCompareSnapshots([
      svc({ id: "a", name: "a", metrics: metrics({ requests_running: 2 }) }),
      svc({ id: "b", name: "b", metrics: metrics({ requests_running: 9 }) }),
    ]);
    expect(compareBestWorst(snaps, "runningRequests")).toBeNull();
    const bare = buildCompareSnapshots([svc({ id: "z" }), svc({ id: "y2" })]);
    expect(compareBestWorst(bare, "decodeTokPerSec")).toBeNull();
  });
});