import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { CpuCoreHeatmap } from "./CpuCoreHeatmap";
import { ErrorBoundary } from "./ErrorBoundary";
import { FindingRow } from "./NodePerfAnalysisView";
import { firewallEngineSummary } from "../utils/network";
import type { CoreCPUStat, DiagFinding, NetFirewallStatus } from "../types/backplane";

describe("null-array safety against Go nil slices", () => {
  it("renders FindingRow safely when culprits/evidence/suggestions are null", () => {
    const finding = {
      id: "network_tcp_retrans_critical",
      category: "network",
      severity: "critical",
      title: "TCP 重传率过高",
      summary: "TCP 重传率 3.45%",
      evidence: null,
      culprits: null,
      suggestions: null,
    } as unknown as DiagFinding;

    const collapsed = renderToStaticMarkup(
      createElement(FindingRow, { finding, expanded: false, onToggle: () => {} })
    );
    expect(collapsed).toContain("TCP 重传率过高");

    const expanded = renderToStaticMarkup(
      createElement(FindingRow, { finding, expanded: true, onToggle: () => {} })
    );
    expect(expanded).toContain("TCP 重传率 3.45%");
  });

  it("renders CpuCoreHeatmap safely when perCore is null", () => {
    const html = renderToStaticMarkup(
      createElement(CpuCoreHeatmap, {
        aggregate: null,
        perCore: null as unknown as CoreCPUStat[],
      })
    );
    expect(html).toContain("未采集到每核 CPU 时间片数据");
  });

  it("renders CpuCoreHeatmap aggregate bar safely when aggregate exists and perCore is empty", () => {
    const agg: CoreCPUStat = {
      core_id: "cpu",
      user_pct: 12.5,
      nice_pct: 0,
      system_pct: 4.5,
      idle_pct: 83.0,
      iowait_pct: 0,
      irq_pct: 0,
      softirq_pct: 0,
      steal_pct: 0,
      busy_pct: 17.0,
    };
    const html = renderToStaticMarkup(
      createElement(CpuCoreHeatmap, {
        aggregate: agg,
        perCore: [],
      })
    );
    expect(html).toContain("整机 CPU");
    expect(html).toContain("Busy 17.0%");
  });

  it("computes firewallEngineSummary safely when engines is null", () => {
    const status = {
      os: "linux",
      engines: null,
      listen_ports: null,
      collected_at_unix: 1700000000,
    } as unknown as NetFirewallStatus;
    expect(firewallEngineSummary(status)).toEqual({ on: 0, off: 0, unknown: 0, total: 0 });
  });

  it("renders ErrorBoundary fallback card instead of throwing when getDerivedStateFromError catches an error", () => {
    const state = ErrorBoundary.getDerivedStateFromError(new Error("boom null length"));
    expect(state.hasError).toBe(true);
    expect(state.error?.message).toBe("boom null length");
  });
});
