import type { AlertEvent, DmesgEntry, HostMetricSample } from "../types/backplane";

// ---------------------------------------------------------------------------
// F-02 告警事件详情 / 事件时间轴抽屉的纯函数工具。
//
// 职责：
// 1. 计算以 triggered_at_unix 为中心、前后各 15 分钟的事件窗口；
// 2. 在窗口内过滤/对齐 CPU、Mem、磁盘 IO 指标；
// 3. 关联同一节点、同一窗口内的兄弟告警；
// 4. 拆分内核日志：可可靠对齐到窗口的带时间戳条目，
//    以及没有可靠时间戳、不应放到时间轴上的条目（前端单独分区展示）。
//
// 不依赖 React / fetch / DOM，全部可被 Vitest 直接单测。
// ---------------------------------------------------------------------------

/** 事件窗口（unix 秒，闭区间 [startTs, endTs]）。 */
export interface IncidentIncidentWindow {
  startTs: number;
  endTs: number;
}

/** 告警事件时间轴中可被对齐的条目。 */
export interface IncidentKernelLogEntry {
  time: number;
  entry: DmesgEntry;
}

/** 告警事件详情时间轴拆分结果。 */
export interface IncidentKernelLogSplit {
  /** 带可靠时间戳、且在窗口内的事件列表（按时间升序）。 */
  correlated: IncidentKernelLogEntry[];
  /** 没有可靠时间戳的条目（保持原顺序）。 */
  untimestamped: DmesgEntry[];
}

const LOG_MONTHS: Record<string, number> = {
  Jan: 0,
  Feb: 1,
  Mar: 2,
  Apr: 3,
  May: 4,
  Jun: 5,
  Jul: 6,
  Aug: 7,
  Sep: 8,
  Oct: 9,
  Nov: 10,
  Dec: 11,
};

/** 计算以触发时刻为中心、前后各 radiusSec（默认 15 分钟）的事件窗口。 */
export function incidentWindow(
  triggeredAtUnix: number,
  radiusSec = 900
): IncidentIncidentWindow {
  return {
    startTs: triggeredAtUnix - radiusSec,
    endTs: triggeredAtUnix + radiusSec,
  };
}

/** 指标采样点是否落在事件窗口内。 */
export function isMetricInWindow(sample: HostMetricSample, win: IncidentIncidentWindow): boolean {
  return sample.ts >= win.startTs && sample.ts <= win.endTs;
}

/** 在窗口内过滤指标采样点（保持原顺序）。 */
export function filterMetricsInWindow(
  history: HostMetricSample[],
  win: IncidentIncidentWindow
): HostMetricSample[] {
  return history.filter((s) => isMetricInWindow(s, win));
}

export interface IncidentStats {
  count: number;
  cpuMax: number;
  cpuAvg: number;
  memMax: number;
  memAvg: number;
  diskReadMax: number;
  diskWriteMax: number;
  iopsMax: number;
}

/** 窗口内指标关键统计（窗口为空时全部为 0）。 */
export function computeIncidentStats(history: HostMetricSample[]): IncidentStats {
  if (history.length === 0) {
    return {
      count: 0,
      cpuMax: 0,
      cpuAvg: 0,
      memMax: 0,
      memAvg: 0,
      diskReadMax: 0,
      diskWriteMax: 0,
      iopsMax: 0,
    };
  }
  let cpuSum = 0;
  let memSum = 0;
  let cpuMax = -Infinity;
  let memMax = -Infinity;
  let diskReadMax = 0;
  let diskWriteMax = 0;
  let iopsMax = 0;
  for (const s of history) {
    cpuSum += s.cpu_pct;
    memSum += s.mem_used_pct;
    cpuMax = Math.max(cpuMax, s.cpu_pct);
    memMax = Math.max(memMax, s.mem_used_pct);
    diskReadMax = Math.max(diskReadMax, s.disk_read_bps);
    diskWriteMax = Math.max(diskWriteMax, s.disk_write_bps);
    iopsMax = Math.max(iopsMax, s.disk_iops);
  }
  return {
    count: history.length,
    cpuMax: round1(cpuMax),
    cpuAvg: round1(cpuSum / history.length),
    memMax: round1(memMax),
    memAvg: round1(memSum / history.length),
    diskReadMax,
    diskWriteMax,
    iopsMax: round1(iopsMax),
  };
}

/**
 * 解析内核日志条目的时间为 unix 秒。
 * 支持 ISO 8601（含 "T"/空格分隔）、以及 syslog 风格 "Mon d HH:MM:SS"（无年份，
 * 按 nowUnix 推断年份：晚于当前时刻 1 天以上则回退一年）。
 * 解析不出可靠时间返回 null。
 */
export function parseIncidentLogTime(raw: string | undefined, nowUnix?: number): number | null {
  const s = (raw ?? "").trim();
  if (!s) return null;
  // 先匹配 syslog 风格（无年份），避免被 Node/V8 的宽松 Date.parse 误解析。
  const m = /^([A-Z][a-z]{2})\s+(\d{1,2})\s+(\d{1,2}):(\d{2}):(\d{2})/.exec(s);
  if (m) {
    const month = LOG_MONTHS[m[1]];
    if (month === undefined) return null;
    const now = nowUnix ?? Math.floor(Date.now() / 1000);
    let year = new Date(now * 1000).getFullYear();
    const day = Number(m[2]);
    let ts = Date.UTC(year, month, day, Number(m[3]), Number(m[4]), Number(m[5]));
    if (ts > now * 1000 + 86_400_000) {
      year -= 1;
      ts = Date.UTC(year, month, day, Number(m[3]), Number(m[4]), Number(m[5]));
    }
    return Math.floor(ts / 1000);
  }
  const ms = Date.parse(s);
  if (Number.isFinite(ms)) return Math.floor(ms / 1000);
  return null;
}

/**
 * 把内核日志条目拆分为：
 * - correlated：有可靠时间戳且落在事件窗口内的条目（按时间升序）；
 * - untimestamped：没有可靠时间戳的条目（保留原顺序）。
 */
export function splitIncidentKernelLogs(
  entries: DmesgEntry[],
  event: AlertEvent,
  nowUnix?: number
): IncidentKernelLogSplit {
  const win = incidentWindow(event.triggered_at_unix);
  const correlated: IncidentKernelLogEntry[] = [];
  const untimestamped: DmesgEntry[] = [];
  for (const entry of entries) {
    const time = parseIncidentLogTime(entry.time, nowUnix);
    if (time === null) {
      untimestamped.push(entry);
      continue;
    }
    if (time >= win.startTs && time <= win.endTs) {
      correlated.push({ time, entry });
    }
  }
  correlated.sort((a, b) => a.time - b.time);
  return { correlated, untimestamped };
}

/**
 * 关联同一节点、且触发时间落在事件窗口内的兄弟告警（排除事件自身）。
 * 按触发时间升序返回。
 */
export function correlateSiblingAlerts(
  events: AlertEvent[],
  event: AlertEvent
): AlertEvent[] {
  const win = incidentWindow(event.triggered_at_unix);
  return events
    .filter(
      (e) =>
        e.id !== event.id &&
        e.node_id === event.node_id &&
        e.triggered_at_unix >= win.startTs &&
        e.triggered_at_unix <= win.endTs
    )
    .sort((a, b) => a.triggered_at_unix - b.triggered_at_unix);
}

function round1(v: number): number {
  return Math.round(v * 10) / 10;
}