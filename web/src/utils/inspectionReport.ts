export type InspectionSeverity = "critical" | "warning" | "ok" | "error" | "offline";

export type InspectionFinding = {
  check: string;
  severity: InspectionSeverity;
  summary: string;
  detail?: string;
};

export type InspectionResult = {
  node_id: string;
  name: string;
  status: "success" | "failed" | "offline" | "skipped";
  message?: string;
  severity?: InspectionSeverity;
  findings?: InspectionFinding[];
};

const SEVERITY_RANK: Record<InspectionSeverity, number> = {
  critical: 0,
  error: 1,
  warning: 2,
  ok: 3,
  offline: 4,
};

export function resultSeverity(result: InspectionResult): InspectionSeverity {
  return result.severity ?? (result.status === "offline" ? "offline" : "ok");
}

export function sortResultsWithAnomaliesFirst(results: InspectionResult[]): InspectionResult[] {
  return [...results].sort(
    (a, b) => SEVERITY_RANK[resultSeverity(a)] - SEVERITY_RANK[resultSeverity(b)],
  );
}

export function exportInspectionCSV(results: InspectionResult[]): string {
  const rows = results.map((result) => [
    result.node_id,
    result.name || result.node_id,
    result.status,
    resultSeverity(result),
    (result.findings ?? []).map((finding) => finding.summary).join("; ") || result.message || "",
  ]);
  return rows.map((row) => rowsEscape(row)).join("\n");
}

function csvField(value: string): string {
  return /[",\n\r]/.test(value) ? `"${value.replace(/"/g, '""')}"` : value;
}

function rowsEscape(row: string[]): string {
  return row.map(csvField).join(",");
}