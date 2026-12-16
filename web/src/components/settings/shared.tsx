import type { BroadcastNodeOutcome, ProbeIntervalsConfig, RetentionConfig } from "../../types/backplane";
import { CheckCircle2, XCircle } from "lucide-react";

export const DEFAULT_INTERVALS: ProbeIntervalsConfig = {
  heartbeat_interval_sec: 5,
  heartbeat_timeout_sec: 15,
  topology_interval_sec: 30,
  ai_poll_interval_sec: 15,
  alert_eval_interval_sec: 10,
  web_overview_cache_ttl_sec: 10,
  perf_cache_ttl_sec: 60,
};

export const DEFAULT_RETENTION: RetentionConfig = {
  metrics_hours: 168,
  sensor_hours: 24,
  kernel_lines: 100000,
  audit_max_rows: 2000,
  alert_max_rows: 1000,
};

export const BTN_SECONDARY =
  "bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-1.5 text-xs text-zinc-300 hover:border-zinc-700 hover:bg-zinc-900 hover:text-zinc-100 disabled:opacity-45";

export const BTN_PRIMARY =
  "bp-btn inline-flex items-center gap-1.5 rounded-lg bg-sky-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-45";

export const INPUT_CLASS =
  "w-full rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 outline-none focus:border-zinc-600 disabled:opacity-50";

export function IntervalField({
  label,
  hint,
  value,
  min,
  max,
  onChange,
}: {
  label: string;
  hint?: string;
  value: number;
  min: number;
  max: number;
  onChange: (val: number) => void;
}) {
  return (
    <div>
      <label className="mb-1 block text-xs font-medium text-zinc-200">{label}</label>
      <input
        type="number"
        min={min}
        max={max}
        value={value}
        onChange={(e) => onChange(Number(e.target.value) || 0)}
        className={INPUT_CLASS}
      />
      {hint && <p className="mt-1 text-xs leading-snug text-zinc-500">{hint}</p>}
    </div>
  );
}

export function OutcomeList({ title, outcomes }: { title: string; outcomes: BroadcastNodeOutcome[] }) {
  return (
    <div className="rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-4 space-y-2">
      <div className="text-xs font-semibold text-zinc-200">{title}</div>
      {outcomes.length === 0 ? (
        <div className="text-[13px] text-zinc-500">当前无在线节点。</div>
      ) : (
        <div className="grid grid-cols-1 gap-2 sm:grid-cols-2 lg:grid-cols-3">
          {outcomes.map((o) => (
            <div
              key={o.node_id}
              className="flex items-start gap-2 rounded-lg border border-zinc-800 bg-zinc-950/70 px-2.5 py-2 text-[13px]"
            >
              {o.ok ? (
                <CheckCircle2 className="mt-0.5 h-3.5 w-3.5 shrink-0 text-emerald-400" />
              ) : (
                <XCircle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-rose-400" />
              )}
              <div className="min-w-0">
                <div className="truncate font-mono font-medium text-zinc-200">{o.hostname || o.node_id}</div>
                <div className="truncate text-xs text-zinc-400">{o.ok ? o.message || "成功" : o.error}</div>
              </div>
            </div>
          ))}
        </div>
      )}
    </div>
  );
}