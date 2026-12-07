import type { NodeRecord, NodeTopologyResponse } from "../types/backplane";

/**
 * Interpolates a normalized [0, 1] heat value into a blue -> cyan -> amber -> red hex color.
 */
export function heatToColor(ratio: number): string {
  const t = Math.max(0, Math.min(1, Number.isFinite(ratio) ? ratio : 0));
  const stops: Array<[number, [number, number, number]]> = [
    [0.0, [59, 130, 246]],  // blue-500
    [0.35, [6, 182, 212]],  // cyan-500
    [0.7, [245, 158, 11]],  // amber-500
    [1.0, [239, 68, 68]],   // red-500
  ];

  for (let i = 0; i < stops.length - 1; i++) {
    const [t0, c0] = stops[i];
    const [t1, c1] = stops[i + 1];
    if (t >= t0 && t <= t1) {
      const k = (t - t0) / (t1 - t0);
      const r = Math.round(c0[0] + (c1[0] - c0[0]) * k);
      const g = Math.round(c0[1] + (c1[1] - c0[1]) * k);
      const b = Math.round(c0[2] + (c1[2] - c0[2]) * k);
      return `rgb(${r}, ${g}, ${b})`;
    }
  }
  return "rgb(239, 68, 68)";
}

export function formatBytes(bytes: number): string {
  if (!bytes || bytes <= 0) return "0 B";
  const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
  let idx = 0;
  let val = bytes;
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024;
    idx++;
  }
  return `${val >= 100 ? val.toFixed(0) : val.toFixed(1)} ${units[idx]}`;
}

export function formatThroughput(bytesPerSec: number): string {
  if (!bytesPerSec || bytesPerSec <= 0) return "0 B/s";
  return `${formatBytes(bytesPerSec)}/s`;
}

export function formatUptime(sec: number): string {
  if (!sec || sec <= 0) return "0m";
  const d = Math.floor(sec / 86400);
  const h = Math.floor((sec % 86400) / 3600);
  const m = Math.floor((sec % 3600) / 60);
  if (d > 0) return `${d}d ${h}h`;
  if (h > 0) return `${h}h ${m}m`;
  return `${m}m`;
}

export function computeNodeHeatScore(node: NodeRecord): number {
  const cores = Math.max(1, node.host.cpu_cores || 1);
  const loadRatio = Math.min(1, (node.last_heartbeat?.load1 ?? 0) / cores);
  const memRatio =
    node.host.mem_total_bytes > 0
      ? (node.last_heartbeat?.mem_used_bytes ?? node.host.mem_used_bytes) / node.host.mem_total_bytes
      : 0;
  return Math.max(loadRatio, memRatio * 0.85);
}

/**
 * Generates a sanitized GitHub Issue Markdown template for requesting a hardware chassis/board blueprint.
 */
export function generateBlueprintIssueMarkdown(node: NodeRecord, topo: NodeTopologyResponse): string {
  const dmi = node.host.dmi;
  const vendor = dmi?.sys_vendor || "Unknown";
  const product = dmi?.product_name || "Unknown";
  const board = dmi?.board_name || "Unknown";

  const slots = topo.graph.nodes
    .filter((n) => n.kind === "PCIE_SLOT")
    .map(
      (s) =>
        `- \`${s.name}\` | type: ${String(s.metadata?.slot_type ?? "-")} | bus: \`${String(s.metadata?.bus_address ?? "-")}\` | usage: ${String(s.metadata?.usage ?? "-")}`
    );

  const gpus = topo.graph.nodes.filter((n) => n.kind === "GPU");
  const nics = topo.graph.nodes.filter((n) => n.kind === "NIC");
  const ctrls = topo.graph.nodes.filter((n) => n.kind === "STORAGE_CONTROLLER");
  const dimms = topo.graph.nodes.filter((n) => n.kind === "DIMM_SLOT");

  return [
    `### Hardware Blueprint Request: ${vendor} ${product}`,
    "",
    "**DMI / SMBIOS Fingerprint**",
    `- System Vendor: \`${vendor}\``,
    `- Product Name: \`${product}\``,
    `- Board Name: \`${board}\``,
    `- Architecture: \`${node.host.arch}\``,
    `- CPU: \`${node.host.cpu_model || "Unknown"}\` (${node.host.cpu_cores} threads)`,
    "",
    "**Discovered Counts**",
    `- DIMM Slots: ${dimms.length} (${dimms.filter((d) => d.metadata?.populated).length} populated)`,
    `- PCIe Slots: ${slots.length}`,
    `- GPUs / Accelerators: ${gpus.length}`,
    `- Physical NICs: ${nics.length}`,
    `- Storage Controllers: ${ctrls.length}`,
    "",
    "**PCIe Slot Map (SMBIOS Type 9)**",
    slots.length > 0 ? slots.join("\n") : "_No SMBIOS Type 9 slots reported by firmware._",
    "",
    "_Generated automatically by Backplane (sensitive IPs, serials, and MACs omitted)._",
  ].join("\n");
}

/**
 * Copies text safely over both HTTPS (`navigator.clipboard`) and plain HTTP (`execCommand`).
 */
export async function copyTextToClipboard(text: string): Promise<boolean> {
  if (typeof navigator !== "undefined" && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // fall through to textarea fallback
    }
  }
  if (typeof document === "undefined") return false;
  const ta = document.createElement("textarea");
  ta.value = text;
  ta.style.position = "fixed";
  ta.style.opacity = "0";
  ta.style.left = "-9999px";
  document.body.appendChild(ta);
  ta.focus();
  ta.select();
  let ok = false;
  try {
    ok = document.execCommand("copy");
  } catch {
    ok = false;
  } finally {
    document.body.removeChild(ta);
  }
  return ok;
}
