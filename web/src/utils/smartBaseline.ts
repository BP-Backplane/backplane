import type { PhysicalDiskDetail } from "../types/backplane";

/**
 * SMART 磁盘健康基线（nodeId + 序列号）。
 * 缓存于浏览器 localStorage，供 NodeDisksView 展开 SMART 详情时做渐进式劣化对比。
 */

export const SMART_BASELINE_STORAGE_KEY = "backplane.smart_baseline.v1";

export interface SmartBaselineAttribute {
  raw_value: number;
  current_display?: string;
}

export interface SmartBaselineRecord {
  saved_at_unix: number;
  attributes: Record<string, SmartBaselineAttribute>;
  temp_c?: number;
  health_status?: string;
}

export type SmartBaselineStore = Record<string, Record<string, SmartBaselineRecord>>;

// 视为无效/占位序列号的字符串（大写化、去空格/下划线后比较）。
const SERIAL_PLACEHOLDERS = new Set([
  "UNKNOWN",
  "UNKNOWN0",
  "N/A",
  "NA",
  "NONE",
  "NULL",
  "NULL0",
  "EMPTY",
  "-",
  "TOBEFILLED",
  "SERIAL",
  "SERIALNUMBER",
  "SERNUM",
  "SERNUMBER",
  "DEFAULT",
  "PENDING",
  "TBD",
  "000000",
  "0000000",
  "00000000",
  "0",
  "00",
  "000",
  "0000",
  "00000",
  "000000000",
]);

// 形如 sda / sda1 / nvme0n1 / vda 的设备名不作为序列号。
const DEVICE_NAME_RE = /^(NVME\d+N\d+|SD[A-Z]+\d*|HDA[A-Z]+\d*|VDA[A-Z]*\d*|NVME\d+)$/;

export function normalizeSerial(serial?: string | null): string | null {
  const s = (serial ?? "").trim().toUpperCase().replace(/[\s_-]+/g, "");
  if (!s) return null;
  if (SERIAL_PLACEHOLDERS.has(s)) return null;
  if (DEVICE_NAME_RE.test(s)) return null;
  return s;
}

function getLocalStorage(): Pick<Storage, "getItem" | "setItem" | "removeItem"> | undefined {
  return (globalThis as { localStorage?: Pick<Storage, "getItem" | "setItem" | "removeItem"> }).localStorage;
}

export function readSmartBaselineStore(storage?: Pick<Storage, "getItem" | "setItem" | "removeItem">): SmartBaselineStore {
  try {
    const st = storage ?? getLocalStorage();
    const raw = st?.getItem(SMART_BASELINE_STORAGE_KEY);
    if (!raw) return {};
    const parsed = JSON.parse(raw);
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) return parsed as SmartBaselineStore;
    return {};
  } catch {
    return {};
  }
}

export function writeSmartBaselineStore(store: SmartBaselineStore, storage?: Pick<Storage, "getItem" | "setItem" | "removeItem">): void {
  try {
    const st = storage ?? getLocalStorage();
    st?.setItem(SMART_BASELINE_STORAGE_KEY, JSON.stringify(store));
  } catch {
    /* localStorage 不可用时静默降级 */
  }
}

export function getSmartBaseline(
  nodeId: string,
  serial: string | null,
  storage?: Pick<Storage, "getItem" | "setItem" | "removeItem">
): SmartBaselineRecord | null {
  if (!serial) return null;
  return readSmartBaselineStore(storage)[nodeId]?.[serial] ?? null;
}

export function saveSmartBaseline(
  nodeId: string,
  disk: PhysicalDiskDetail,
  savedAtUnix?: number,
  storage?: Pick<Storage, "getItem" | "setItem" | "removeItem">
): SmartBaselineRecord | null {
  const serial = normalizeSerial(disk.serial);
  if (!serial) return null;
  const store = readSmartBaselineStore(storage);
  const rec: SmartBaselineRecord = {
    saved_at_unix: savedAtUnix ?? Math.floor(Date.now() / 1000),
    attributes: Object.fromEntries(
      (disk.attributes ?? []).map((a) => [
        String(a.id),
        { raw_value: a.raw_value, current_display: a.current_display },
      ])
    ),
    temp_c: disk.temp_c,
    health_status: disk.health_status,
  };
  store[nodeId] = { ...(store[nodeId] ?? {}), [serial]: rec };
  writeSmartBaselineStore(store, storage);
  return rec;
}

