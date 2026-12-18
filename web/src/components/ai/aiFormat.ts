// ===========================================================================
// AI 监控视图共享的格式化器与元数据（自 AIServicesView 拆出，逐字保留原实现）。
// ===========================================================================

export const ENGINE_META: Record<string, { label: string; badge: string }> = {
  vllm: { label: "vLLM", badge: "border-sky-500/35 bg-sky-500/15 text-sky-300" },
  "vllm-pjh": { label: "vLLM-PJH", badge: "border-cyan-500/35 bg-cyan-500/15 text-cyan-300" },
  sglang: { label: "SGLang", badge: "border-indigo-500/35 bg-indigo-500/15 text-indigo-300" },
  ollama: { label: "Ollama", badge: "border-emerald-500/35 bg-emerald-500/15 text-emerald-300" },
  "llama.cpp": { label: "llama.cpp", badge: "border-amber-500/35 bg-amber-500/15 text-amber-300" },
  xinference: { label: "Xinference", badge: "border-cyan-500/35 bg-cyan-500/15 text-cyan-300" },
  comfyui: { label: "ComfyUI", badge: "border-fuchsia-500/35 bg-fuchsia-500/15 text-fuchsia-300" },
  triton: { label: "Triton", badge: "border-teal-500/35 bg-teal-500/15 text-teal-300" },
  router: { label: "PD Router", badge: "border-violet-500/35 bg-violet-500/15 text-violet-300" },
  training: { label: "训练任务", badge: "border-orange-500/35 bg-orange-500/15 text-orange-300" },
  openai: { label: "OpenAI API", badge: "border-sky-500/35 bg-sky-500/15 text-sky-300" },
  custom: { label: "自定义", badge: "border-zinc-700 bg-zinc-800 text-zinc-300" },
};

export const ROLE_META: Record<string, { label: string; cls: string }> = {
  prefill: { label: "Prefill", cls: "border-cyan-500/30 bg-cyan-500/10 text-cyan-300" },
  decode: { label: "Decode", cls: "border-violet-500/30 bg-violet-500/10 text-violet-300" },
  router: { label: "Router", cls: "border-blue-500/30 bg-blue-500/10 text-blue-300" },
  training: { label: "训练", cls: "border-orange-500/30 bg-orange-500/10 text-orange-300" },
  inference: { label: "推理", cls: "border-emerald-500/30 bg-emerald-500/10 text-emerald-300" },
};

export function formatGiBFromMB(mb?: number): string {
  if (!mb || mb <= 0) return "0 GiB";
  if (mb < 1024) return `${Math.round(mb)} MiB`;
  return `${(mb / 1024).toFixed(1)} GiB`;
}

export function formatBytesCompact(bytes?: number): string {
  if (!bytes || bytes <= 0) return "-";
  const gib = bytes / (1024 * 1024 * 1024);
  if (gib >= 1) return `${gib.toFixed(1)} GiB`;
  const mib = bytes / (1024 * 1024);
  return `${mib.toFixed(0)} MiB`;
}

export function formatCtxLen(n?: number): string {
  if (!n || n <= 0) return "";
  if (n >= 1024) {
    const k = n / 1024;
    return Number.isInteger(k) ? `${k}K` : `${Math.round(n / 1000)}K`;
  }
  return String(n);
}

export function formatUptime(sec?: number): string {
  if (!sec || sec <= 0) return "-";
  const d = Math.floor(sec / 86400);
  const h = Math.floor((sec % 86400) / 3600);
  const m = Math.floor((sec % 3600) / 60);
  if (d > 0) return `${d}d ${h}h`;
  if (h > 0) return `${h}h ${m}m`;
  return `${Math.max(1, m)}m`;
}

export function formatCompactCount(n?: number): string {
  if (!n || n <= 0) return "0";
  if (n >= 1e9) return `${(n / 1e9).toFixed(1)}B`;
  if (n >= 1e6) return `${(n / 1e6).toFixed(1)}M`;
  if (n >= 1e3) return `${(n / 1e3).toFixed(1)}K`;
  return String(Math.round(n));
}

export function formatGPUChips(vendor?: string, indices?: number[]): string {
  if (!indices || indices.length === 0) return "";
  const prefix = vendor === "huawei" ? "NPU" : "GPU";
  const sorted = [...indices].sort((a, b) => a - b);
  if (sorted.length >= 3 && sorted[sorted.length - 1] - sorted[0] === sorted.length - 1) {
    return `${prefix} ${sorted[0]}-${sorted[sorted.length - 1]} (${sorted.length}卡)`;
  }
  return `${prefix} ${sorted.join(",")}`;
}

export function statusPill(status: string): { label: string; dot: string; cls: string } {
  switch (status) {
    case "healthy":
      return {
        label: "健康",
        dot: "bg-emerald-400",
        cls: "border-emerald-500/30 bg-emerald-500/10 text-emerald-300",
      };
    case "running":
      return {
        label: "运行中",
        dot: "bg-sky-400",
        cls: "border-sky-500/30 bg-sky-500/10 text-sky-300",
      };
    case "degraded":
      return {
        label: "降级",
        dot: "bg-amber-400",
        cls: "border-amber-500/30 bg-amber-500/10 text-amber-300",
      };
    case "error":
      return {
        label: "异常",
        dot: "bg-rose-400",
        cls: "border-rose-500/30 bg-rose-500/10 text-rose-300",
      };
    default:
      return {
        label: status || "未知",
        dot: "bg-zinc-400",
        cls: "border-zinc-700 bg-zinc-800 text-zinc-300",
      };
  }
}