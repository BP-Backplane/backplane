import type { ClusterSummary, HeartbeatPayload, NodeRecord } from "../types/backplane";

export interface ClusterMemoryStats {
  onlineCount: number;
  offlineCount: number;
  sampledCount: number;
  usedBytes: number;
  totalBytes: number;
  totalAllBytes: number;
  pct: number | null;
}

export interface ClusterStats {
  onlineCount: number;
  totalCount: number;
  totalCores: number;
  cpuPct: number;
  mem: ClusterMemoryStats;
}

function isSampled(hb: HeartbeatPayload | undefined): hb is HeartbeatPayload {
  // Go 端 NodeRecord.LastHeartbeat 是值结构体，未采集节点序列化为
  // { timestamp_unix: 0, mem_used_bytes: 0, ... }，不能当作真实 0% 采样；
  // 真实心跳必有 timestamp_unix > 0（此时 mem_used_bytes: 0 才是真 0%）。
  return (
    hb !== undefined &&
    typeof hb.timestamp_unix === "number" &&
    hb.timestamp_unix > 0 &&
    Number.isFinite(hb.mem_used_bytes) &&
    hb.mem_used_bytes >= 0
  );
}

export function computeClusterStats(nodes: NodeRecord[], summary?: Partial<ClusterSummary> | null): ClusterStats {
  let totalCores = 0;
  let onlineCores = 0;
  let weightedCPUSum = 0;
  let usedBytes = 0;
  let totalBytes = 0;
  let totalAllBytes = 0;
  let onlineCount = 0;
  let sampledCount = 0;

  for (const n of nodes) {
    totalCores += n.host.cpu_cores || 0;
    totalAllBytes += n.host.mem_total_bytes || 0;

    if (n.status !== "online") continue;
    onlineCount++;

    if (n.host.cpu_cores > 0) {
      onlineCores += n.host.cpu_cores;
      weightedCPUSum += (n.last_heartbeat?.cpu_usage_pct ?? 0) * n.host.cpu_cores;
    }

    if (isSampled(n.last_heartbeat) && n.host.mem_total_bytes > 0) {
      sampledCount++;
      usedBytes += n.last_heartbeat.mem_used_bytes;
      totalBytes += n.host.mem_total_bytes;
    }
  }

  return {
    onlineCount,
    totalCount: nodes.length,
    totalCores: totalCores || summary?.cpu_cores_total || 0,
    cpuPct: onlineCores > 0 ? weightedCPUSum / onlineCores : summary?.cpu_usage_pct ?? 0,
    mem: {
      onlineCount,
      offlineCount: nodes.length - onlineCount,
      sampledCount,
      usedBytes,
      totalBytes,
      totalAllBytes,
      pct: totalBytes > 0 ? (usedBytes / totalBytes) * 100 : null,
    },
  };
}