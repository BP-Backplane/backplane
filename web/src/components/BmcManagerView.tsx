import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import clsx from "clsx";
import {
  Activity,
  AlertTriangle,
  ExternalLink,
  Fan,
  KeyRound,
  Lightbulb,
  Plus,
  Power,
  RefreshCw,
  RotateCw,
  Save,
  Search,
  Server,
  ShieldAlert,
  ShieldCheck,
  Thermometer,
  X,
  Zap,
} from "lucide-react";
import { toast } from "sonner";
import type { BmcBatchProbeItem, BmcErrorKind, BmcPowerOperation } from "../types/backplane";
import {
  BMC_BATCH_PROBE_MAX_IPS,
  BMC_ERROR_KIND_META,
  buildProbeResultMap,
  chunkIps,
  failedBatchItems,
  formatElapsedMs,
  isDangerousPowerOperation,
  loadLastPowerOp,
  normalizeErrorKind,
  requestBmcPower,
  saveLastPowerOp,
} from "../utils/bmcProbe";
import { usePolling } from "../utils/usePolling";
import { BmcPowerOperationProgress } from "./BmcPowerOperationProgress";

interface SensorMetric {
  name: string;
  value: number;
  unit: string;
}

interface RedfishTelemetry {
  target_ip: string;
  manufacturer?: string;
  model?: string;
  serial_number?: string;
  bios_version?: string;
  power_state?: string;
  health?: string;
  cpu_count?: number;
  memory_gib?: number;
  power_watts?: number;
  temperatures?: SensorMetric[];
  fans?: SensorMetric[];
  collected_at_unix?: number;
}

interface BmcDeviceRecord {
  ip: string;
  mac?: string;
  vendor?: string;
  managed_node_id?: string;
  managed_hostname?: string;
  managed_host_ip?: string;
  open_ports?: number[];
  seen_by?: string[];
  redfish?: RedfishTelemetry;
  auth_source?: "custom" | "default" | "none" | string;
  auth_username?: string;
  has_password?: boolean;
  last_error?: string;
  last_probed_at?: number;
  /** 最近一次探测耗时（后端回填；缺省则展示本地批量探测耗时） */
  last_elapsed_ms?: number;
}

interface DefaultAuthStatus {
  configured: boolean;
  username: string;
  has_password: boolean;
}

