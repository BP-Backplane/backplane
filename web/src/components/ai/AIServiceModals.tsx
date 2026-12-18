import { useCallback, useEffect, useMemo, useState } from "react";
import clsx from "clsx";
import {
  Copy,
  Download,
  Loader2,
  Play,
  RefreshCw,
  Trash2,
  X,
} from "lucide-react";
import { toast } from "sonner";
import type {
  AIBenchmarkResult,
  AIServiceRecord,
  NodeRecord,
} from "../../types/backplane";
import { CustomSelect } from "../CustomSelect";

// ===========================================================================
// AI 服务独立弹窗（Benchmark / Logs / Ollama 模型管理 / 自定义端点添加），
// 自 AIServicesView 拆出，行为与 Props 签名 100% 不变。
// formatBytesCompact 为 Ollama 模型体积展示所用（其余格式化器留在主视图）。
// ===========================================================================

function formatBytesCompact(bytes?: number): string {
  if (!bytes || bytes <= 0) return "-";
  const gib = bytes / (1024 * 1024 * 1024);
  if (gib >= 1) return `${gib.toFixed(1)} GiB`;
  const mib = bytes / (1024 * 1024);
  return `${mib.toFixed(0)} MiB`;
}

export function BenchmarkModal({
  service,
  defaultNodeId,
  onClose,
}: {
  service: AIServiceRecord;
  defaultNodeId?: string;
  onClose: () => void;
}) {
  const targetNodeId = service.node_id || defaultNodeId || "";
  const defaultModel = service.models?.find((m) => m.loaded)?.id || service.models?.[0]?.id || "";
  const [model, setModel] = useState(defaultModel);
  const [prompt, setPrompt] = useState("用一句话简要说明分布式推理中 Prefill 和 Decode 分离的优势。");
  const [maxTokens, setMaxTokens] = useState(64);
  const [running, setRunning] = useState(false);
  const [result, setResult] = useState<AIBenchmarkResult | null>(null);

  const runTest = async () => {
    if (!targetNodeId || !service.endpoint) return;
    setRunning(true);
    setResult(null);
    try {
      const res = await fetch(`/api/v1/nodes/${encodeURIComponent(targetNodeId)}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          action: "ai_service_benchmark",
          params: {
            endpoint: service.endpoint,
            api_type: service.api_type || "openai",
            model: model.trim(),
            prompt: prompt.trim(),
            max_tokens: maxTokens,
            manual_id: service.manual_id || "",
          },
        }),
      });
      const data = await res.json();
      const bench = data?.data?.benchmark as AIBenchmarkResult | undefined;
      if (bench) {
        setResult(bench);
        if (!bench.ok) {
          toast.error(bench.error || "测速失败");
        }
      } else if (!res.ok || !data.ok) {
        toast.error(data.error || `测速失败 (HTTP ${res.status})`);
      }
    } catch (err) {
      toast.error(`测速请求异常: ${String(err)}`);
    } finally {
      setRunning(false);
    }
  };

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <div className="flex max-h-[88vh] w-full max-w-2xl flex-col rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl">
        <div className="flex shrink-0 items-center justify-between gap-2">
          <div>
            <h3 className="text-sm font-semibold text-zinc-100">在线推理测速 · {service.name}</h3>
            <p className="mt-0.5 font-mono text-[13px] text-zinc-400">{service.endpoint}</p>
          </div>
          <button
            type="button"
            onClick={onClose}
            className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        <div className="mt-4 min-h-0 flex-1 space-y-3 overflow-y-auto pr-0.5">
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
            <div className="sm:col-span-2">
              <label className="mb-1 block text-xs text-zinc-400">模型 ID</label>
              {service.models && service.models.length > 0 ? (
                <CustomSelect
                  value={model}
                  onChange={setModel}
                  mono
                  className="w-full"
                  ariaLabel="选择模型"
                  options={service.models.map((m) => ({
                    value: m.id,
                    label: m.id,
                  }))}
                />
              ) : (
                <input
                  type="text"
                  value={model}
                  onChange={(e) => setModel(e.target.value)}
                  placeholder="输入模型名，例如 qwen4"
                  className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
                />
              )}
            </div>
            <div>
              <label className="mb-1 block text-xs text-zinc-400">Max Tokens</label>
              <input
                type="number"
                min={8}
                max={2048}
                value={maxTokens}
                onChange={(e) => setMaxTokens(Math.max(8, Math.min(2048, Number(e.target.value) || 64)))}
                className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
              />
            </div>
          </div>

          <div>
            <label className="mb-1 block text-xs text-zinc-400">测试 Prompt</label>
            <textarea
              rows={2}
              value={prompt}
              onChange={(e) => setPrompt(e.target.value)}
              className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 text-xs text-zinc-100 outline-none focus:border-sky-500/50"
            />
          </div>

          {result && (
            <div
              className={clsx(
                "rounded-xl border p-3.5",
                result.ok
                  ? "border-emerald-500/30 bg-emerald-500/5"
                  : "border-rose-500/30 bg-rose-500/10"
              )}
            >
              {result.ok ? (
                <>
                  <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
                    <div>
                      <div className="text-xs text-zinc-400">首字延迟 (TTFT)</div>
                      <div className="mt-0.5 text-base font-semibold text-sky-300 tabular-nums">
                        {result.ttft_ms.toFixed(0)} ms
                      </div>
                    </div>
                    <div>
                      <div className="text-xs text-zinc-400">生成速度</div>
                      <div className="mt-0.5 text-base font-semibold text-emerald-300 tabular-nums">
                        {result.toks_per_sec.toFixed(1)} tok/s
                      </div>
                    </div>
                    <div>
                      <div className="text-xs text-zinc-400">总耗时</div>
                      <div className="mt-0.5 text-base font-semibold text-zinc-100 tabular-nums">
                        {result.total_ms.toFixed(0)} ms
                      </div>
                    </div>
                    <div>
                      <div className="text-xs text-zinc-400">输出 Tokens</div>
                      <div className="mt-0.5 text-base font-semibold text-zinc-100 tabular-nums">
                        {result.completion_tokens}
                      </div>
                    </div>
                  </div>
                  {result.output_preview && (
                    <div className="mt-3">
                      <div className="mb-1 flex items-center justify-between text-[13px] text-zinc-400">
                        <span>模型输出</span>
                        <button
                          type="button"
                          onClick={() => {
                            void navigator.clipboard.writeText(result.output_preview || "");
                            toast.success("已复制模型输出");
                          }}
                          className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-xs text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
                        >
                          <Copy className="h-3 w-3" />
                          复制
                        </button>
                      </div>
                      <div className="max-h-72 overflow-y-auto whitespace-pre-wrap break-words rounded-lg border border-zinc-800 bg-zinc-950/90 p-3 font-mono text-xs leading-relaxed text-zinc-200">
                        {result.output_preview}
                      </div>
                    </div>
                  )}
                </>
              ) : (
                <div className="max-h-48 overflow-y-auto whitespace-pre-wrap break-words text-xs text-rose-300">
                  测速失败：{result.error}
                </div>
              )}
            </div>
          )}
        </div>

        <div className="mt-4 flex shrink-0 justify-end gap-2">
          <button
            type="button"
            onClick={onClose}
            className="rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800"
          >
            关闭
          </button>
          <button
            type="button"
            disabled={running}
            onClick={() => void runTest()}
            className="inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-50"
          >
            {running ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <Play className="h-3.5 w-3.5" />}
            {running ? "流式测速中..." : "开始测速"}
          </button>
        </div>
      </div>
    </div>
  );
}

export function LogsModal({
  service,
  defaultNodeId,
  onClose,
}: {
  service: AIServiceRecord;
  defaultNodeId?: string;
  onClose: () => void;
}) {
  const targetNodeId = service.node_id || defaultNodeId || "";
  const target =
    service.source === "docker"
      ? service.container_name || service.container_id || ""
      : service.systemd_unit || "";
  const [lines, setLines] = useState(150);
  const [filter, setFilter] = useState("");
  const [loading, setLoading] = useState(true);
  const [logsText, setLogsText] = useState("");
  const [error, setError] = useState("");

  const fetchLogs = useCallback(async () => {
    if (!targetNodeId || !target) return;
    setLoading(true);
    setError("");
    try {
      const res = await fetch(`/api/v1/nodes/${encodeURIComponent(targetNodeId)}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          action: "ai_service_logs",
          params: { source: service.source, target, lines },
        }),
      });
      const data = await res.json();
      if (!res.ok || !data.ok) {
        setError(data.error || `获取日志失败 (HTTP ${res.status})`);
      } else {
        setLogsText(String(data?.data?.logs || ""));
      }
    } catch (err) {
      setError(String(err));
    } finally {
      setLoading(false);
    }
  }, [targetNodeId, service.source, target, lines]);

  useEffect(() => {
    void fetchLogs();
  }, [fetchLogs]);

  const displayedLogs = useMemo(() => {
    if (!filter.trim()) return logsText;
    const q = filter.trim().toLowerCase();
    return logsText
      .split("\n")
      .filter((line) => line.toLowerCase().includes(q))
      .join("\n");
  }, [logsText, filter]);

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <div className="flex h-[80vh] max-h-[85vh] w-full max-w-4xl flex-col rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl">
        <div className="flex shrink-0 flex-wrap items-center justify-between gap-2">
          <div>
            <h3 className="text-sm font-semibold text-zinc-100">实时服务日志 · {service.name}</h3>
            <p className="mt-0.5 font-mono text-[13px] text-zinc-400">
              {service.hostname || targetNodeId} · {service.source}: {target}
            </p>
          </div>
          <div className="flex items-center gap-2">
            <CustomSelect
              value={String(lines)}
              onChange={(v) => setLines(Number(v))}
              className="min-w-[108px]"
              ariaLabel="日志行数"
              options={[
                { value: "80", label: "最近 80 行" },
                { value: "150", label: "最近 150 行" },
                { value: "300", label: "最近 300 行" },
              ]}
            />
            <input
              type="text"
              value={filter}
              onChange={(e) => setFilter(e.target.value)}
              placeholder="过滤关键词..."
              className="w-40 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1 text-xs text-zinc-200 placeholder-zinc-500 outline-none focus:border-sky-500/50"
            />
            <button
              type="button"
              onClick={() => void fetchLogs()}
              className="rounded-lg border border-zinc-800 bg-zinc-900 p-1.5 text-zinc-300 hover:bg-zinc-800"
              title="刷新日志"
            >
              <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
            </button>
            <button
              type="button"
              onClick={() => {
                void navigator.clipboard.writeText(displayedLogs);
                toast.success("已复制日志内容");
              }}
              className="rounded-lg border border-zinc-800 bg-zinc-900 p-1.5 text-zinc-300 hover:bg-zinc-800"
              title="复制日志"
            >
              <Copy className="h-3.5 w-3.5" />
            </button>
            <button
              type="button"
              onClick={onClose}
              className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
            >
              <X className="h-4 w-4" />
            </button>
          </div>
        </div>

        <div className="mt-3 min-h-0 flex-1 overflow-auto rounded-xl border border-zinc-800 bg-zinc-950 p-3 font-mono text-[13px] leading-relaxed text-zinc-300">
          {loading ? (
            <div className="flex h-full items-center justify-center gap-2 text-zinc-500">
              <Loader2 className="h-4 w-4 animate-spin" />
              <span>正在拉取日志...</span>
            </div>
          ) : error ? (
            <div className="text-rose-400">{error}</div>
          ) : (
            <pre className="whitespace-pre-wrap break-all">{displayedLogs || "(日志为空)"}</pre>
          )}
        </div>
      </div>
    </div>
  );
}