export function updateSmartBaseline(
  nodeId: string,
  disk: PhysicalDiskDetail,
  savedAtUnix?: number,
  storage?: Pick<Storage, "getItem" | "setItem" | "removeItem">
): SmartBaselineRecord | null {
  return saveSmartBaseline(nodeId, disk, savedAtUnix, storage);
}

export function clearSmartBaseline(
  nodeId: string,
  serial?: string | null,
  storage?: Pick<Storage, "getItem" | "setItem" | "removeItem">
): boolean {
  const store = readSmartBaselineStore(storage);
  const nodeMap = store[nodeId];
  if (!nodeMap) return false;
  if (serial) {
    if (!nodeMap[serial]) return false;
    delete nodeMap[serial];
  } else {
    delete store[nodeId];
  }
  writeSmartBaselineStore(store, storage);
  return true;
}

const SMART_BAD_SECTOR_IDS = new Set(["5", "196", "197", "198"]);
const SMART_UNCORRECTABLE_IDS = new Set(["198"]);
const SMART_MEDIA_ERRORS_ID = "nvme_media_errors";
const TEMP_RISE_DEG_C = 8;

const STATUS_SEVERITY: Record<string, number> = {
  healthy: 0,
  info: 1,
  warn: 2,
  critical: 3,
};

function statusSeverity(s: string): number {
  const k = (s || "").trim().toLowerCase();
  if (STATUS_SEVERITY[k] !== undefined) return STATUS_SEVERITY[k];
  if (k.includes("fail") || k.includes("fault") || k.includes("bad") || k.includes("off") || k.includes("degrad")) return 3;
  if (k.includes("warn") || k.includes("rebuild")) return 2;
  return 0;
}

export interface SmartAttributeDelta {
  id: string;
  label: string;
  delta: number;
}

export interface SmartBaselineComparison {
  serial: string;
  saved_at_unix: number;
  attributeDeltas: SmartAttributeDelta[];
  newBadSectors: number;
  uncorrectableDelta: number;
  mediaErrorsDelta: number;
  tempDeltaC: number | null;
  healthRegression: boolean;
  degraded: boolean;
}

export function compareSmartWithBaseline(
  disk: PhysicalDiskDetail,
  baseline: SmartBaselineRecord
): SmartBaselineComparison {
  const serial = normalizeSerial(disk.serial) ?? "";
  const current = new Map((disk.attributes ?? []).map((a) => [String(a.id), a]));
  const attributeDeltas: SmartAttributeDelta[] = [];
  let newBadSectors = 0;
  let uncorrectableDelta = 0;
  let mediaErrorsDelta = 0;
  for (const [id, b] of Object.entries(baseline.attributes)) {
    const c = current.get(id);
    if (!c) continue;
    const delta = c.raw_value - b.raw_value;
    if (delta !== 0) attributeDeltas.push({ id, label: c.label, delta });
    if (SMART_BAD_SECTOR_IDS.has(id)) newBadSectors += delta;
    if (SMART_UNCORRECTABLE_IDS.has(id)) uncorrectableDelta += delta;
    if (id === SMART_MEDIA_ERRORS_ID) mediaErrorsDelta += delta;
  }
  const tempDeltaC =
    disk.temp_c !== undefined && baseline.temp_c !== undefined ? disk.temp_c - baseline.temp_c : null;
  const healthRegression = statusSeverity(disk.health_status) > statusSeverity(baseline.health_status ?? "");
  const degraded =
    newBadSectors > 0 ||
    uncorrectableDelta > 0 ||
    mediaErrorsDelta > 0 ||
    (tempDeltaC !== null && tempDeltaC >= TEMP_RISE_DEG_C) ||
    healthRegression;
  return {
    serial,
    saved_at_unix: baseline.saved_at_unix,
    attributeDeltas,
    newBadSectors,
    uncorrectableDelta,
    mediaErrorsDelta,
    tempDeltaC,
    healthRegression,
    degraded,
  };
}

