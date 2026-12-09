export interface TripletPerm {
  r: boolean;
  w: boolean;
  x: boolean;
}

export interface ParsedUnixMode {
  suid: boolean;
  sgid: boolean;
  sticky: boolean;
  owner: TripletPerm;
  group: TripletPerm;
  other: TripletPerm;
}

function decodeDigit(n: number): TripletPerm {
  return {
    r: (n & 4) !== 0,
    w: (n & 2) !== 0,
    x: (n & 1) !== 0,
  };
}

function encodeDigit(p: TripletPerm): number {
  return (p.r ? 4 : 0) + (p.w ? 2 : 0) + (p.x ? 1 : 0);
}

export function parseOctalMode(octalStr: string): ParsedUnixMode {
  const cleaned = octalStr.trim().replace(/^0o/i, "");
  const val = Number.parseInt(cleaned || "0644", 8);
  const safe = Number.isFinite(val) && val >= 0 ? val & 0o7777 : 0o644;
  return {
    suid: (safe & 0o4000) !== 0,
    sgid: (safe & 0o2000) !== 0,
    sticky: (safe & 0o1000) !== 0,
    owner: decodeDigit((safe >> 6) & 7),
    group: decodeDigit((safe >> 3) & 7),
    other: decodeDigit(safe & 7),
  };
}

export function formatOctalMode(m: ParsedUnixMode): string {
  const spec = (m.suid ? 4 : 0) + (m.sgid ? 2 : 0) + (m.sticky ? 1 : 0);
  const o = encodeDigit(m.owner);
  const g = encodeDigit(m.group);
  const t = encodeDigit(m.other);
  return `${spec}${o}${g}${t}`;
}

export function formatSymbolicMode(m: ParsedUnixMode, isDir = false): string {
  const prefix = isDir ? "d" : "-";
  const oX = m.suid ? (m.owner.x ? "s" : "S") : m.owner.x ? "x" : "-";
  const gX = m.sgid ? (m.group.x ? "s" : "S") : m.group.x ? "x" : "-";
  const tX = m.sticky ? (m.other.x ? "t" : "T") : m.other.x ? "x" : "-";
  return (
    prefix +
    (m.owner.r ? "r" : "-") +
    (m.owner.w ? "w" : "-") +
    oX +
    (m.group.r ? "r" : "-") +
    (m.group.w ? "w" : "-") +
    gX +
    (m.other.r ? "r" : "-") +
    (m.other.w ? "w" : "-") +
    tX
  );
}
