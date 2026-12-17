import { useEffect, useRef, useState } from "react";
import clsx from "clsx";
import { sortResultsWithAnomaliesFirst, type InspectionFinding, type InspectionSeverity } from "../../utils/inspectionReport";

type NodeOperationResult = {
  node_id: string;
  name: string;
  status: "success" | "failed" | "offline" | "skipped";
  message?: string;
  severity?: InspectionSeverity;
  findings?: InspectionFinding[];
};

const STATUS_LABEL = { success: "完成", failed: "失败", offline: "离线", skipped: "跳过" };
const SEVERITY_LABEL: Record<InspectionSeverity, string> = {
  critical: "严重",
  warning: "警告",
  ok: "正常",
  error: "异常",
  offline: "离线",
};
const SEVERITY_CLASS: Record<InspectionSeverity, string> = {
  critical: "bg-rose-500/15 text-rose-400",
  error: "bg-orange-500/15 text-orange-400",
  warning: "bg-amber-500/15 text-amber-400",
  ok: "bg-emerald-500/15 text-emerald-400",
  offline: "bg-zinc-500/15 text-zinc-400",
};

export function useNodeOperation() {
  const [total, setTotal] = useState<number | null>(null);
  const [results, setResults] = useState<NodeOperationResult[]>([]);
  const [error, setError] = useState("");
  const [running, setRunning] = useState(false);
  const request = useRef<AbortController | null>(null);
  useEffect(() => () => request.current?.abort(), []);

  const cancel = () => request.current?.abort();
  const run = async (url: string, body: object) => {
    if (request.current) return;
    const controller = new AbortController();
    request.current = controller;
    setTotal(null);
    setError("");
    setResults([]);
    setRunning(true);
    try {
      const response = await fetch(url, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
        signal: controller.signal,
      });
      if (!response.ok || !response.body) {
        const failure = await response.json().catch(() => ({}));
        throw new Error(failure.error || `请求失败（HTTP ${response.status}）`);
      }
      const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
      let buffer = "";
      let expected: number | null = null;
      let received = 0;
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        buffer += value;
        const lines = buffer.split("\n");
        buffer = lines.pop() ?? "";
        for (const line of lines.filter(Boolean)) {
          const record = JSON.parse(line) as { total: number } | NodeOperationResult;
          if ("total" in record) {
            expected = record.total;
            setTotal(expected);
          } else {
            received++;
            setResults((current) => [...current, record]);
          }
        }
      }
      if (buffer || expected === null || received !== expected) throw new Error("连接中断，只收到部分结果");
    } catch (error) {
      setError(controller.signal.aborted ? "已停止等待结果" : error instanceof Error ? error.message : String(error));
    } finally {
      request.current = null;
      setRunning(false);
    }
  };
  return { total, results, error, running, run, cancel };
}

export function NodeOperationResults({ total, results, error, running }: ReturnType<typeof useNodeOperation>) {
  return (
    <div className="space-y-2" aria-live="polite">
      {total !== null && (
        <p className="text-xs text-zinc-400">
          已收到 {results.length}/{total} 台结果 · {results.filter((result) => result.status === "success").length} 台完成
        </p>
      )}
      {running && total === null && <p className="text-xs text-zinc-400">正在提交请求…</p>}
      {error && <p role="alert" className="text-xs text-rose-400">{error}</p>}
      {sortResultsWithAnomaliesFirst(results).map((result) => (
        <details key={result.node_id} className="rounded-lg border border-zinc-800 bg-zinc-950/50 px-3 py-2">
          <summary className="cursor-pointer text-sm text-zinc-200">
            {result.name || result.node_id}
            <span className={clsx("ml-2 text-xs", result.status === "success" ? "text-emerald-400" : "text-amber-400")}>
              {STATUS_LABEL[result.status]}
            </span>
            {result.severity && (
              <span className={clsx("ml-2 rounded px-1.5 py-0.5 text-[10px]", SEVERITY_CLASS[result.severity])}>
                {SEVERITY_LABEL[result.severity]}
              </span>
            )}
          </summary>
          {result.message && <pre className="mt-2 max-h-48 overflow-auto whitespace-pre-wrap break-words text-xs text-zinc-400">{result.message}</pre>}
          {result.findings && result.findings.length > 0 && (
            <ul className="mt-2 space-y-1.5">
              {result.findings.map((finding, index) => (
                <li key={`${finding.check}-${index}`} className="text-xs text-zinc-400">
                  <span className={clsx("rounded px-1 py-0.5 text-[10px]", SEVERITY_CLASS[finding.severity])}>
                    {SEVERITY_LABEL[finding.severity]}
                  </span>
                  <span className="ml-2 text-zinc-300">{finding.summary}</span>
                  {finding.check && <span className="ml-2 text-zinc-500">[{finding.check}]</span>}
                  {finding.detail && <div className="mt-1 whitespace-pre-wrap break-words text-zinc-500">{finding.detail}</div>}
                </li>
              ))}
            </ul>
          )}
        </details>
      ))}
    </div>
  );
}
