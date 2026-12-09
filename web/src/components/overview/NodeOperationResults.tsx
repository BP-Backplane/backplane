import { useEffect, useRef, useState } from "react";
import clsx from "clsx";

type NodeOperationResult = {
  node_id: string;
  name: string;
  status: "success" | "failed" | "offline" | "skipped";
  message?: string;
};

const STATUS_LABEL = { success: "完成", failed: "失败", offline: "离线", skipped: "跳过" };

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
      {results.map((result) => (
        <details key={result.node_id} className="rounded-lg border border-zinc-800 bg-zinc-950/50 px-3 py-2">
          <summary className="cursor-pointer text-sm text-zinc-200">
            {result.name || result.node_id}
            <span className={clsx("ml-2 text-xs", result.status === "success" ? "text-emerald-400" : "text-amber-400")}>
              {STATUS_LABEL[result.status]}
            </span>
          </summary>
          {result.message && <pre className="mt-2 max-h-48 overflow-auto whitespace-pre-wrap break-words text-xs text-zinc-400">{result.message}</pre>}
        </details>
      ))}
    </div>
  );
}