export function OllamaModelsModal({
  service,
  defaultNodeId,
  onClose,
  onChanged,
}: {
  service: AIServiceRecord;
  defaultNodeId?: string;
  onClose: () => void;
  onChanged: () => void;
}) {
  const targetNodeId = service.node_id || defaultNodeId || "";
  const [pullModel, setPullModel] = useState("");
  const [busyKey, setBusyKey] = useState<string | null>(null);

  const runAction = async (action: "load" | "unload" | "pull" | "delete", model: string) => {
    if (!targetNodeId || !service.endpoint || !model.trim()) return;
    setBusyKey(`${action}:${model}`);
    try {
      const res = await fetch(`/api/v1/nodes/${encodeURIComponent(targetNodeId)}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          action: "ai_ollama_action",
          params: { endpoint: service.endpoint, action, model: model.trim() },
        }),
      });
      const data = await res.json();
      if (!res.ok || !data.ok) {
        toast.error(data.error || `Ollama 操作失败 (HTTP ${res.status})`);
        return;
      }
      toast.success(data.output || "操作成功");
      if (action === "pull") setPullModel("");
      onChanged();
    } catch (err) {
      toast.error(`请求异常: ${String(err)}`);
    } finally {
      setBusyKey(null);
    }
  };

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <div className="flex max-h-[88vh] w-full max-w-2xl flex-col rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl">
        <div className="flex items-center justify-between gap-2">
          <div>
            <h3 className="text-sm font-semibold text-zinc-100">Ollama 模型管理 · {service.name}</h3>
            <p className="mt-0.5 font-mono text-[13px] text-zinc-400">{service.endpoint}</p>
          </div>
          <button
            type="button"
            onClick={onClose}
            className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        {/* Pull new model */}
        <div className="mt-4 flex gap-2">
          <input
            type="text"
            value={pullModel}
            onChange={(e) => setPullModel(e.target.value)}
            placeholder="拉取新模型，例如 qwen2.5:14b 或 llama3.2:latest"
            className="flex-1 rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-1.5 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-emerald-500/50"
          />
          <button
            type="button"
            disabled={!pullModel.trim() || busyKey !== null}
            onClick={() => void runAction("pull", pullModel)}
            className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-emerald-500 disabled:opacity-50"
          >
            {busyKey?.startsWith("pull:") ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
            ) : (
              <Download className="h-3.5 w-3.5" />
            )}
            拉取模型
          </button>
        </div>

        {/* Model list */}
        <div className="mt-4 max-h-[360px] space-y-2 overflow-y-auto">
          {service.models && service.models.length > 0 ? (
            service.models.map((m) => (
              <div
                key={m.id}
                className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-zinc-800 bg-zinc-950/70 px-3 py-2"
              >
                <div className="min-w-0">
                  <div className="flex items-center gap-2">
                    <span
                      className={clsx(
                        "h-2 w-2 rounded-full",
                        m.loaded ? "bg-emerald-400" : "bg-zinc-600"
                      )}
                    />
                    <span className="truncate font-mono text-xs font-medium text-zinc-100">{m.id}</span>
                    {m.quantization && (
                      <span className="rounded bg-zinc-800 px-1.5 py-0.5 text-xs text-amber-300">
                        {m.quantization}
                      </span>
                    )}
                  </div>
                  <div className="mt-0.5 flex gap-3 text-[13px] tabular-nums text-zinc-400">
                    <span>体积 {formatBytesCompact(m.size_bytes)}</span>
                    {m.loaded && m.vram_bytes ? (
                      <span className="text-indigo-300">显存 {formatBytesCompact(m.vram_bytes)}</span>
                    ) : null}
                    <span>{m.loaded ? "已加载" : "未加载"}</span>
                  </div>
                </div>
                <div className="flex items-center gap-1.5">
                  {m.loaded ? (
                    <button
                      type="button"
                      disabled={busyKey !== null}
                      onClick={() => void runAction("unload", m.id)}
                      className="rounded-md border border-amber-500/35 bg-amber-500/10 px-2.5 py-1 text-[13px] text-amber-300 hover:bg-amber-500/20 disabled:opacity-50"
                    >
                      卸载显存
                    </button>
                  ) : (
                    <button
                      type="button"
                      disabled={busyKey !== null}
                      onClick={() => void runAction("load", m.id)}
                      className="rounded-md border border-sky-500/35 bg-sky-500/10 px-2.5 py-1 text-[13px] text-sky-300 hover:bg-sky-500/20 disabled:opacity-50"
                    >
                      预热加载
                    </button>
                  )}
                  <button
                    type="button"
                    disabled={busyKey !== null}
                    onClick={() => void runAction("delete", m.id)}
                    className="rounded-md border border-zinc-800 bg-zinc-900 p-1 text-zinc-400 hover:border-rose-500/40 hover:text-rose-300 disabled:opacity-50"
                    title="删除模型"
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </button>
                </div>
              </div>
            ))
          ) : (
            <div className="py-8 text-center text-xs text-zinc-500">当前 Ollama 实例尚未安装任何模型</div>
          )}
        </div>
      </div>
    </div>
  );
}

export function AddEndpointModal({
  nodes,
  lockedNodeId,
  onClose,
  onSaved,
}: {
  nodes: NodeRecord[];
  lockedNodeId?: string;
  onClose: () => void;
  onSaved: () => void;
}) {
  const onlineNodes = useMemo(
    () => [...nodes].sort((a, b) => (a.status === "online" ? -1 : 1) - (b.status === "online" ? -1 : 1)),
    [nodes]
  );
  const [selectedNode, setSelectedNode] = useState(lockedNodeId || onlineNodes[0]?.id || "");
  const [name, setName] = useState("");
  const [engine, setEngine] = useState("vllm");
  const [url, setUrl] = useState("http://127.0.0.1:8000");
  const [apiKey, setApiKey] = useState("");
  const [saving, setSaving] = useState(false);

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!selectedNode || !name.trim() || !url.trim()) {
      toast.error("请完整填写节点、服务名称与地址");
      return;
    }
    setSaving(true);
    try {
      const res = await fetch("/api/v1/ai/endpoints", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          node_id: selectedNode,
          name: name.trim(),
          engine,
          url: url.trim(),
          api_key: apiKey.trim(),
        }),
      });
      const data = await res.json();
      if (!res.ok) {
        toast.error(data.error || `保存失败 (HTTP ${res.status})`);
        return;
      }
      toast.success("已添加自定义 AI 端点并完成首次探测");
      onSaved();
    } catch (err) {
      toast.error(`请求异常: ${String(err)}`);
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
      <form
        onSubmit={(e) => void handleSubmit(e)}
        className="max-h-[90vh] w-full max-w-md overflow-y-auto rounded-2xl border border-zinc-800 bg-[#141418] p-5 shadow-2xl"
      >
        <div className="flex items-center justify-between">
          <h3 className="text-sm font-semibold text-zinc-100">添加自定义 AI 端点</h3>
          <button
            type="button"
            onClick={onClose}
            className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
          >
            <X className="h-4 w-4" />
          </button>
        </div>
        <p className="mt-1 text-xs text-zinc-400">
          由所选节点的 Agent 发起内网健康检查、模型列表拉取、Prometheus 指标抓取与流式测速
        </p>

        <div className="mt-4 space-y-3">
          {!lockedNodeId && (
            <div>
              <label className="mb-1 block text-xs text-zinc-400">探测代理节点</label>
              <CustomSelect
                value={selectedNode}
                onChange={setSelectedNode}
                className="w-full"
                ariaLabel="选择探测代理节点"
                options={onlineNodes.map((n) => ({
                  value: n.id,
                  label: n.host.hostname || n.id,
                  sublabel: n.status === "online" ? "在线" : "离线",
                }))}
              />
            </div>
          )}

          <div className="grid grid-cols-2 gap-2.5">
            <div>
              <label className="mb-1 block text-xs text-zinc-400">服务名称</label>
              <input
                type="text"
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="例如 Qwen3-72B 生产池"
                className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 outline-none focus:border-sky-500/50"
              />
            </div>
            <div>
              <label className="mb-1 block text-xs text-zinc-400">引擎类型</label>
              <CustomSelect
                value={engine}
                onChange={setEngine}
                className="w-full"
                ariaLabel="选择引擎类型"
                options={[
                  { value: "vllm", label: "vLLM" },
                  { value: "vllm-pjh", label: "vLLM-PJH (vllm-ascend-deploy)" },
                  { value: "sglang", label: "SGLang" },
                  { value: "ollama", label: "Ollama" },
                  { value: "llama.cpp", label: "llama.cpp" },
                  { value: "openai", label: "OpenAI 兼容" },
                  { value: "comfyui", label: "ComfyUI" },
                  { value: "triton", label: "Triton" },
                  { value: "custom", label: "自定义" },
                ]}
              />
            </div>
          </div>

          <div>
            <label className="mb-1 block text-xs text-zinc-400">端点 URL</label>
            <input
              type="text"
              value={url}
              onChange={(e) => setUrl(e.target.value)}
              placeholder="http://127.0.0.1:8000"
              className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
            />
          </div>

          <div>
            <label className="mb-1 block text-xs text-zinc-400">Bearer API Key（可选，加密仅存 Master）</label>
            <input
              type="password"
              value={apiKey}
              onChange={(e) => setApiKey(e.target.value)}
              placeholder="留空表示无需鉴权"
              className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-sky-500/50"
            />
          </div>
        </div>

        <div className="mt-5 flex justify-end gap-2">
          <button
            type="button"
            onClick={onClose}
            className="rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs text-zinc-300 hover:bg-zinc-800"
          >
            取消
          </button>
          <button
            type="submit"
            disabled={saving}
            className="inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-50"
          >
            {saving && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
            保存并探测
          </button>
        </div>
      </form>
    </div>
  );
}
