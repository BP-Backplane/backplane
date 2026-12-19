package master

// Performance bottleneck rule-based diagnosis engine (Master-side pure aggregator).
//
// DiagnosePerformance consumes one PerfSnapshot (from ActionPerfDeepSnapshot),
// collected WebSvcMetrics (from ActionWebSvcMetrics) and recent heartbeat
// samples, and produces deterministic DiagFindings ranked by severity.
//
// Hard rules:
//   - never fabricate: every Evidence line must cite real observed numbers or
//     explicit absence markers; nil metric sections simply produce no findings;
//   - when the platform cannot supply metrics (PlatformSupported == false) only
//     an info finding explaining the limitation is produced.

import (
	"fmt"
	"sort"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// Thresholds for the rule engine. Kept as named constants so tests and tuning
// stay in sync.
const (
	// CPU rules.
	diagCPUAggregateCriticalPct = 90.0
	diagCPUAggregateWarnPct     = 75.0
	diagCoreIOWaitWarnPct       = 20.0
	diagCoreSoftirqWarnPct      = 15.0
	diagSingleCoreSatPct        = 90.0
	diagSingleThreadAggLimitPct = 70.0
	diagStealWarnPct            = 10.0
	diagCtxtStormPerSec         = 50000.0
	diagCPUPSIWarnAvg10         = 10.0
	// Disk IO rules.
	diagDiskUtilCriticalPct = 95.0
	diagDiskUtilWarnPct     = 80.0
	diagDiskAwaitCritMs     = 50.0
	diagDiskAwaitWarnMs     = 20.0
	diagDiskInFlightCrit    = 32
	diagIOPSIPSIWarnAvg10   = 10.0
	// Memory rules.
	diagMemUsedCriticalPct = 92.0
	diagMemUsedWarnPct     = 85.0
	diagSwapThrashPagesPS  = 10.0
	diagSwapHighUsagePct   = 80.0
	diagMemPSIWarnAvg10    = 10.0
	diagMemTrendRisePct    = 10.0
	// Network rules.
	diagTCPRetransCritPct = 3.0
	diagTCPRetransWarnPct = 1.0
	diagTCPOutSegsMinPS   = 10.0
	diagTCPCloseWaitWarn  = 200
	diagTCPTimeWaitInfoN  = 10000
	// Web service rules.
	diagMySQLConnCritPct        = 85.0
	diagMySQLConnWarnPct        = 70.0
	diagMySQLThreadsRunningWarn = 32
	diagMySQLSlowQueriesWarn    = 100
	diagMySQLBufferPoolWarnPct  = 90.0
	diagWorkerBusyRatioWarn     = 0.85
)

// DiagFinding severity ranks (lower sorts first).
var diagSeverityRank = map[string]int{"critical": 0, "warning": 1, "info": 2}

// DiagnoseInput carries everything the rule engine may look at for one node.
// S5 扩展：NowUnix 为注入的当前 Unix 秒（纯函数不读时钟）；AIGateways/Accelerators/
// RecentAlertEvents 为调用方预先准备好的不可变证据（见 diagnose_ai.go），DiagnosePerformance
// 绝不发起网络调用、访问 store 或读时钟。
type DiagnoseInput struct {
	NodeID            string
	Snapshot          *protocol.PerfSnapshot
	WebServices       []protocol.WebSvcMetric
	RecentHeartbeats  []HostMetricSample
	NowUnix           int64
	AIGateways        []aiGatewayEvidence
	Accelerators      []acceleratorEvidence
	RecentAlertEvents []AlertEvent
}

// DiagnosePerformance runs all rule groups and returns findings sorted by
// severity (critical > warning > info, stable within a severity) plus the
// overall severity: "critical" | "warning" | "info" | "none".
// It is a pure function: no I/O, no mutation of the input.
func DiagnosePerformance(input DiagnoseInput) ([]protocol.DiagFinding, string) {
	findings := []protocol.DiagFinding{}

	if input.Snapshot == nil {
		findings = append(findings, protocol.DiagFinding{
			ID:       "snapshot_unavailable",
			Category: "cpu",
			Severity: "info",
			Title:    "未获得性能快照",
			Summary:  "本次诊断未收到节点的 PerfSnapshot，无法进行 CPU/IO/内存/网络瓶颈分析，仅评估了 Web 服务与趋势指标。",
			Evidence: []string{"PerfSnapshot = nil（未采集或采集失败）"},
			Suggestions: []string{
				"确认节点在线且 agent 支持 perf_deep_snapshot 动作，重新触发一次深度快照采集。",
			},
		})
	} else if !input.Snapshot.PlatformSupported {
		reason := input.Snapshot.UnavailableReason
		if reason == "" {
			reason = "未提供原因"
		}
		findings = append(findings, protocol.DiagFinding{
			ID:       "platform_unsupported",
			Category: "cpu",
			Severity: "info",
			Title:    "当前平台不支持性能指标采集",
			Summary:  "节点平台无法提供 CPU/IO/内存/网络性能指标，相关瓶颈规则未执行（未捏造任何数据）。",
			Evidence: []string{
				fmt.Sprintf("PlatformSupported = false, UnavailableReason = %q", reason),
			},
			Suggestions: []string{
				"确认节点内核/平台具备 /proc/stat、/proc/diskstats、PSI 等指标来源。",
			},
		})
	} else {
		findings = append(findings, diagnoseCPU(input.Snapshot)...)
		findings = append(findings, diagnoseDiskIO(input.Snapshot)...)
		findings = append(findings, diagnoseMemory(input.Snapshot)...)
		findings = append(findings, diagnoseNetwork(input.Snapshot)...)
	}
	findings = append(findings, diagnoseWebServices(input.WebServices)...)
	findings = append(findings, diagnoseTrends(input.RecentHeartbeats)...)
	findings = append(findings, diagnoseAIGatewayCorrelation(input)...)

	sort.SliceStable(findings, func(i, j int) bool {
		return diagSeverityRank[findings[i].Severity] < diagSeverityRank[findings[j].Severity]
	})

	overall := "none"
	if len(findings) > 0 {
		overall = findings[0].Severity
	}
	for i := range findings {
		if findings[i].Evidence == nil {
			findings[i].Evidence = []string{}
		}
		if findings[i].Culprits == nil {
			findings[i].Culprits = []string{}
		}
		if findings[i].Suggestions == nil {
			findings[i].Suggestions = []string{}
		}
	}
	return findings, overall
}

// ---------------------------------------------------------------------------
// CPU rules
// ---------------------------------------------------------------------------

func diagnoseCPU(snap *protocol.PerfSnapshot) []protocol.DiagFinding {
	var out []protocol.DiagFinding

	if agg := snap.AggregateCPU; agg != nil {
		if agg.BusyPct >= diagCPUAggregateCriticalPct || agg.BusyPct >= diagCPUAggregateWarnPct {
			severity := "warning"
			title := "整机 CPU 负载偏高"
			if agg.BusyPct >= diagCPUAggregateCriticalPct {
				severity = "critical"
				title = "整机 CPU 饱和"
			}
			f := baseFinding("cpu_aggregate_saturated", "cpu", severity, title,
				fmt.Sprintf("整机 CPU 利用率 %.1f%%（阈值 critical %.0f%% / warning %.0f%%）。",
					agg.BusyPct, diagCPUAggregateCriticalPct, diagCPUAggregateWarnPct),
				[]string{
					fmt.Sprintf("busy_pct=%.1f user_pct=%.1f system_pct=%.1f iowait_pct=%.1f idle_pct=%.1f steal_pct=%.1f",
						agg.BusyPct, agg.UserPct, agg.SystemPct, agg.IowaitPct, agg.IdlePct, agg.StealPct),
				})
			if len(snap.TopCPUProcesses) > 0 {
				f.Culprits = topProcessList(snap.TopCPUProcesses, 5)
				f.Suggestions = append(f.Suggestions, "用 top/Htop 复核上述进程的 CPU 占用，确认是业务峰值还是异常进程。")
			} else {
				f.Suggestions = append(f.Suggestions, "用 top/Htop 定位占用最高的进程。")
			}
			out = append(out, f)
		}

		if agg.StealPct >= diagStealWarnPct {
			out = append(out, baseFindingWithAdvice("cpu_steal_high", "cpu", "warning", "Steal 时间过高（宿主机 CPU 争抢）",
				fmt.Sprintf("整机 steal_pct=%.1f%%（阈值 %.0f%%），说明虚拟化宿主 CPU 超卖或争抢。",
					agg.StealPct, diagStealWarnPct),
				[]string{fmt.Sprintf("steal_pct=%.1f", agg.StealPct)}, nil,
				[]string{
					"若为云主机/虚拟机，检查宿主机负载或升级实例规格；",
					"考虑迁移到独占/更少超卖的宿主机。",
				}))
		}
	}

	// Per-core rules: iowait, softirq, single-core saturation.
	var iowaitCores []protocol.CoreCPUStat
	var softirqCores []protocol.CoreCPUStat
	var hotCores []protocol.CoreCPUStat
	for _, c := range snap.PerCoreCPU {
		if c.CoreID == "" || c.CoreID == "cpu" {
			continue // skip aggregate pseudo-core
		}
		if c.IowaitPct >= diagCoreIOWaitWarnPct || hasAnomaly(c, "high_iowait") {
			iowaitCores = append(iowaitCores, c)
		}
		if c.SoftirqPct >= diagCoreSoftirqWarnPct || hasAnomaly(c, "high_softirq") {
			softirqCores = append(softirqCores, c)
		}
		if c.BusyPct >= diagSingleCoreSatPct {
			hotCores = append(hotCores, c)
		}
	}

	if len(iowaitCores) > 0 {
		var ev, culprits []string
		for _, c := range iowaitCores {
			ev = append(ev, fmt.Sprintf("%s: iowait_pct=%.1f busy_pct=%.1f anomalies=%v",
				c.CoreID, c.IowaitPct, c.BusyPct, c.Anomalies))
		}
		culprits = append(culprits, coresList(iowaitCores))
		if len(snap.DStateProcesses) > 0 {
			culprits = append(culprits, dStateList(snap.DStateProcesses))
			ev = append(ev, fmt.Sprintf("D 状态进程 %d 个（多为不可中断 IO 等待）", len(snap.DStateProcesses)))
		}
		f := baseFinding("cpu_core_iowait_high", "cpu", "warning", "单核 IO-Wait 过高",
			fmt.Sprintf("%d 个核心 iowait >= %.0f%%，进程在等待磁盘/网络存储 IO。", len(iowaitCores), diagCoreIOWaitWarnPct),
			ev)
		f.Culprits = culprits
		f.Suggestions = []string{
			"结合磁盘 IO 指标确认慢盘或高负载卷；",
			"排查 D 状态进程等待的 Wchan（如 nfs_wait、io_schedule）定位阻塞源。",
		}
		out = append(out, f)
	}

	if len(softirqCores) > 0 {
		var ev, culprits []string
		for _, c := range softirqCores {
			ev = append(ev, fmt.Sprintf("%s: softirq_pct=%.1f busy_pct=%.1f anomalies=%v",
				c.CoreID, c.SoftirqPct, c.BusyPct, c.Anomalies))
			if snap.Softirqs != nil {
				if sc := findSoftirqCore(snap.Softirqs, c.CoreID); sc != nil {
					ev = append(ev, fmt.Sprintf("%s softirq 速率: net_rx=%.0f/s net_tx=%.0f/s block=%.0f/s total=%.0f/s",
						c.CoreID, sc.NetRxPerSec, sc.NetTxPerSec, sc.BlockPerSec, sc.TotalPerSec))
					if sc.NetRxPerSec >= sc.TotalPerSec/2 && sc.NetRxPerSec > 0 {
						culprits = append(culprits, fmt.Sprintf("%s 以网络收包软中断为主（NetRxPerSec=%.0f）", c.CoreID, sc.NetRxPerSec))
					} else if sc.BlockPerSec >= sc.TotalPerSec/2 && sc.BlockPerSec > 0 {
						culprits = append(culprits, fmt.Sprintf("%s 以块设备软中断为主（BlockPerSec=%.0f）", c.CoreID, sc.BlockPerSec))
					}
				}
			}
		}
		f := baseFinding("cpu_core_softirq_high", "cpu", "warning", "单核 SoftIRQ 过高",
			fmt.Sprintf("%d 个核心 softirq >= %.0f%%，中断处理集中在少数核上。", len(softirqCores), diagCoreSoftirqWarnPct),
			ev)
		f.Culprits = culprits
		f.Suggestions = []string{
			"若为网络收包热点，检查网卡 RSS 队列分布与 irqbalance，启用/调整 RPS 分散软中断；",
			"若为块设备热点，结合磁盘指标评估 IO 合并与多队列。",
		}
		out = append(out, f)
	}

	// Single-thread hotspot: aggregate not busy, but at least one core is.
	if snap.AggregateCPU != nil && snap.AggregateCPU.BusyPct < diagSingleThreadAggLimitPct && len(hotCores) > 0 {
		var ev []string
		var culprits []string
		for _, c := range hotCores {
			ev = append(ev, fmt.Sprintf("%s: busy_pct=%.1f user_pct=%.1f system_pct=%.1f",
				c.CoreID, c.BusyPct, c.UserPct, c.SystemPct))
		}
		culprits = append(culprits, coresList(hotCores))
		f := baseFinding("cpu_single_thread_hotspot", "cpu", "warning", "单核/单线程打满（计算热点）",
			fmt.Sprintf("整机 busy_pct=%.1f%%（< %.0f%%）但存在 %d 个核心 busy >= %.0f%%，典型单线程计算瓶颈。",
				snap.AggregateCPU.BusyPct, diagSingleThreadAggLimitPct, len(hotCores), diagSingleCoreSatPct),
			ev)
		f.Culprits = culprits
		f.Suggestions = []string{
			"定位对应单线程进程（top -H 查看线程级占用），评估并行化或算法优化空间。",
		}
		out = append(out, f)
	}

	// Run-queue / context-switch storm.
	var stormEv []string
	storm := false
	if snap.ProcCounters != nil {
		if snap.ProcCounters.CtxtPerSec >= diagCtxtStormPerSec {
			storm = true
			stormEv = append(stormEv, fmt.Sprintf("ctxt_per_sec=%.0f（阈值 %.0f/s）", snap.ProcCounters.CtxtPerSec, diagCtxtStormPerSec))
		}
		if snap.ProcCounters.ProcsBlocked > 0 {
			storm = true
			stormEv = append(stormEv, fmt.Sprintf("procs_blocked=%d procs_running=%d", snap.ProcCounters.ProcsBlocked, snap.ProcCounters.ProcsRunning))
		}
	}
	if snap.PSI.Available && snap.PSI.CPUSome != nil && snap.PSI.CPUSome.Avg10 >= diagCPUPSIWarnAvg10 {
		storm = true
		stormEv = append(stormEv, fmt.Sprintf("PSI cpu some avg10=%.1f%%（阈值 %.0f%%）", snap.PSI.CPUSome.Avg10, diagCPUPSIWarnAvg10))
	}
	if storm {
		f := baseFinding("cpu_runqueue_pressure", "cpu", "warning", "运行队列堆积/上下文切换风暴",
			"CPU 调度压力异常：存在上下文切换风暴、阻塞进程或 CPU 压力停顿（PSI）迹象。",
			stormEv)
		if len(snap.DStateProcesses) > 0 {
			f.Culprits = []string{dStateList(snap.DStateProcesses)}
		}
		f.Suggestions = []string{
			"检查是否存在锁竞争/线程数过多的进程；",
			"结合 PSI 停顿与 procs_blocked 判断是 CPU 不足还是 IO 阻塞引发的堆积。",
		}
		out = append(out, f)
	}

	return out
}

// ---------------------------------------------------------------------------
// Disk IO rules
// ---------------------------------------------------------------------------

func diagnoseDiskIO(snap *protocol.PerfSnapshot) []protocol.DiagFinding {
	var out []protocol.DiagFinding
	ioFullStall := snap.PSI.Available && snap.PSI.IOFull != nil && snap.PSI.IOFull.Avg10 >= diagIOPSIPSIWarnAvg10

	for _, d := range snap.Disks {
		critical := d.SaturationLevel == "critical" ||
			d.UtilPct >= diagDiskUtilCriticalPct ||
			(d.InFlight >= diagDiskInFlightCrit && d.AwaitMs >= diagDiskAwaitCritMs)
		high := d.SaturationLevel == "high" ||
			d.UtilPct >= diagDiskUtilWarnPct || d.AwaitMs >= diagDiskAwaitWarnMs

		if !critical && !high {
			continue
		}
		severity, title := "warning", "磁盘 IO 高负载"
		id := "io_disk_high"
		if critical {
			severity, title = "critical", "磁盘 IO 吃满"
			id = "io_disk_critical"
		}

		ev := []string{
			fmt.Sprintf("%s(%s): util_pct=%.1f await_ms=%.1f in_flight=%d read_iops=%.0f write_iops=%.0f saturation_level=%q",
				d.Name, d.Kind, d.UtilPct, d.AwaitMs, d.InFlight, d.ReadIOPS, d.WriteIOPS, d.SaturationLevel),
			fmt.Sprintf("%s 吞吐: read=%.2f MB/s write=%.2f MB/s",
				d.Name, float64(d.ReadBps)/1e6, float64(d.WriteBps)/1e6),
		}
		if ioFullStall {
			ev = append(ev, fmt.Sprintf("PSI io full avg10=%.1f%%（%.0f%% 时间全任务因 IO 停顿）",
				snap.PSI.IOFull.Avg10, diagIOPSIPSIWarnAvg10))
		}

		var culprits []string
		for _, p := range topIOProcesses(snap.TopIOProcesses, 3) {
			culprits = append(culprits, fmt.Sprintf("进程 %s pid=%d unit=%s read=%.2f MB/s write=%.2f MB/s state=%s",
				p.Command, p.Pid, orUnknown(p.Unit), float64(p.ReadBps)/1e6, float64(p.WriteBps)/1e6, p.State))
		}
		if len(snap.DStateProcesses) > 0 {
			culprits = append(culprits, dStateList(snap.DStateProcesses))
		}

		f := baseFinding(id+"_"+d.Name, "io", severity, title+"（"+d.Name+"）",
			fmt.Sprintf("块设备 %s 的 IO 指标%s（util 阈值 critical %.0f%% / warning %.0f%%，await 阈值 %.0f/%.0f ms）。",
				d.Name, map[bool]string{true: "已达 critical", false: "已达 warning"}[critical],
				diagDiskUtilCriticalPct, diagDiskUtilWarnPct, diagDiskAwaitCritMs, diagDiskAwaitWarnMs),
			ev)
		f.Culprits = culprits
		f.Suggestions = []string{
			fmt.Sprintf("用 iostat -x 1 复核 %s 的 %%util/await；", d.Name),
			"确认 Top IO 进程（见 Culprits）是否为预期业务，必要时限流或迁移 IO；",
			"关注 D 状态进程 Wchan 是否指向该设备的请求队列。",
		}
		out = append(out, f)
	}
	return out
}

// ---------------------------------------------------------------------------
// Memory rules
// ---------------------------------------------------------------------------

func diagnoseMemory(snap *protocol.PerfSnapshot) []protocol.DiagFinding {
	var out []protocol.DiagFinding

	if m := snap.MemoryPressure; m != nil {
		if m.MemUsedPct >= diagMemUsedCriticalPct || m.MemUsedPct >= diagMemUsedWarnPct {
			severity, title := "warning", "内存使用率偏高"
			id := "memory_used_high"
			if m.MemUsedPct >= diagMemUsedCriticalPct {
				severity, title = "critical", "内存使用率过高"
				id = "memory_used_critical"
			}
			f := baseFinding(id, "memory", severity, title,
				fmt.Sprintf("内存使用率 %.1f%%（阈值 critical %.0f%% / warning %.0f%%）。",
					m.MemUsedPct, diagMemUsedCriticalPct, diagMemUsedWarnPct),
				[]string{
					fmt.Sprintf("mem_used_pct=%.1f mem_available=%.2f GB mem_total=%.2f GB",
						m.MemUsedPct, float64(m.MemAvailableBytes)/1e9, float64(m.MemTotalBytes)/1e9),
				})
			f.Suggestions = []string{
				"用 ps aux --sort=-rss / smem 定位内存大户；",
				fmt.Sprintf("当前可用内存 %.2f GB，若持续下降需警惕 OOM。", float64(m.MemAvailableBytes)/1e9),
			}
			out = append(out, f)
		}

		swapTotal := m.SwapTotalBytes
		swapUsed := uint64(0)
		if swapTotal > m.SwapFreeBytes {
			swapUsed = swapTotal - m.SwapFreeBytes
		}
		swapUsedPct := 0.0
		if swapTotal > 0 {
			swapUsedPct = float64(swapUsed) / float64(swapTotal) * 100
		}
		thrash := m.PswpinPerSec+m.PswpoutPerSec >= diagSwapThrashPagesPS
		highSwap := swapTotal > 0 && swapUsedPct >= diagSwapHighUsagePct && (m.PswpinPerSec > 0 || m.PswpoutPerSec > 0)
		if thrash || highSwap {
			out = append(out, baseFindingWithAdvice("memory_swap_thrash", "memory", "warning", "Swap 抖动（换页活跃）",
				fmt.Sprintf("换页速率 pswpin=%.1f+pswpout=%.1f >= %.0f/s 或高 swap 使用率伴活跃换页，内存不足导致性能抖动。",
					m.PswpinPerSec, m.PswpoutPerSec, diagSwapThrashPagesPS),
				[]string{
					fmt.Sprintf("pswpin_per_sec=%.1f pswpout_per_sec=%.1f", m.PswpinPerSec, m.PswpoutPerSec),
					fmt.Sprintf("swap_used=%.2f GB / swap_total=%.2f GB (%.1f%%)",
						float64(swapUsed)/1e9, float64(swapTotal)/1e9, swapUsedPct),
				}, nil,
				[]string{
					"优先扩容物理内存或降低工作集；",
					"评估调低 vm.swappiness，但根因通常是内存容量不足。",
				}))
		}

		if snap.PSI.Available && snap.PSI.MemFull != nil && snap.PSI.MemFull.Avg10 >= diagMemPSIWarnAvg10 {
			out = append(out, baseFindingWithAdvice("memory_psi_stall", "memory", "warning", "内存压力停顿（PSI）",
				fmt.Sprintf("PSI memory full avg10=%.1f%%（阈值 %.0f%%），全任务频繁因内存回收停顿。",
					snap.PSI.MemFull.Avg10, diagMemPSIWarnAvg10),
				[]string{
					fmt.Sprintf("psi mem_full: avg10=%.1f avg60=%.1f total_us=%.0f",
						snap.PSI.MemFull.Avg10, snap.PSI.MemFull.Avg60, snap.PSI.MemFull.TotalUs),
				}, nil,
				[]string{"排查内存泄漏或缓存膨胀进程；考虑释放 page cache 或扩容内存。"}))
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Network rules
// ---------------------------------------------------------------------------

func diagnoseNetwork(snap *protocol.PerfSnapshot) []protocol.DiagFinding {
	var out []protocol.DiagFinding

	if n := snap.NetworkPerf; n != nil {
		if n.OutSegsPerSec > diagTCPOutSegsMinPS &&
			(n.RetransPct >= diagTCPRetransCritPct || n.RetransPct >= diagTCPRetransWarnPct) {
			severity, title := "warning", "TCP 重传率偏高"
			fid := "network_tcp_retrans"
			if n.RetransPct >= diagTCPRetransCritPct {
				severity, title = "critical", "TCP 重传率过高"
				fid = "network_tcp_retrans_critical"
			}
			out = append(out, baseFindingWithAdvice(fid, "network", severity, title,
				fmt.Sprintf("TCP 重传率 %.2f%%（阈值 critical %.1f%% / warning %.1f%%，out_segs > %.0f/s）。",
					n.RetransPct, diagTCPRetransCritPct, diagTCPRetransWarnPct, diagTCPOutSegsMinPS),
				[]string{
					fmt.Sprintf("retrans_pct=%.2f retrans_segs_per_sec=%.1f out_segs_per_sec=%.1f tcp_established=%d",
						n.RetransPct, n.RetransSegsPerSec, n.OutSegsPerSec, n.TcpEstablished),
				}, nil,
				[]string{
					"用 ss -ti / netstat -s 查看重传对端与链路质量；",
					"排查丢包链路（交换机/公网）、MTU 与拥塞窗口问题。",
				}))
		}

		if n.RxDropPerSec+n.TxDropPerSec > 0 || n.RxErrPerSec+n.TxErrPerSec > 0 {
			out = append(out, baseFindingWithAdvice("network_nic_drop_err", "network", "warning", "网卡丢包或错包",
				"网卡持续发生丢包/错包，可能引发 TCP 重传与吞吐下降。",
				[]string{
					fmt.Sprintf("rx_drop_per_sec=%.1f tx_drop_per_sec=%.1f", n.RxDropPerSec, n.TxDropPerSec),
					fmt.Sprintf("rx_err_per_sec=%.1f tx_err_per_sec=%.1f", n.RxErrPerSec, n.TxErrPerSec),
				}, nil,
				[]string{
					"用 ethtool -S 检查网卡队列溢出/校验错误计数；",
					"核对 ring buffer（ethtool -g）与驱动/固件版本。",
				}))
		}

		if n.TcpCloseWait >= diagTCPCloseWaitWarn {
			out = append(out, baseFindingWithAdvice("network_tcp_close_wait", "network", "warning", "CLOSE-WAIT 连接堆积",
				fmt.Sprintf("CLOSE_WAIT 连接 %d 个（阈值 %d），通常意味着应用未正确关闭连接（连接泄漏）。",
					n.TcpCloseWait, diagTCPCloseWaitWarn),
				[]string{fmt.Sprintf("tcp_close_wait=%d tcp_established=%d tcp_time_wait=%d",
					n.TcpCloseWait, n.TcpEstablished, n.TcpTimeWait)}, nil,
				[]string{"用 ss -tp state close-wait 定位未 close(fd) 的进程，修复连接关闭逻辑。"}))
		}
		if n.TcpTimeWait >= diagTCPTimeWaitInfoN {
			out = append(out, baseFindingWithAdvice("network_tcp_time_wait", "network", "info", "TIME-WAIT 连接较多",
				fmt.Sprintf("TIME_WAIT 连接 %d 个（阈值 %d），大量短连接场景下建议复用连接。",
					n.TcpTimeWait, diagTCPTimeWaitInfoN),
				[]string{fmt.Sprintf("tcp_time_wait=%d", n.TcpTimeWait)}, nil,
				[]string{"启用长连接/连接池；必要时调整 tcp_tw_reuse。"}))
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Web / middleware service rules
// ---------------------------------------------------------------------------

func diagnoseWebServices(svcs []protocol.WebSvcMetric) []protocol.DiagFinding {
	var out []protocol.DiagFinding
	for _, s := range svcs {
		name := s.Name
		if name == "" {
			name = s.ID
		}
		label := name
		if s.Kind != "" {
			label = s.Kind + ":" + name
		}

		switch s.Status {
		case "down":
			out = append(out, webSvcFinding("web_service_down", "critical", label+" 服务不可用",
				fmt.Sprintf("%s 探测状态为 down，服务已停止响应。", label),
				[]string{fmt.Sprintf("status=down status_source=%s reason=%s",
					orUnknown(s.StatusSource), orNoneEmpty(s.UnavailableReason))},
				[]string{" systemctl status 对应 unit 并查看日志；确认进程/端口是否存活。"}))
			continue // avoid double-reporting the same service's bottleneck rules
		case "degraded":
			out = append(out, webSvcFinding("web_service_degraded", "warning", label+" 服务降级",
				fmt.Sprintf("%s 探测状态为 degraded，服务部分功能异常。", label),
				[]string{fmt.Sprintf("status=degraded status_source=%s reason=%s",
					orUnknown(s.StatusSource), orNoneEmpty(s.UnavailableReason))},
				[]string{"查看服务日志与依赖健康（DB/上游），确认降级原因。"}))
		}

		switch s.Kind {
		case protocol.WebSvcKindPHPFPM:
			var ev []string
			problems := false
			if s.MaxChildrenReached {
				problems = true
				ev = append(ev, "max_children_reached=true（worker 池已打满，新请求进入 listen 队列）")
			}
			if s.ListenQueue > 0 {
				problems = true
				ev = append(ev, fmt.Sprintf("listen_queue=%d（等待被派发的请求积压）", s.ListenQueue))
			}
			if problems {
				f := webSvcFinding("web_service_phpfpm_saturated", "warning", label+" PHP-FPM 饱和",
					"PHP-FPM worker 池已满或请求队列积压，请求延迟将快速上升。", ev,
					[]string{
						"结合并发量与慢请求评估调大 pm.max_children（需同时核对内存上限）；",
						"优化慢脚本/外部调用耗时，必要时增加 PHP-FPM 池或后端实例。",
					})
				f.Culprits = []string{fmt.Sprintf("%s worker_count=%d", label, s.WorkerCount)}
				out = append(out, f)
			}
		case protocol.WebSvcKindMySQL:
			var ev []string
			problems := false
			if s.ConnectionUsagePct >= diagMySQLConnCritPct || s.ConnectionUsagePct >= diagMySQLConnWarnPct {
				problems = true
				if s.ConnectionUsagePct >= diagMySQLConnCritPct {
					out = append(out, webSvcFinding("web_service_mysql_conn_critical", "critical", label+" MySQL 连接数接近上限",
						fmt.Sprintf("连接使用率 %.1f%%（阈值 critical %.0f%%）。", s.ConnectionUsagePct, diagMySQLConnCritPct),
						[]string{fmt.Sprintf("connection_usage_pct=%.1f max_connections=%d active_conns=%d",
							s.ConnectionUsagePct, s.MaxConnections, s.ActiveConns)},
						[]string{"排查连接泄漏或未释放的连接池；必要时调大 max_connections。"}))
				} else {
					out = append(out, webSvcFinding("web_service_mysql_conn_high", "warning", label+" MySQL 连接数偏高",
						fmt.Sprintf("连接使用率 %.1f%%（阈值 warning %.0f%%）。", s.ConnectionUsagePct, diagMySQLConnWarnPct),
						[]string{fmt.Sprintf("connection_usage_pct=%.1f max_connections=%d active_conns=%d",
							s.ConnectionUsagePct, s.MaxConnections, s.ActiveConns)},
						[]string{"关注应用连接池配置，避免峰值打满连接。"}))
				}
			}
			if s.ThreadsRunning >= diagMySQLThreadsRunningWarn {
				problems = true
				ev = append(ev, fmt.Sprintf("threads_running=%d（阈值 %d，活跃执行线程堆积）", s.ThreadsRunning, diagMySQLThreadsRunningWarn))
			}
			if s.SlowQueries >= diagMySQLSlowQueriesWarn && s.RequestsPerSec > 0 {
				problems = true
				ev = append(ev, fmt.Sprintf("slow_queries=%d（累计慢查询，requests_per_sec=%.1f）", s.SlowQueries, s.RequestsPerSec))
			}
			if s.BufferPoolHitPct > 0 && s.BufferPoolHitPct < diagMySQLBufferPoolWarnPct {
				problems = true
				ev = append(ev, fmt.Sprintf("buffer_pool_hit_pct=%.1f%%（阈值 %.0f%%，命中率偏低）",
					s.BufferPoolHitPct, diagMySQLBufferPoolWarnPct))
			}
			if problems && len(ev) > 0 {
				f := webSvcFinding("web_service_mysql_bottleneck", "warning", label+" MySQL 瓶颈指标",
					"MySQL 存在活跃线程堆积、慢查询或缓存命中率偏低的迹象。", ev,
					[]string{"用 SHOW PROCESSLIST / 慢查询日志定位 SQL；评估索引与 innodb_buffer_pool_size。"})
				out = append(out, f)
			}
		case protocol.WebSvcKindNginx, protocol.WebSvcKindApache:
			total := s.BusyWorkers + s.IdleWorkers
			if total > 0 {
				ratio := float64(s.BusyWorkers) / float64(total)
				if ratio >= diagWorkerBusyRatioWarn {
					out = append(out, webSvcFinding("web_service_worker_saturated", "warning", label+" worker 接近打满",
						fmt.Sprintf("busy/idle = %d/%d（占比 %.1f%% >= %.0f%%），worker 池接近饱和。",
							s.BusyWorkers, s.IdleWorkers, ratio*100, diagWorkerBusyRatioWarn*100),
						[]string{
							fmt.Sprintf("busy_workers=%d idle_workers=%d reading=%d writing=%d waiting=%d",
								s.BusyWorkers, s.IdleWorkers, s.Reading, s.Writing, s.Waiting),
						},
						[]string{
							"调大 worker/process 上限或启用异步事件模型；",
							"排查慢后端（上游响应时间）导致 worker 被长期占用。",
						}))
				}
			}
			if s.ListenQueue > 0 {
				out = append(out, webSvcFinding("web_service_listen_queue", "warning", label+" 监听队列积压",
					"存在等待 accept 的连接积压，说明 worker 处理速度跟不上接入速度。",
					[]string{fmt.Sprintf("listen_queue=%d active_conns=%d", s.ListenQueue, s.ActiveConns)},
					[]string{"结合 worker 占用率扩容；核对 backlog 配置。"}))
			}
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Heartbeat trend rules (uses RecentHeartbeats for corroborating evidence)
// ---------------------------------------------------------------------------

func diagnoseTrends(samples []HostMetricSample) []protocol.DiagFinding {
	var out []protocol.DiagFinding
	if len(samples) < 6 {
		return out
	}
	third := len(samples) / 3
	firstCPU, lastCPU := avgCPUPct(samples[:third]), avgCPUPct(samples[len(samples)-third:])
	// 内存趋势仅统计已采集到内存总量（MemTotalBytes > 0）的心跳样本：总量未知的
	// 样本 MemUsedPct 恒为 0，混入会把真实占用拉成假 0，制造虚假的"内存使用率
	// 持续上升"。任一窗口无已采集样本则跳过内存趋势，绝不捏造。
	firstMem, firstMemN := avgMemPctCollected(samples[:third])
	lastMem, lastMemN := avgMemPctCollected(samples[len(samples)-third:])
	if lastCPU-firstCPU >= diagMemTrendRisePct {
		out = append(out, baseFindingWithAdvice("trend_cpu_rising", "cpu", "info", "CPU 使用率持续上升",
			fmt.Sprintf("近期 CPU 使用率从 %.1f%% 上升到 %.1f%%（+%.1f 个百分点）。", firstCPU, lastCPU, lastCPU-firstCPU),
			[]string{
				fmt.Sprintf("样本数=%d ts_range=[%d,%d]", len(samples), samples[0].TS, samples[len(samples)-1].TS),
				fmt.Sprintf("前段均值=%.1f%% 后段均值=%.1f%%", firstCPU, lastCPU),
			}, nil,
			[]string{"若为持续增长而非周期性峰值，关注潜在泄漏或负载增长。"}))
	}
	if firstMemN > 0 && lastMemN > 0 && lastMem-firstMem >= diagMemTrendRisePct {
		out = append(out, baseFindingWithAdvice("trend_mem_rising", "memory", "info", "内存使用率持续上升",
			fmt.Sprintf("近期内存使用率从 %.1f%% 上升到 %.1f%%（+%.1f 个百分点）。", firstMem, lastMem, lastMem-firstMem),
			[]string{
				fmt.Sprintf("样本数=%d ts_range=[%d,%d]", len(samples), samples[0].TS, samples[len(samples)-1].TS),
				fmt.Sprintf("前段均值=%.1f%% 后段均值=%.1f%%", firstMem, lastMem),
			}, nil,
			[]string{"持续爬升通常指向内存泄漏，建议对比进程级 RSS 变化。"}))
	}
	return out
}

func avgCPUPct(samples []HostMetricSample) float64 {
	if len(samples) == 0 {
		return 0
	}
	sum := 0.0
	for _, s := range samples {
		sum += s.CPUPct
	}
	return sum / float64(len(samples))
}

// avgMemPctCollected averages MemUsedPct over samples that actually carry a
// memory total (MemTotalBytes > 0). Samples with an unknown total are dropped
// because their MemUsedPct is always 0; returning the count lets callers tell
// "uncollected" apart from a genuine 0% usage.
func avgMemPctCollected(samples []HostMetricSample) (float64, int) {
	sum := 0.0
	n := 0
	for _, s := range samples {
		if s.MemTotalBytes == 0 {
			continue
		}
		sum += s.MemUsedPct
		n++
	}
	if n == 0 {
		return 0, 0
	}
	return sum / float64(n), n
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func webSvcFinding(id, severity, title, summary string, evidence, suggestions []string) protocol.DiagFinding {
	return baseFindingWithAdvice(id, "web_service", severity, title, summary, evidence, nil, suggestions)
}

// baseFinding builds a core finding without culprits/suggestions; callers that
// need them either assign the fields directly or use baseFindingWithAdvice.
func baseFinding(id, category, severity, title, summary string, evidence []string) protocol.DiagFinding {
	return baseFindingWithAdvice(id, category, severity, title, summary, evidence, nil, nil)
}

// baseFindingWithAdvice builds a finding with culprits and suggestions attached,
// normalizing nil slices to empty slices so JSON never emits null for array fields.
func baseFindingWithAdvice(id, category, severity, title, summary string, evidence, culprits, suggestions []string) protocol.DiagFinding {
	if evidence == nil {
		evidence = []string{}
	}
	if culprits == nil {
		culprits = []string{}
	}
	if suggestions == nil {
		suggestions = []string{}
	}
	return protocol.DiagFinding{
		ID:          id,
		Category:    category,
		Severity:    severity,
		Title:       title,
		Summary:     summary,
		Evidence:    evidence,
		Culprits:    culprits,
		Suggestions: suggestions,
	}
}

func hasAnomaly(c protocol.CoreCPUStat, name string) bool {
	for _, a := range c.Anomalies {
		if a == name {
			return true
		}
	}
	return false
}

func findSoftirqCore(d *protocol.SoftirqDelta, coreID string) *protocol.SoftirqCoreStat {
	for i := range d.PerCore {
		if d.PerCore[i].CoreID == coreID {
			return &d.PerCore[i]
		}
	}
	return nil
}

func coresList(cores []protocol.CoreCPUStat) string {
	ids := make([]string, 0, len(cores))
	for _, c := range cores {
		ids = append(ids, c.CoreID)
	}
	return "核心: " + strings.Join(ids, ", ")
}

func dStateList(procs []protocol.ProcessPerfItem) string {
	parts := make([]string, 0, len(procs))
	for _, p := range procs {
		wchan := orUnknown(p.Wchan)
		parts = append(parts, fmt.Sprintf("%s pid=%d unit=%s wchan=%s", p.Command, p.Pid, orUnknown(p.Unit), wchan))
	}
	return "D 状态进程: " + strings.Join(parts, "; ")
}

func topIOProcesses(procs []protocol.ProcessPerfItem, n int) []protocol.ProcessPerfItem {
	sorted := make([]protocol.ProcessPerfItem, len(procs))
	copy(sorted, procs)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].ReadBps+sorted[i].WriteBps > sorted[j].ReadBps+sorted[j].WriteBps
	})
	if len(sorted) > n {
		sorted = sorted[:n]
	}
	return sorted
}

func topProcessList(procs []protocol.ProcessPerfItem, n int) []string {
	sorted := make([]protocol.ProcessPerfItem, len(procs))
	copy(sorted, procs)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].CPUPct > sorted[j].CPUPct })
	if len(sorted) > n {
		sorted = sorted[:n]
	}
	out := make([]string, 0, len(sorted))
	for _, p := range sorted {
		out = append(out, fmt.Sprintf("%s pid=%d unit=%s cpu=%.1f%%", p.Command, p.Pid, orUnknown(p.Unit), p.CPUPct))
	}
	return out
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

func orNoneEmpty(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}