export function BmcManagerView() {
  // 双向跳转上下文：App.tsx 只识别 pathname="/bmc"，忽略多余 query（冻结不改）；
  // 本视图自行读 node/ip：ip 自动定位高亮对应记录，node 存在时渲染返回节点链接。
  const urlQuery = useMemo(() => new URLSearchParams(window.location.search), []);
  const ctxNodeId = urlQuery.get("node")?.trim() || "";
  const ctxIp = urlQuery.get("ip")?.trim() || "";

  const [bmcs, setBmcs] = useState<BmcDeviceRecord[]>([]);
  const [loading, setLoading] = useState(false);
  const [search, setSearch] = useState("");
  const [defaultAuth, setDefaultAuth] = useState<DefaultAuthStatus>({
    configured: false,
    username: "",
    has_password: false,
  });
  const [defaultUser, setDefaultUser] = useState("");
  const [defaultPass, setDefaultPass] = useState("");
  const [savingDefaultCreds, setSavingDefaultCreds] = useState(false);
  const [manualIP, setManualIP] = useState("");
  const [probingIP, setProbingIP] = useState<string | null>(null);
  const [batchProgress, setBatchProgress] = useState<{ done: number; total: number } | null>(null);
  const [inspected, setInspected] = useState<BmcDeviceRecord | null>(null);
  const [hostUser, setHostUser] = useState("");
  const [hostPass, setHostPass] = useState("");
  const [savingHostCreds, setSavingHostCreds] = useState(false);
  const [rowErrorByIP, setRowErrorByIP] = useState<Record<string, string>>({});
  /** 危险操作开关：默认关闭（电源控制区只读），显式打开后才解锁下发按钮 */
  const [dangerEnabled, setDangerEnabled] = useState(false);
  /** 正在下发中的电源操作（IP+operation 锁，避免重复点击） */
  const [powerBusy, setPowerBusy] = useState<string | null>(null);
  /** 最近一次成功派发的电源操作追踪（ip + operation_id），驱动验证实时追踪器 */
  const [powerOp, setPowerOp] = useState<{ ip: string; operationId: string } | null>(null);
  /** 危险操作二次确认弹窗：需输入目标 BMC IP 文本一致后才可提交 */
  const [powerConfirm, setPowerConfirm] = useState<{ ip: string; operation: BmcPowerOperation } | null>(null);
  const [powerConfirmText, setPowerConfirmText] = useState("");
  /** 最近一次（批量/单 IP）探测的逐 IP 结果，驱动行内失败分类徽标与耗时展示 */
  const [probeResults, setProbeResults] = useState<Record<string, BmcBatchProbeItem>>({});
  const probeResultsRef = useRef<Record<string, BmcBatchProbeItem>>({});

  const applyProbeResults = useCallback((results: Record<string, BmcBatchProbeItem>) => {
    probeResultsRef.current = results;
    setProbeResults(results);
    setRowErrorByIP((prev) => {
      const next = { ...prev };
      for (const [ip, item] of Object.entries(results)) {
        if (item.ok) delete next[ip];
      }
      return next;
    });
  }, []);

  const fetchBMCs = useCallback(async (signal?: AbortSignal) => {
    setLoading(true);
    try {
      const res = await fetch("/api/v1/bmc", { signal });
      if (!res.ok) return;
      const data = await res.json();
      const list: BmcDeviceRecord[] = data.bmcs ?? [];
      if (data.default_auth) {
        setDefaultAuth(data.default_auth);
        setDefaultUser((prev) => prev || data.default_auth.username || "");
      }
      setBmcs(list);
      setInspected((prev) => (prev ? list.find((b) => b.ip === prev.ip) ?? prev : null));
    } catch {
      // ignore transient error（含组件卸载 / 依赖变化时的 AbortError）
    } finally {
      setLoading(false);
    }
  }, []);

  // 周期轮询：usePolling 管理 hidden 暂停 / 卸载与依赖变化时取消 in-flight 请求
  usePolling(fetchBMCs, { intervalMs: 20_000 });

  useEffect(() => {
    if (!inspected) return;
    setHostUser(inspected.auth_source === "custom" ? inspected.auth_username || "" : "");
    setHostPass("");
  }, [inspected?.ip]);

  // 切换到某 BMC 时恢复其保存的最近电源操作时间线（页面刷新 / Master 重启后仍可重开）。
  useEffect(() => {
    if (!inspected) return;
    const ip = inspected.ip;
    setPowerOp((prev) => {
      if (prev && prev.ip === ip) return prev;
      const saved = loadLastPowerOp(ip);
      return saved ? { ip, operationId: saved } : null;
    });
  }, [inspected?.ip]);

  const handleSaveDefaultCredentials = async () => {
    const u = defaultUser.trim();
    if (!u) {
      toast.error("请输入默认 Redfish 用户名");
      return;
    }
    if (!defaultPass && !defaultAuth.has_password) {
      toast.error("请输入默认 Redfish 密码");
      return;
    }
    setSavingDefaultCreds(true);
    try {
      const res = await fetch("/api/v1/bmc/credentials", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          scope: "default",
          username: u,
          password: defaultPass,
        }),
      });
      const json = await res.json();
      if (!res.ok) {
        toast.error(json.error || `保存默认凭证失败 (HTTP ${res.status})`);
        return;
      }
      setDefaultPass("");
      toast.success(`默认 BMC 凭证已持久化保存（用户名: ${u}）`);
      await fetchBMCs();
    } catch (err) {
      toast.error(`保存默认凭证失败: ${String(err)}`);
    } finally {
      setSavingDefaultCreds(false);
    }
  };

  const handleSaveHostCredentials = async (probeAfter = true) => {
    if (!inspected) return;
    const u = hostUser.trim();
    if (!u) {
      toast.error("请输入该 BMC 的独立用户名");
      return;
    }
    if (!hostPass && !(inspected.auth_source === "custom" && inspected.has_password)) {
      toast.error("请输入该 BMC 的独立密码");
      return;
    }
    setSavingHostCreds(true);
    try {
      const res = await fetch("/api/v1/bmc/credentials", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          scope: "host",
          target_ip: inspected.ip,
          username: u,
          password: hostPass,
        }),
      });
      const json = await res.json();
      if (!res.ok) {
        toast.error(json.error || `保存独立凭证失败 (HTTP ${res.status})`);
        return;
      }
      setHostPass("");
      toast.success(`已保存 ${inspected.ip} 的独立凭证 (${u})`);
      if (probeAfter) {
        await handleSingleProbe(inspected.ip);
      } else {
        await fetchBMCs();
      }
    } catch (err) {
      toast.error(`保存独立凭证失败: ${String(err)}`);
    } finally {
      setSavingHostCreds(false);
    }
  };

  const handleClearHostCredentials = async () => {
    if (!inspected) return;
    setSavingHostCreds(true);
    try {
      const res = await fetch("/api/v1/bmc/credentials", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          scope: "host",
          target_ip: inspected.ip,
          clear: true,
        }),
      });
      if (!res.ok) {
        toast.error(`清除独立凭证失败 (HTTP ${res.status})`);
        return;
      }
      setHostUser("");
      setHostPass("");
      toast.success(`已清除 ${inspected.ip} 的独立凭证，将回退使用默认凭证`);
      await fetchBMCs();
    } finally {
      setSavingHostCreds(false);
    }
  };

  const handleClearRowCredentials = async (ip: string) => {
    setSavingHostCreds(true);
    try {
      const res = await fetch("/api/v1/bmc/credentials", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ scope: "host", target_ip: ip, clear: true }),
      });
      if (!res.ok) {
        toast.error(`清除 ${ip} 独立凭证失败 (HTTP ${res.status})`);
        return;
      }
      toast.success(`已清除 ${ip} 的独立凭证，将回退使用默认凭证`);
      await fetchBMCs();
    } catch (err) {
      toast.error(`清除独立凭证失败: ${String(err)}`);
    } finally {
      setSavingHostCreds(false);
    }
  };

  /** 单 IP 巡检：统一走 POST /api/v1/bmc/probe-batch（后端自动解析已存 custom/default 凭据）。 */
  const probeSingleIP = async (ip: string): Promise<BmcBatchProbeItem | null> => {
    setProbingIP(ip);
    try {
      const resp = await fetch("/api/v1/bmc/probe-batch", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ ips: [ip] }),
      });
      const json = (await resp.json().catch(() => ({}))) as {
        results?: BmcBatchProbeItem[];
        error?: string;
      };
      if (!resp.ok) {
        const msg = json.error || `HTTP ${resp.status}`;
        setRowErrorByIP((prev) => ({ ...prev, [ip]: msg }));
        return null;
      }
      const item = json.results?.[0] ?? null;
      if (item && !item.ok) {
        setRowErrorByIP((prev) => ({ ...prev, [ip]: item.error || "探测失败" }));
      } else if (item) {
        setRowErrorByIP((prev) => {
          const next = { ...prev };
          delete next[ip];
          return next;
        });
      }
      if (item) {
        applyProbeResults({ ...probeResultsRef.current, [ip]: item });
      }
      return item;
    } catch (err) {
      setRowErrorByIP((prev) => ({ ...prev, [ip]: String(err) }));
      return null;
    } finally {
      setProbingIP(null);
    }
  };

  const handleSingleProbe = async (ip: string) => {
    const item = await probeSingleIP(ip);
    if (item?.ok) {
      toast.success(`BMC ${ip} Redfish 巡检完成（耗时 ${formatElapsedMs(item.elapsed_ms)}）`);
      await fetchBMCs();
    } else {
      await fetchBMCs();
      if (item) {
        const kind = normalizeErrorKind(item.error_kind);
        toast.error(
          `BMC ${ip} 采集失败 [${BMC_ERROR_KIND_META[kind].label}]：${BMC_ERROR_KIND_META[kind].hint}`
        );
      } else {
        toast.error(`BMC ${ip} 采集请求失败，请检查 Master 服务与网络`);
      }
    }
  };

  /** 「全部重新探测」：改用 /api/v1/bmc/probe-batch，IP 超过 64 时前端分批，展示真实逐批进度「已探测/总数」。 */
  const handleBatchProbe = async () => {
    const ips = bmcs.map((b) => b.ip);
    if (ips.length === 0) return;
    const batches = chunkIps(ips);
    setBatchProgress({ done: 0, total: ips.length });
    const collected: BmcBatchProbeItem[][] = [];
    let doneCount = 0;
    for (const batch of batches) {
      try {
        const resp = await fetch("/api/v1/bmc/probe-batch", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ ips: batch }),
        });
        const json = (await resp.json().catch(() => ({}))) as {
          results?: BmcBatchProbeItem[];
          error?: string;
        };
        if (!resp.ok) {
          throw new Error(json.error || `HTTP ${resp.status}`);
        }
        collected.push(json.results ?? failedBatchItems(batch, "批量探测无结果"));
      } catch (err) {
        collected.push(failedBatchItems(batch, err instanceof Error ? err.message : String(err)));
      }
      doneCount += batch.length;
      setBatchProgress({ done: doneCount, total: ips.length });
    }
    const resultMap = buildProbeResultMap(collected);
    applyProbeResults(resultMap);
    setBatchProgress(null);
    await fetchBMCs();
    const results = Object.values(resultMap);
    const okCount = results.filter((r) => r.ok).length;
    const authCount = results.filter((r) => !r.ok && normalizeErrorKind(r.error_kind) === "auth").length;
    if (okCount === results.length) {
      toast.success(`批量巡检完成：${okCount}/${results.length} 台采集成功`);
    } else if (authCount > 0) {
      toast.warning(
        `批量巡检完成：${okCount}/${results.length} 台成功，其中 ${authCount} 台认证失败（401/403），请检查凭据后再巡检`
      );
    } else {
      toast.error(`批量巡检完成：仅 ${okCount}/${results.length} 台成功，请按行内分类徽标排查失败原因`);
    }
  };

  const handleManualAdd = async () => {
    const ip = manualIP.trim();
    if (!ip) return;
    const item = await probeSingleIP(ip);
    if (item?.ok) {
      toast.success(`已通过 Redfish 纳管 BMC ${ip}`);
      setManualIP("");
      await fetchBMCs();
    } else {
      await fetchBMCs();
      if (item) {
        const kind = normalizeErrorKind(item.error_kind);
        toast.error(
          `无法纳管 ${ip} [${BMC_ERROR_KIND_META[kind].label}]：${BMC_ERROR_KIND_META[kind].hint}`
        );
      } else {
        toast.error(`纳管请求失败，请检查 Master 服务与网络`);
      }
    }
  };

  /**
   * 下发 BMC 电源指令（POST /api/v1/bmc/power）。
   * on 直接下发；off/cycle 由调用方先过二次确认弹窗后才进来，此处携带 confirm:true。
   * 成功后延迟刷新列表以拿回最新 power_state。
   */
  const dispatchPower = async (ip: string, operation: BmcPowerOperation) => {
    const busyKey = `${ip}:${operation}`;
    setPowerBusy(busyKey);
    try {
      const resp = await requestBmcPower(ip, operation, true);
      if (resp.operation_id) {
        setPowerOp({ ip, operationId: resp.operation_id });
        // 持久化 operation_id：页面刷新/Master 重启后可重新打开验证时间线。
        saveLastPowerOp(ip, resp.operation_id);
      }
      toast.success(resp.output || `BMC ${ip} 电源指令 ${operation} 已派发，正在验证电源状态...`);
      await fetchBMCs();
    } catch (err) {
      toast.error(`BMC ${ip} 电源指令下发失败: ${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setPowerBusy(null);
      setPowerConfirm(null);
      setPowerConfirmText("");
    }
  };

  /** 电源按钮入口：on 直接下发；off/cycle 打开二次确认弹窗。危险开关关闭时 UI 已禁用，这里再堆叠一层防御。 */
  const handlePowerClick = (ip: string, operation: BmcPowerOperation) => {
    if (!dangerEnabled) {
      toast.warning("请先打开「危险操作」开关后才能下发 BMC 电源指令");
      return;
    }
    if (isDangerousPowerOperation(operation)) {
      setPowerConfirmText("");
      setPowerConfirm({ ip, operation });
      return;
    }
    void dispatchPower(ip, operation);
  };

  /** 定位灯：走 /api/v1/nodes/{id}/command 已有机制下发 chassis_identify（与 NodeWorkspace runQuickCommand 同构）。 */
  const handleChassisIdentify = async (nodeId: string) => {
    setPowerBusy(`${nodeId}:identify`);
    try {
      const resp = await fetch(`/api/v1/nodes/${encodeURIComponent(nodeId)}/command`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ action: "chassis_identify", params: { seconds: 15 } }),
      });
      const data = await resp.json();
      if (!resp.ok || !data.ok) {
        toast.error(data.error || `定位灯指令失败 (HTTP ${resp.status})`);
        return;
      }
      toast.success(data.output || "已点亮服务器面板 UID 定位灯 15 秒");
    } catch (err) {
      toast.error(`定位灯指令异常: ${String(err)}`);
    } finally {
      setPowerBusy(null);
    }
  };

  const nodeWorkspaceHref = (b: BmcDeviceRecord) => {
    const params = new URLSearchParams(window.location.search);
    params.set("node", b.managed_node_id || "");
    params.delete("view");
    return `/?${params.toString()}`;
  };

  const filtered = useMemo(() => {
    const q = search.trim().toLowerCase();
    if (q) {
      return bmcs.filter(
        (b) =>
          b.ip.toLowerCase().includes(q) ||
          (b.vendor ?? "").toLowerCase().includes(q) ||
          (b.managed_hostname ?? "").toLowerCase().includes(q) ||
          (b.managed_host_ip ?? "").toLowerCase().includes(q) ||
          (b.mac ?? "").toLowerCase().includes(q) ||
          (b.redfish?.model ?? "").toLowerCase().includes(q) ||
          (b.redfish?.serial_number ?? "").toLowerCase().includes(q)
      );
    }
    // 无搜索词时若有上下文 ip，优先将其置顶并仅保留匹配项（自动定位/高亮）。
    if (ctxIp) {
      return bmcs.filter((b) => b.ip === ctxIp);
    }
    return bmcs;
  }, [bmcs, search, ctxIp]);

  const stats = useMemo(() => {
    const collected = bmcs.filter((b) => Boolean(b.redfish)).length;
    const powerOn = bmcs.filter((b) => b.redfish?.power_state?.toLowerCase() === "on").length;
    const okHealth = bmcs.filter((b) => b.redfish?.health?.toLowerCase() === "ok").length;
    const totalWatts = bmcs.reduce((sum, b) => sum + (b.redfish?.power_watts ?? 0), 0);
    return { collected, powerOn, okHealth, totalWatts };
  }, [bmcs]);

  return (
    <div className="space-y-5">
      {/* 上下文跳转条：从节点工作区带 ?node=&ip= 进入时提供返回链路，ip 已自动定位高亮 */}
      {(ctxNodeId || ctxIp) && (
        <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-blue-500/30 bg-blue-500/10 px-3.5 py-2.5 text-xs">
          <span className="text-blue-200">
            已定位 BMC
            {ctxIp && <span className="ml-1.5 font-mono font-semibold">{ctxIp}</span>}
            {!bmcs.some((b) => b.ip === ctxIp) && ctxIp && (
              <span className="ml-1.5 text-amber-300">（列表中暂未发现该 IP，可先在上方「纳管 IP」添加）</span>
            )}
          </span>
          {ctxNodeId && (
            <a
              href={`/?node=${encodeURIComponent(ctxNodeId)}`}
              className="bp-btn inline-flex items-center gap-1 rounded-lg border border-blue-500/40 bg-blue-500/15 px-2.5 py-1 text-blue-200 hover:bg-blue-500/25"
            >
              <Server className="h-3 w-3" />
              返回节点工作区
            </a>
          )}
        </div>
      )}

      {/* UniSystem-style KPI Header Strip */}
      <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
        <KpiCard
          icon={<ShieldAlert className="h-4 w-4 text-rose-400" />}
          label="带外 BMC 总数"
          value={`${bmcs.length}`}
          sub={`已采回 Redfish ${stats.collected} 台`}
        />
        <KpiCard
          icon={<Power className="h-4 w-4 text-emerald-400" />}
          label="电源与开机状态"
          value={`${stats.powerOn} On`}
          sub={stats.collected > 0 ? `${stats.collected - stats.powerOn} Off / 待确认` : "等待带外巡检"}
        />
        <KpiCard
          icon={<Zap className="h-4 w-4 text-amber-400" />}
          label="带外实测总功耗"
          value={stats.totalWatts > 0 ? `${Math.round(stats.totalWatts)} W` : "-"}
          sub="来自 Redfish Chassis/Power"
        />
        <KpiCard
          icon={<Activity className="h-4 w-4 text-sky-400" />}
          label="硬件健康度 (OK)"
          value={`${stats.okHealth} / ${bmcs.length}`}
          sub="支持 iBMC / ISBMC / iDRAC / iLO"
        />
      </div>

      {/* Credential Template + Batch Inspection + Manual IP Toolbar */}
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-zinc-800/90 bg-zinc-900/70 p-3.5">
        <div className="flex flex-wrap items-center gap-2">
          <div className="relative">
            <Search className="pointer-events-none absolute top-1/2 left-2.5 h-3.5 w-3.5 -translate-y-1/2 text-zinc-500" />
            <input
              type="text"
              placeholder="搜索 BMC IP / 厂商 / SN..."
              value={search}
              onChange={(e) => setSearch(e.target.value)}
              className="w-48 rounded-lg border border-zinc-800 bg-zinc-950 py-1.5 pr-2.5 pl-8 text-xs text-zinc-100 placeholder-zinc-500 focus:border-blue-500 focus:outline-none"
            />
          </div>

          <input
            type="text"
            placeholder="默认 Redfish 用户名"
            value={defaultUser}
            onChange={(e) => setDefaultUser(e.target.value)}
            className="w-32 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 placeholder-zinc-500 focus:border-blue-500 focus:outline-none"
          />
          <input
            type="password"
            placeholder={defaultAuth.has_password ? "密码已保存(留空沿用)" : "默认 Redfish 密码"}
            value={defaultPass}
            onChange={(e) => setDefaultPass(e.target.value)}
            className="w-40 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-100 placeholder-zinc-500 focus:border-blue-500 focus:outline-none"
          />
          <button
            type="button"
            disabled={savingDefaultCreds}
            onClick={handleSaveDefaultCredentials}
            className="bp-btn inline-flex items-center gap-1 rounded-lg border border-emerald-500/40 bg-emerald-500/15 px-2.5 py-1.5 text-xs font-medium text-emerald-200 hover:bg-emerald-500/25 disabled:opacity-50"
          >
            <Save className="h-3.5 w-3.5" />
            {savingDefaultCreds ? "保存中..." : "保存默认凭证"}
          </button>
          <span
            className={clsx(
              "inline-flex items-center gap-1 rounded-md border px-2 py-1 text-[13px]",
              defaultAuth.configured
                ? "border-emerald-500/30 bg-emerald-950/30 text-emerald-300"
                : "border-amber-500/40 bg-amber-500/10 text-amber-300"
            )}
            title={
              defaultAuth.configured
                ? undefined
                : "尚未保存默认 Redfish 凭据：在左侧输入只读用户名/密码后点「保存默认凭证」，所有未配置独立凭证的 BMC 将自动继承此默认凭据"
            }
          >
            <KeyRound className="h-3 w-3" />
            {defaultAuth.configured
              ? `已存默认: ${defaultAuth.username} / ••••••`
              : "默认凭据未配置：填写左侧用户名/密码并保存"}
          </span>
          {!defaultAuth.configured && bmcs.length > 0 && (
            <span className="text-[13px] text-amber-400/80">
              建议先配置默认凭据再批量巡检（已存独立凭证的 IP 不受影响）
            </span>
          )}
          <button
            type="button"
            disabled={batchProgress !== null || bmcs.length === 0}
            onClick={handleBatchProbe}
            className="bp-btn inline-flex items-center gap-1.5 rounded-lg bg-rose-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-rose-500 disabled:opacity-50"
            title={`通过 Master 批量 Redfish 探测（单批最多 ${BMC_BATCH_PROBE_MAX_IPS} 个 IP，超出自动分批）`}
          >
            <RefreshCw className={clsx("h-3.5 w-3.5", batchProgress !== null && "animate-spin")} />
            {batchProgress
              ? `已探测 ${batchProgress.done}/${batchProgress.total}`
              : "全部重新探测"}
          </button>
        </div>

        <div className="flex items-center gap-2">
          <input
            type="text"
            placeholder="手动添加 BMC IP..."
            value={manualIP}
            onChange={(e) => setManualIP(e.target.value)}
            className="w-40 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 placeholder-zinc-500 focus:border-blue-500 focus:outline-none"
          />
          <button
            type="button"
            disabled={!manualIP.trim() || probingIP !== null}
            onClick={handleManualAdd}
            className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-700 bg-zinc-900 px-2.5 py-1.5 text-xs text-zinc-200 hover:bg-zinc-800 disabled:opacity-40"
          >
            <Plus className="h-3.5 w-3.5" />
            纳管 IP
          </button>
          <button
            type="button"
            disabled={loading}
            onClick={() => void fetchBMCs()}
            className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-300 hover:border-zinc-700"
          >
            <RefreshCw className={clsx("h-3.5 w-3.5", loading && "animate-spin")} />
            刷新列表
          </button>
        </div>
      </div>

      {/* UniSystem-style Device Table */}
      <div className="overflow-x-auto rounded-xl border border-zinc-800/90 bg-zinc-900/60">
        <table className="w-full border-collapse text-left text-xs">
          <thead>
            <tr className="border-b border-zinc-800 bg-zinc-950/70 text-[13px] text-zinc-400">
              <th className="px-4 py-2.5 font-medium">健康</th>
              <th className="px-4 py-2.5 font-medium">BMC IP / MAC</th>
              <th className="px-4 py-2.5 font-medium">所属主机</th>
              <th className="px-4 py-2.5 font-medium">厂商</th>
              <th className="px-4 py-2.5 font-medium">连接凭证</th>
              <th className="px-4 py-2.5 font-medium">整机型号 / 序列号 (SN)</th>
              <th className="px-4 py-2.5 font-medium">电源 / 功耗</th>
              <th className="px-4 py-2.5 font-medium">CPU / 内存</th>
              <th className="px-4 py-2.5 font-medium">BIOS / 端口</th>
              <th className="px-4 py-2.5 text-right font-medium">操作</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-zinc-800/70">
            {filtered.length === 0 ? (
              <tr>
                <td colSpan={10} className="px-4 py-12 text-center text-zinc-500">
                  暂无匹配的 BMC 设备（可从全网 ARP 自动发现或上方手动添加 BMC IP）
                </td>
              </tr>
            ) : (
              filtered.map((b) => {
                const rf = b.redfish;
                const health = rf?.health?.toLowerCase();
                const isBusy = probingIP === b.ip;
                const probeItem = probeResults[b.ip];
                const rowErr = rowErrorByIP[b.ip] || b.last_error || "";
                const errorKind: BmcErrorKind | null =
                  probeItem && !probeItem.ok ? normalizeErrorKind(probeItem.error_kind) : null;
                const authLabel =
                  b.auth_source === "custom"
                    ? `独立: ${b.auth_username || "-"}`
                    : b.auth_source === "default"
                      ? `默认: ${b.auth_username || "-"}`
                      : "未配置";
                return (
                  <tr
                    key={b.ip}
                    onClick={() => setInspected(b)}
                    className={clsx(
                      "cursor-pointer transition-colors hover:bg-zinc-800/40",
                      ctxIp && b.ip === ctxIp && "bg-blue-500/10 ring-1 ring-blue-500/40 ring-inset"
                    )}
                  >
                    <td className="px-4 py-3">
                      <span
                        className={clsx(
                          "inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-xs font-medium",
                          health === "ok"
                            ? "border-emerald-500/40 bg-emerald-500/15 text-emerald-300"
                            : rf
                              ? "border-amber-500/40 bg-amber-500/15 text-amber-300"
                              : rowErr
                                ? "border-rose-500/40 bg-rose-500/15 text-rose-300"
                                : "border-zinc-700 bg-zinc-800/70 text-zinc-400"
                        )}
                      >
                        <span
                          className={clsx(
                            "h-1.5 w-1.5 rounded-full",
                            health === "ok"
                              ? "bg-emerald-400"
                              : rf
                                ? "bg-amber-400"
                                : rowErr
                                  ? "bg-rose-400"
                                  : "bg-zinc-500"
                          )}
                        />
                        {rf ? rf.health || "已采集" : rowErr ? "采集失败" : "待巡检"}
                      </span>
                      {errorKind && (
                        <div className="mt-1 inline-flex flex-col items-start gap-0.5">
                          <span
                            className={clsx(
                              "inline-flex items-center rounded border px-1.5 py-0.5 text-xs font-medium",
                              BMC_ERROR_KIND_META[errorKind].badge
                            )}
                            title={BMC_ERROR_KIND_META[errorKind].hint}
                          >
                            {BMC_ERROR_KIND_META[errorKind].label}
                            {probeItem && ` · ${formatElapsedMs(probeItem.elapsed_ms)}`}
                          </span>
                          {rowErr && (
                            <span className="max-w-[160px] truncate text-xs text-rose-400" title={rowErr}>
                              {rowErr}
                            </span>
                          )}
                        </div>
                      )}
                      {errorKind && probeItem?.ok === false && !rowErr && (
                        <div className="mt-1 max-w-[160px] truncate text-xs text-rose-400">
                          {probeItem.error || "探测失败"}
                        </div>
                      )}
                    </td>

                    <td className="px-4 py-3 font-mono">
                      <div className="font-semibold text-zinc-100">{b.ip}</div>
                      <div className="text-xs text-zinc-500">{b.mac || "-"}</div>
                    </td>

                    <td className="px-4 py-3" onClick={(e) => e.stopPropagation()}>
                      {b.managed_node_id ? (
                        <a
                          href={nodeWorkspaceHref(b)}
                          className="inline-flex flex-col rounded border border-blue-500/30 bg-blue-500/10 px-2 py-1 text-left transition-colors hover:border-blue-400/60 hover:bg-blue-500/20"
                        >
                          <span className="inline-flex items-center gap-1 font-medium text-blue-200">
                            <Server className="h-3 w-3 text-blue-400" />
                            {b.managed_hostname || b.managed_node_id}
                          </span>
                          {b.managed_host_ip && (
                            <span className="font-mono text-xs text-blue-300/80">{b.managed_host_ip}</span>
                          )}
                        </a>
                      ) : (
                        <span className="text-[13px] text-zinc-500">未绑定主机</span>
                      )}
                    </td>

                    <td className="px-4 py-3 text-zinc-300">
                      <div>{rf?.manufacturer || b.vendor || "-"}</div>
                      <div className="text-xs text-zinc-500">
                        {b.seen_by?.length ? `邻接: ${b.seen_by.join(",")}` : "手动"}
                      </div>
                    </td>

                    <td className="px-4 py-3">
                      <span
                        className={clsx(
                          "inline-flex items-center gap-1 rounded border px-1.5 py-0.5 font-mono text-xs",
                          b.auth_source === "custom"
                            ? "border-sky-500/40 bg-sky-500/15 text-sky-300"
                            : b.auth_source === "default"
                              ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-300"
                              : "border-zinc-700 bg-zinc-800/70 text-zinc-400"
                        )}
                      >
                        <KeyRound className="h-3 w-3" />
                        {authLabel}
                      </span>
                      {b.auth_source !== "none" && b.auth_source && (
                        <div className="mt-0.5 text-xs text-zinc-500">
                          {b.has_password ? "密码: ••••••" : "未存密码"}
                        </div>
                      )}
                      {b.auth_source === "custom" && (
                        <button
                          type="button"
                          disabled={savingHostCreds}
                          onClick={() => handleClearRowCredentials(b.ip)}
                          className="mt-1 block text-xs text-zinc-500 underline decoration-zinc-600 underline-offset-2 hover:text-rose-300 disabled:opacity-50"
                          title={`清除 ${b.ip} 的独立凭证（PUT /api/v1/bmc/credentials scope=host clear=true）`}
                        >
                          清除独立凭证
                        </button>
                      )}
                    </td>

                    <td className="px-4 py-3">
                      <div className="font-medium text-zinc-200">{rf?.model || "-"}</div>
                      <div className="font-mono text-xs text-zinc-500">{rf?.serial_number || "-"}</div>
                    </td>

                    <td className="px-4 py-3 tabular-nums">
                      {rf ? (
                        <div className="flex items-center gap-1.5">
                          <span
                            className={clsx(
                              "rounded px-1.5 py-0.5 text-xs font-medium",
                              rf.power_state?.toLowerCase() === "on"
                                ? "bg-emerald-500/15 text-emerald-300"
                                : "bg-zinc-800 text-zinc-400"
                            )}
                          >
                            {rf.power_state || "-"}
                          </span>
                          <span className="font-mono text-zinc-300">
                            {rf.power_watts ? `${rf.power_watts}W` : ""}
                          </span>
                        </div>
                      ) : (
                        <span className="text-zinc-500">-</span>
                      )}
                    </td>

                    <td className="px-4 py-3 font-mono text-zinc-300 tabular-nums">
                      {rf?.cpu_count || rf?.memory_gib
                        ? `${rf.cpu_count ?? "?"}C / ${rf.memory_gib ?? "?"} GiB`
                        : "-"}
                    </td>

                    <td className="px-4 py-3 font-mono text-[13px] text-zinc-400">
                      <div>{rf?.bios_version || "-"}</div>
                      <div className="text-xs text-zinc-500">
                        {b.open_ports?.length ? b.open_ports.join(",") : "-"}
                      </div>
                    </td>

                    <td className="px-4 py-3 text-right" onClick={(e) => e.stopPropagation()}>
                      <div className="inline-flex items-center gap-1.5">
                        <button
                          type="button"
                          disabled={isBusy || batchProgress !== null}
                          onClick={() => handleSingleProbe(b.ip)}
                          className="bp-btn rounded border border-zinc-700 bg-zinc-900 px-2 py-1 text-[13px] text-zinc-200 hover:border-rose-500/50 hover:text-rose-200 disabled:opacity-40"
                        >
                          {isBusy ? "采集中..." : "巡检"}
                        </button>
                        <a
                          href={`https://${b.ip}`}
                          target="_blank"
                          rel="noreferrer"
                          title="在新标签页打开原生 BMC Web 控制台"
                          className="bp-btn inline-flex items-center gap-1 rounded border border-zinc-800 bg-zinc-950 px-2 py-1 text-[13px] text-zinc-300 hover:border-zinc-600"
                        >
                          控制台
                          <ExternalLink className="h-3 w-3" />
                        </a>
                      </div>
                    </td>
                  </tr>
                );
              })
            )}
          </tbody>
        </table>
      </div>

      {/* BMC Hardware & Thermal Detail Modal */}
      {inspected && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4"
          onClick={() => setInspected(null)}
        >
          <div
            className="bp-modal max-h-[85vh] w-full max-w-2xl overflow-y-auto rounded-xl border border-zinc-800 bg-zinc-900 p-5 shadow-2xl"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="flex items-start justify-between border-b border-zinc-800 pb-3">
              <div>
                <div className="flex items-center gap-2">
                  <span className="rounded border border-rose-500/40 bg-rose-500/15 px-1.5 py-0.5 text-xs text-rose-300">
                    {inspected.redfish?.manufacturer || inspected.vendor || "BMC"}
                  </span>
                  <span className="font-mono text-xs text-zinc-400">{inspected.mac}</span>
                </div>
                <h3 className="mt-1 font-mono text-base font-semibold text-zinc-100">
                  {inspected.ip} {inspected.redfish?.model ? `· ${inspected.redfish.model}` : ""}
                </h3>
                {inspected.managed_node_id && (
                  <div className="mt-1 text-xs text-blue-300">
                    所属受控主机：
                    <a
                      href={nodeWorkspaceHref(inspected)}
                      className="font-mono underline decoration-blue-400/50 hover:text-blue-200"
                    >
                      {inspected.managed_hostname || inspected.managed_node_id}
                      {inspected.managed_host_ip ? ` (${inspected.managed_host_ip})` : ""}
                    </a>
                  </div>
                )}
              </div>
              <button
                type="button"
                onClick={() => setInspected(null)}
                className="bp-btn rounded p-1 text-zinc-400 hover:bg-zinc-800"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            {(rowErrorByIP[inspected.ip] || inspected.last_error) && (
              <div className="mt-3 rounded-lg border border-rose-500/30 bg-rose-950/20 px-3 py-2 text-xs text-rose-300">
                上次采集报错：{rowErrorByIP[inspected.ip] || inspected.last_error}
              </div>
            )}

            <div className="mt-3 rounded-lg border border-zinc-800 bg-zinc-950/70 p-3">
              <div className="flex flex-wrap items-center justify-between gap-2 text-xs">
                <div className="flex items-center gap-1.5 font-medium text-zinc-300">
                  <KeyRound className="h-3.5 w-3.5 text-emerald-400" />
                  连接凭证配置
                </div>
                <span className="font-mono text-[13px] text-zinc-400">
                  {inspected.auth_source === "custom"
                    ? `独立凭证 (${inspected.auth_username || "-"} / ${inspected.has_password ? "••••••" : "无密码"})`
                    : inspected.auth_source === "default"
                      ? `继承默认凭证 (${inspected.auth_username || "-"} / ${inspected.has_password ? "••••••" : "无密码"})`
                      : "未配置连接凭证"}
                </span>
              </div>
              <div className="mt-2.5 flex flex-wrap items-center gap-2">
                <input
                  type="text"
                  placeholder={inspected.auth_username ? `独立用户名 (默认: ${inspected.auth_username})` : "独立 Redfish 用户名"}
                  value={hostUser}
                  onChange={(e) => setHostUser(e.target.value)}
                  className="w-40 rounded border border-zinc-800 bg-zinc-900 px-2.5 py-1 text-xs text-zinc-100 placeholder-zinc-500 focus:border-blue-500 focus:outline-none"
                />
                <input
                  type="password"
                  placeholder={inspected.auth_source === "custom" && inspected.has_password ? "密码已存(留空沿用)" : "独立 Redfish 密码"}
                  value={hostPass}
                  onChange={(e) => setHostPass(e.target.value)}
                  className="w-44 rounded border border-zinc-800 bg-zinc-900 px-2.5 py-1 text-xs text-zinc-100 placeholder-zinc-500 focus:border-blue-500 focus:outline-none"
                />
                <button
                  type="button"
                  disabled={savingHostCreds || probingIP === inspected.ip}
                  onClick={() => handleSaveHostCredentials(true)}
                  className="bp-btn rounded bg-emerald-600 px-2.5 py-1 text-xs font-medium text-white hover:bg-emerald-500 disabled:opacity-50"
                >
                  {savingHostCreds ? "保存中..." : "保存独立凭证并巡检"}
                </button>
                {inspected.auth_source === "custom" && (
                  <button
                    type="button"
                    disabled={savingHostCreds}
                    onClick={handleClearHostCredentials}
                    className="bp-btn rounded border border-zinc-700 bg-zinc-900 px-2 py-1 text-xs text-zinc-300 hover:bg-zinc-800 disabled:opacity-50"
                  >
                    清除独立凭证
                  </button>
                )}
              </div>
            </div>

            {inspected.redfish ? (
              <div className="mt-4 space-y-4">
                <div className="grid grid-cols-2 gap-2.5 rounded-lg border border-zinc-800 bg-zinc-950 p-3 text-xs sm:grid-cols-3">
                  <div><span className="text-zinc-500">序列号 SN：</span><span className="font-mono">{inspected.redfish.serial_number || "-"}</span></div>
                  <div><span className="text-zinc-500">BIOS：</span><span className="font-mono">{inspected.redfish.bios_version || "-"}</span></div>
                  <div><span className="text-zinc-500">电源 / 功耗：</span><span className="font-mono">{inspected.redfish.power_state} · {inspected.redfish.power_watts ?? "-"}W</span></div>
                  <div><span className="text-zinc-500">处理器数：</span><span className="font-mono">{inspected.redfish.cpu_count ?? "-"}</span></div>
                  <div><span className="text-zinc-500">内存容量：</span><span className="font-mono">{inspected.redfish.memory_gib ?? "-"} GiB</span></div>
                  <div><span className="text-zinc-500">健康度：</span><span className="font-mono text-emerald-300">{inspected.redfish.health || "-"}</span></div>
                </div>

                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  <div className="rounded-lg border border-zinc-800 bg-zinc-950/70 p-3">
                    <div className="mb-2 flex items-center gap-1.5 text-xs font-medium text-zinc-300">
                      <Thermometer className="h-3.5 w-3.5 text-amber-400" />
                      BMC 温度传感器 ({inspected.redfish.temperatures?.length ?? 0})
                    </div>
                    <div className="max-h-44 space-y-1 overflow-y-auto text-[13px] tabular-nums">
                      {(inspected.redfish.temperatures ?? []).map((t, i) => (
                        <div key={i} className="flex justify-between border-b border-zinc-800/50 py-1">
                          <span className="truncate pr-2 text-zinc-400">{t.name}</span>
                          <span className="font-mono text-zinc-200">{t.value} {t.unit}</span>
                        </div>
                      ))}
                      {(inspected.redfish.temperatures?.length ?? 0) === 0 && (
                        <div className="text-zinc-500">暂无温度传感器读数</div>
                      )}
                    </div>
                  </div>

                  <div className="rounded-lg border border-zinc-800 bg-zinc-950/70 p-3">
                    <div className="mb-2 flex items-center gap-1.5 text-xs font-medium text-zinc-300">
                      <Fan className="h-3.5 w-3.5 text-sky-400" />
                      机箱风扇转速 ({inspected.redfish.fans?.length ?? 0})
                    </div>
                    <div className="max-h-44 space-y-1 overflow-y-auto text-[13px] tabular-nums">
                      {(inspected.redfish.fans ?? []).map((f, i) => (
                        <div key={i} className="flex justify-between border-b border-zinc-800/50 py-1">
                          <span className="truncate pr-2 text-zinc-400">{f.name}</span>
                          <span className="font-mono text-zinc-200">{f.value} {f.unit}</span>
                        </div>
                      ))}
                      {(inspected.redfish.fans?.length ?? 0) === 0 && (
                        <div className="text-zinc-500">暂无风扇转速读数</div>
                      )}
                    </div>
                  </div>
                </div>

                {/* 电源控制区：默认只读，需显式打开「危险操作」开关才解锁下发 */}
                <div className="rounded-lg border border-zinc-800 bg-zinc-950/70 p-3">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex items-center gap-1.5 text-xs font-medium text-zinc-300">
                      <Power className="h-3.5 w-3.5 text-emerald-400" />
                      电源控制（Redfish #ComputerSystem.Reset）
                    </div>
                    <button
                      type="button"
                      role="switch"
                      aria-checked={dangerEnabled}
                      onClick={() => setDangerEnabled((v) => !v)}
                      className={clsx(
                        "inline-flex items-center gap-1.5 rounded-full border px-2.5 py-1 text-[13px] transition-colors",
                        dangerEnabled
                          ? "border-rose-500/50 bg-rose-500/15 text-rose-300"
                          : "border-zinc-700 bg-zinc-900 text-zinc-400 hover:text-zinc-200"
                      )}
                      title="关闭时仅展示只读电源状态；打开后才允许下发开机/关机/重启指令"
                    >
                      {dangerEnabled ? <ShieldAlert className="h-3 w-3" /> : <ShieldCheck className="h-3 w-3" />}
                      危险操作
                      <span
                        className={clsx(
                          "relative inline-block h-3.5 w-6 rounded-full transition-colors",
                          dangerEnabled ? "bg-rose-500/70" : "bg-zinc-700"
                        )}
                      >
                        <span
                          className={clsx(
                            "absolute top-0.5 h-3 w-3 rounded-full bg-zinc-100 transition-all",
                            dangerEnabled ? "left-3" : "left-0.5"
                          )}
                        />
                      </span>
                    </button>
                  </div>
                  {!dangerEnabled && (
                    <div className="mt-2 text-[13px] text-zinc-500">
                      只读模式：打开「危险操作」开关后可下发电源指令（off/cycle 需二次确认并输入目标 IP）
                    </div>
                  )}
                  <div className="mt-2.5 flex flex-wrap items-center gap-2">
                    <button
                      type="button"
                      disabled={!dangerEnabled || powerBusy !== null}
                      onClick={() => handlePowerClick(inspected.ip, "on")}
                      className="bp-btn inline-flex items-center gap-1 rounded-lg border border-emerald-500/40 bg-emerald-500/15 px-2.5 py-1 text-xs text-emerald-200 hover:bg-emerald-500/25 disabled:opacity-40"
                      title="安全操作：直接下发 Redfish ResetType=On"
                    >
                      <Power className="h-3.5 w-3.5" />
                      {powerBusy === `${inspected.ip}:on` ? "下发中..." : "开机"}
                    </button>
                    <button
                      type="button"
                      disabled={!dangerEnabled || powerBusy !== null}
                      onClick={() => handlePowerClick(inspected.ip, "cycle")}
                      className="bp-btn inline-flex items-center gap-1 rounded-lg border border-amber-500/40 bg-amber-500/15 px-2.5 py-1 text-xs text-amber-200 hover:bg-amber-500/25 disabled:opacity-40"
                      title="危险操作：需二次确认（输入目标 BMC IP 文本一致）"
                    >
                      <RotateCw className="h-3.5 w-3.5" />
                      {powerBusy === `${inspected.ip}:cycle` ? "下发中..." : "重启"}
                    </button>
                    <button
                      type="button"
                      disabled={!dangerEnabled || powerBusy !== null}
                      onClick={() => handlePowerClick(inspected.ip, "off")}
                      className="bp-btn inline-flex items-center gap-1 rounded-lg border border-rose-500/40 bg-rose-500/15 px-2.5 py-1 text-xs text-rose-200 hover:bg-rose-500/25 disabled:opacity-40"
                      title="危险操作：需二次确认（输入目标 BMC IP 文本一致）"
                    >
                      <Power className="h-3.5 w-3.5" />
                      {powerBusy === `${inspected.ip}:off` ? "下发中..." : "关机"}
                    </button>
                    {inspected.managed_node_id && (
                      <button
                        type="button"
                        disabled={powerBusy !== null}
                        onClick={() => handleChassisIdentify(inspected.managed_node_id!)}
                        className="bp-btn inline-flex items-center gap-1 rounded-lg border border-zinc-700 bg-zinc-900 px-2.5 py-1 text-xs text-zinc-200 hover:border-amber-500/50 hover:text-amber-200 disabled:opacity-40"
                        title={`经节点 ${inspected.managed_node_id} 下发 chassis_identify，点亮面板 UID 定位灯 15 秒`}
                      >
                        <Lightbulb className="h-3.5 w-3.5 text-amber-400" />
                        {powerBusy === `${inspected.managed_node_id}:identify` ? "点亮中..." : "点亮定位灯"}
                      </button>
                    )}
                  </div>
                  {powerOp && powerOp.ip === inspected.ip && powerOp.operationId && (
                    <div className="mt-2.5">
                      <BmcPowerOperationProgress operationId={powerOp.operationId} />
                    </div>
                  )}
                </div>
              </div>
            ) : (
              <div className="mt-4 rounded-lg border border-zinc-800 bg-zinc-950/70 p-4 text-xs text-zinc-400">
                该 BMC 尚未拉取 Redfish 资产信息。请在上方工具栏填入 BMC 只读用户名密码后点击「巡检」，或直接打开 <code className="font-mono text-zinc-200">https://{inspected.ip}</code>。
              </div>
            )}

            <div className="mt-4 flex justify-end gap-2 border-t border-zinc-800 pt-3">
              <button
                type="button"
                disabled={probingIP === inspected.ip}
                onClick={() => handleSingleProbe(inspected.ip)}
                className="bp-btn rounded-lg bg-rose-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-rose-500 disabled:opacity-50"
              >
                {probingIP === inspected.ip ? "巡检中..." : "立即巡检此 BMC"}
              </button>
              <a
                href={`https://${inspected.ip}`}
                target="_blank"
                rel="noreferrer"
                className="bp-btn inline-flex items-center gap-1.5 rounded-lg border border-zinc-700 bg-zinc-800 px-3 py-1.5 text-xs text-zinc-200 hover:bg-zinc-700"
              >
                打开带外控制台
                <ExternalLink className="h-3.5 w-3.5" />
              </a>
            </div>
          </div>
        </div>
      )}

      {/* 危险操作二次确认弹窗：需输入目标 BMC IP 文本一致后才可提交 off/cycle */}
      {powerConfirm && (
        <div
          className="fixed inset-0 z-[60] flex items-center justify-center bg-black/80 p-4"
          onClick={() => {
            setPowerConfirm(null);
            setPowerConfirmText("");
          }}
        >
          <div
            className="w-full max-w-md rounded-xl border border-rose-500/40 bg-zinc-900 p-5 shadow-2xl"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="flex items-center gap-2 text-rose-300">
              <AlertTriangle className="h-4 w-4" />
              <span className="text-sm font-semibold">
                危险操作确认：{powerConfirm.operation === "cycle" ? "重启" : "强制关机"} BMC {powerConfirm.ip}
              </span>
            </div>
            <p className="mt-2 text-xs text-zinc-400">
              该操作将通过 Redfish 直接控制带外硬件电源
              {powerConfirm.operation === "cycle" && "，相当于物理拔电重启，可能丢失未落盘数据"}。
              请在下方输入目标 BMC IP
              <span className="mx-1 font-mono text-zinc-200">{powerConfirm.ip}</span>
              以确认。
            </p>
            <input
              type="text"
              autoFocus
              value={powerConfirmText}
              onChange={(e) => setPowerConfirmText(e.target.value)}
              placeholder={`输入 ${powerConfirm.ip}`}
              className="mt-3 w-full rounded-lg border border-zinc-700 bg-zinc-950 px-2.5 py-1.5 font-mono text-xs text-zinc-100 placeholder-zinc-500 focus:border-rose-500 focus:outline-none"
            />
            <div className="mt-4 flex justify-end gap-2">
              <button
                type="button"
                onClick={() => {
                  setPowerConfirm(null);
                  setPowerConfirmText("");
                }}
                className="bp-btn rounded-lg border border-zinc-700 bg-zinc-800 px-3 py-1.5 text-xs text-zinc-200 hover:bg-zinc-700"
              >
                取消
              </button>
              <button
                type="button"
                disabled={powerConfirmText.trim() !== powerConfirm.ip || powerBusy !== null}
                onClick={() => void dispatchPower(powerConfirm.ip, powerConfirm.operation)}
                className="bp-btn inline-flex items-center gap-1 rounded-lg bg-rose-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-rose-500 disabled:opacity-40"
              >
                {powerBusy ? "下发中..." : `确认${powerConfirm.operation === "cycle" ? "重启" : "关机"}`}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

function KpiCard({
  icon,
  label,
  value,
  sub,
}: {
  icon: React.ReactNode;
  label: string;
  value: string;
  sub: string;
}) {
  return (
    <div className="rounded-xl border border-zinc-800/80 bg-zinc-900/60 p-4">
      <div className="flex items-center gap-2 text-xs text-zinc-400">
        {icon}
        <span>{label}</span>
      </div>
      <div className="mt-2 text-2xl font-semibold tracking-tight text-zinc-100 tabular-nums">
        {value}
      </div>
      <div className="mt-0.5 text-[13px] text-zinc-500 tabular-nums">{sub}</div>
    </div>
  );
}
