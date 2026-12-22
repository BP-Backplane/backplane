package master

// S5 · AI 网关错误率骤升 × 加速卡资源压力关联诊断（纯函数，注入时钟）。
//
// 输入证据由调用方（perf_analysis.go）从持久化 AI 历史（网关请求/错误累计计数的
// 5 分钟窗口聚合）与 Master 侧加速卡观测环（ai_accelerator_history.go）预先准备好，
// DiagnosePerformance 本身不做任何 I/O、不读时钟、不访问 store。
//
// 语义红线：
//   - 只表达时间关联（temporal association），绝不宣称因果：网关错误也可能来自
//     拒绝请求、远端后端、网络或无关应用故障；
//   - 显存压力只用真实 MemUsedMB/MemTotalMB 计算，UtilMem（显存控制器活动率）
//     绝不是 VRAM 容量利用率的替身；
//   - 通用 CPU/主板温度告警事件不能单独确立加速卡过热：temp_high 事件只能作为
//     「同期加速卡实测温度同样偏高」时的佐证；
//   - 计数器复位/网关重启在采样归档时处理（aiGatewaySampleDelta 把复位区间标记为
//     无网关观测并排除出增量），窗口聚合直接复用 S1 共享实现，诊断侧绝不再做
//     首末累计差分，也绝不把「当前窗口流量低于基线」误判为计数器复位。

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// S5 阈值（命名常量，测试用注入时钟验证）。
const (
	// diagAIGatewayWindowSec 当前网关错误率窗口长度（最近 5 分钟），基线为再往前 5 分钟。
	diagAIGatewayWindowSec = int64(300)
	// diagAIGatewayMinWindowReqs 单窗口最小请求数（流量不足不评估）。
	diagAIGatewayMinWindowReqs = uint64(20)
	// diagAIGatewayMinCoveragePct 当前窗口最小采样覆盖率（%）。
	diagAIGatewayMinCoveragePct = 60.0
	// diagAIGatewaySpikeRatePct 当前窗口错误率至少 5%。
	diagAIGatewaySpikeRatePct = 5.0
	// diagAIGatewaySpikeRisePP 相对基线的绝对增幅至少 3 个百分点。
	diagAIGatewaySpikeRisePP = 3.0
	// diagAIGatewaySpikeRelMult 相对增幅至少 2×基线（基线 <1% 时豁免倍数条件）。
	diagAIGatewaySpikeRelMult     = 2.0
	diagAIGatewayBaselineQuietPct = 1.0
	// diagAIGatewaySevereRatePct 严重骤升阈值：当前错误率 >= 20% 且双资源条件同时成立 → critical。
	diagAIGatewaySevereRatePct = 20.0
	// diagAIAccelVRAMPressurePct 显存压力阈值（%）。
	diagAIAccelVRAMPressurePct = 90.0
	// diagAIAccelTempCHigh 加速卡温度阈值（°C）。
	diagAIAccelTempCHigh = 85.0
	// diagAIAccelProximitySec 加速卡观测与骤升证据的时间邻近窗口（±2 分钟）。
	diagAIAccelProximitySec = int64(120)
	// diagAIAccelMinReadings 确立关联所需的最少异常加速卡读数（不同样本/条件命中数）。
	diagAIAccelMinReadings = 2
)

// aiGatewayEvidence 是一个 AI 网关服务的 5 分钟窗口错误率证据（由 aiHistoryStore
// 的 Fine 层累计计数聚合而来，见 aiGatewayEvidenceForNode）。
type aiGatewayEvidence struct {
	NodeID           string
	ServiceID        string
	ServiceName      string
	CurrentRequests  uint64
	CurrentErrors    uint64
	BaselineRequests uint64
	BaselineErrors   uint64
	CurrentRatePct   float64
	BaselineRatePct  float64
	FromUnix         int64
	ToUnix           int64
	LastSampleUnix   int64
	CoveragePct      float64
	// BaselineCoveragePct 基线窗口的网关有效采样覆盖率（%），与当前窗口独立判定。
	BaselineCoveragePct float64
}

// acceleratorEvidence 是一张加速卡在某一时刻的真实观测（显存 + 温度）。
type acceleratorEvidence struct {
	NodeID     string
	Vendor     string
	BDF        string
	Index      int
	Name       string
	Timestamp  int64
	MemUsedMB  uint64
	MemTotalMB uint64
	TempC      float64
}

// aiAccelHit 是一条命中的异常加速卡读数（同一观测可同时命中显存与温度）。
// devKey 为稳定设备身份（与观测环 aiAccelDeviceKey 同口径：vendor|BDF，缺 BDF
// 回退 vendor|#index），label 仅用于展示（P1-20）。
type aiAccelHit struct {
	devKey     string
	label      string
	timestamp  int64
	vramPct    float64 // hasVRAM=false 时忽略
	hasVRAM    bool
	memUsedMB  uint64
	memTotalMB uint64
	tempC      float64
	hot        bool
}

// aiGatewayErrorSpike 判定当前窗口相对基线窗口是否构成错误率骤升。
// 返回 (是否骤升, 人类可读的骤升描述)。
func aiGatewayErrorSpike(ev aiGatewayEvidence, now int64) (bool, string) {
	if ev.ToUnix <= 0 || ev.ToUnix > now || ev.ToUnix < now-diagAIGatewayWindowSec {
		return false, ""
	}
	if ev.CoveragePct < diagAIGatewayMinCoveragePct {
		return false, ""
	}
	// 基线窗口覆盖率独立强制（P1-19）：基线不可信时骤升判定无意义。
	if ev.BaselineCoveragePct < diagAIGatewayMinCoveragePct {
		return false, ""
	}
	if ev.CurrentRequests < diagAIGatewayMinWindowReqs || ev.BaselineRequests < diagAIGatewayMinWindowReqs {
		return false, ""
	}
	if ev.CurrentErrors > ev.CurrentRequests || ev.BaselineErrors > ev.BaselineRequests {
		return false, "" // 计数不自洽，不评估
	}
	// 注意：绝不把「当前窗口请求数低于基线」当作计数器复位拒绝（P1-19）：
	// 窗口增量已在采样归档时做过复位处理（aiGatewaySampleDelta），流量自然
	// 下降（如 200 → 100 请求）是有效比较，必须参与骤升判定。
	curRate := 100 * float64(ev.CurrentErrors) / float64(ev.CurrentRequests)
	baseRate := 100 * float64(ev.BaselineErrors) / float64(ev.BaselineRequests)
	if curRate < diagAIGatewaySpikeRatePct {
		return false, ""
	}
	rise := curRate - baseRate
	if rise < diagAIGatewaySpikeRisePP {
		return false, ""
	}
	if !(curRate >= diagAIGatewaySpikeRelMult*baseRate || baseRate < diagAIGatewayBaselineQuietPct) {
		return false, ""
	}
	return true, fmt.Sprintf("错误率从 %.1f%% 上升至 %.1f%%（+%.1f 个百分点）", baseRate, curRate, rise)
}

// aiAccelVRAMPct 用真实显存观测计算容量利用率；总量为零或 used>total（数据不一致）
// 时返回 ok=false，调用方必须跳过该读数（绝不除零、绝不把 UtilMem 当替身）。
func aiAccelVRAMPct(memUsedMB, memTotalMB uint64) (float64, bool) {
	if memTotalMB == 0 || memUsedMB > memTotalMB {
		return 0, false
	}
	return 100 * float64(memUsedMB) / float64(memTotalMB), true
}

// aiAccelLabel 生成人类可读的加速卡标签（与前端/告警文案一致的 Ascend/NVIDIA 风格）。
func aiAccelLabel(vendor string, index int, name string) string {
	switch strings.ToLower(strings.TrimSpace(vendor)) {
	case "huawei":
		return fmt.Sprintf("Ascend NPU #%d", index)
	case "nvidia":
		return fmt.Sprintf("NVIDIA GPU #%d", index)
	case "metax":
		return fmt.Sprintf("MetaX GPU #%d", index)
	case "amd":
		return fmt.Sprintf("AMD GPU #%d", index)
	}
	if n := strings.TrimSpace(name); n != "" {
		return n
	}
	return fmt.Sprintf("加速卡 #%d", index)
}

// diagnoseAIGatewayCorrelation 对每个受影响网关服务产出至多一条关联 finding。
func diagnoseAIGatewayCorrelation(input DiagnoseInput) []protocol.DiagFinding {
	if len(input.AIGateways) == 0 {
		return nil
	}
	var out []protocol.DiagFinding
	for _, ev := range input.AIGateways {
		if ev.NodeID != "" && ev.NodeID != input.NodeID {
			continue // 证据必须属于被诊断节点
		}
		spike, spikeDetail := aiGatewayErrorSpike(ev, input.NowUnix)
		if !spike {
			continue
		}
		// 骤升窗口 ±2 分钟内的同节点加速卡观测。
		// P1-20：观测去重与设备聚合使用稳定设备身份（与观测环 aiAccelDeviceKey
		// 同口径：优先 node/vendor/BDF，缺 BDF 回退 node/vendor/index），展示标签
		// 仅用于呈现；同一观测同时命中显存与温度只计一条样本；设备只收录确有异常
		// 命中的设备，健康设备绝不进入 finding。
		var hits []aiAccelHit
		seenObs := make(map[string]bool)
		for _, a := range input.Accelerators {
			if input.NodeID != "" && a.NodeID != input.NodeID {
				continue
			}
			if a.Timestamp < ev.FromUnix-diagAIAccelProximitySec || a.Timestamp > ev.ToUnix+diagAIAccelProximitySec {
				continue
			}
			hot := a.TempC >= diagAIAccelTempCHigh
			hasVRAMHit := false
			vramPct := 0.0
			if pct, ok := aiAccelVRAMPct(a.MemUsedMB, a.MemTotalMB); ok && pct >= diagAIAccelVRAMPressurePct {
				hasVRAMHit = true
				vramPct = pct
			}
			if !hasVRAMHit && !hot {
				continue // 健康观测不参与计数与标签
			}
			devKey := aiAccelDeviceKey(protocol.GPUDynamicMetric{Vendor: a.Vendor, BDF: a.BDF, Index: a.Index})
			label := aiAccelLabel(a.Vendor, a.Index, a.Name)
			obsKey := devKey + "|" + strconv.FormatInt(a.Timestamp, 10)
			if seenObs[obsKey] {
				continue
			}
			seenObs[obsKey] = true
			hits = append(hits, aiAccelHit{
				devKey: devKey, label: label, timestamp: a.Timestamp, vramPct: vramPct, hasVRAM: hasVRAMHit,
				memUsedMB: a.MemUsedMB, memTotalMB: a.MemTotalMB, tempC: a.TempC, hot: hot,
			})
		}
		if len(hits) < diagAIAccelMinReadings {
			continue
		}
		f := aiGatewayCoverageFinding(ev, spikeDetail, hits, input.NodeID, input.RecentAlertEvents)
		out = append(out, f)
	}
	return out
}

func aiGatewayCoverageFinding(ev aiGatewayEvidence, spikeDetail string, hits []aiAccelHit, nodeID string, recentAlerts []AlertEvent) protocol.DiagFinding {
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].timestamp < hits[j].timestamp })

	hasVRAM, hasTemp := false, false
	for _, h := range hits {
		if h.hasVRAM && h.vramPct >= diagAIAccelVRAMPressurePct {
			hasVRAM = true
		}
		if h.hot {
			hasTemp = true
		}
	}
	devLabel := make(map[string]string, len(hits))
	var devLabels []string
	labelSeen := make(map[string]bool)
	for _, h := range hits {
		if _, ok := devLabel[h.devKey]; !ok {
			devLabel[h.devKey] = h.label
			if !labelSeen[h.label] {
				labelSeen[h.label] = true
				devLabels = append(devLabels, h.label)
			}
		}
	}
	var devEvidence []string
	shown := make(map[string]bool)
	for _, h := range hits {
		label := devLabel[h.devKey]
		if h.hasVRAM && h.vramPct >= diagAIAccelVRAMPressurePct && !shown["v:"+h.devKey] {
			shown["v:"+h.devKey] = true
			devEvidence = append(devEvidence, fmt.Sprintf("%s 显存 %d/%d MiB（%.1f%%）", label, h.memUsedMB, h.memTotalMB, h.vramPct))
		}
		if h.hot && !shown["t:"+h.devKey] {
			shown["t:"+h.devKey] = true
			devEvidence = append(devEvidence, fmt.Sprintf("%s 温度 %.1f°C", label, h.tempC))
		}
		if len(devEvidence) >= 4 {
			break
		}
	}

	var alertEvidence []string
	if hasTemp {
		for _, e := range recentAlerts {
			if e.NodeID != "" && e.NodeID != nodeID {
				continue
			}
			if e.RuleType != AlertTypeTempHigh {
				continue
			}
			recent := e.Status == AlertStatusFiring || e.Status == AlertStatusAcked ||
				(e.ResolvedAtUnix != nil && *e.ResolvedAtUnix >= ev.FromUnix-diagAIAccelProximitySec)
			if !recent {
				continue
			}
			alertEvidence = append(alertEvidence, fmt.Sprintf("告警事件 %s（%s）佐证同期加速卡高温", e.ID, e.Title))
			if len(alertEvidence) >= 2 {
				break
			}
		}
	}

	severity := "warning"
	curRate := 100 * float64(ev.CurrentErrors) / float64(ev.CurrentRequests)
	if hasVRAM && hasTemp && curRate >= diagAIGatewaySevereRatePct {
		severity = "critical"
	}
	svcName := ev.ServiceName
	if svcName == "" {
		svcName = ev.ServiceID
	}
	var condText []string
	if hasVRAM {
		condText = append(condText, "显存压力")
	}
	if hasTemp {
		condText = append(condText, "高温")
	}
	summary := fmt.Sprintf("最近 5 分钟 %s %s；同期同节点 %s 出现%s。节点级时间关联（无服务-卡映射），不必然因果。",
		svcName, spikeDetail, strings.Join(devLabels, "、"), strings.Join(condText, "与"))

	evidence := []string{
		fmt.Sprintf("当前窗口 %d/%d 次请求失败（错误率 %.1f%%，覆盖率 %.0f%%）",
			ev.CurrentErrors, ev.CurrentRequests, curRate, ev.CoveragePct),
		fmt.Sprintf("基线窗口 %d/%d 次请求失败（错误率 %.1f%%）",
			ev.BaselineErrors, ev.BaselineRequests, 100*float64(ev.BaselineErrors)/float64(ev.BaselineRequests)),
	}
	evidence = append(evidence, devEvidence...)
	evidence = append(evidence, "节点级关联：无服务到加速卡映射，仅同节点时间窗口重叠")
	evidence = append(evidence, alertEvidence...)

	culprits := []string{svcName}
	culprits = append(culprits, devLabels...)

	return baseFindingWithAdvice("ai_gateway_accelerator_pressure:"+ev.ServiceID, "ai", severity,
		"AI 网关错误率骤升与加速卡资源压力同时出现", summary, evidence, culprits,
		[]string{
			"检查推理实例并发量、KV Cache 配置与显存余量",
			"检查 Decode 后端健康和网关失败请求",
			"检查加速卡散热及温度变化趋势",
		})
}

// ---------------------------------------------------------------------------
// 网关窗口聚合（复用 S1 共享实现：gatewayWindowAggs → aggregateWindow →
// collectTieredSamples 无损分层 + 采样期复位处理 aiGatewaySampleDelta）
// ---------------------------------------------------------------------------

// aiGatewayCoveragePct 网关有效采样覆盖率：gwValid 为窗口内网关有效采样数
// （缺失/gap/复位区间不计入），expected 为窗口期望采样数。上限 100%。
func aiGatewayCoveragePct(gwValid int, expected float64) float64 {
	if expected <= 0 {
		return 0
	}
	pct := float64(gwValid) / expected * 100
	if pct > 100 {
		pct = 100
	}
	return pct
}

// diagAIGatewayDefaultCadenceSec 是窗口内仅有一条归档采样时的回退节奏（秒）。
// 单采样没有任何节奏证据，绝不可视为覆盖整个窗口（否则恒得 100% 覆盖率，
// P1-19 R4）；按默认 AI 轮询间隔（DefaultSystemSettings.AIPollIntervalSec 默认
// 15s）折算期望采样数：5 分钟窗口单采样覆盖率仅 ~5%，无法通过 60% 门槛。
const diagAIGatewayDefaultCadenceSec = float64(15)

// diagAIGatewayCadenceJitterLo/Hi 是节奏段内抖动带相对段锚定（段首）节奏的
// 下/上界（P1-19 R6）：段内间隔须落在锚定节奏的 [0.75×, 1.25×] 内才算同一
// 节奏段。完整的 2× 节奏台阶（15s→30s）超出抖动带必须分段，各段按自身节奏
// 折算；锚定比较（而非相邻比较）同时阻止传递性渐进漂移把不同节奏并入一段。
const (
	diagAIGatewayCadenceJitterLo = 0.75
	diagAIGatewayCadenceJitterHi = 1.25
)

// aiWindowExpectedSamples 从窗口 [from, to) 自身的归档采样估算期望采样数
// （P1-19 R4：分段/时间加权，取代单一全局中位间隔；R5：节奏段须有重复证据，
// 孤立中断间隔绝不重定义局部节奏；R6：完整 2× 节奏台阶分段，锚定比较阻止
// 传递性漂移）。当前窗口与基线窗口的期望值各自由本窗口历史节奏推算，绝不用
// 当前 pollInterval 套两个窗口。
//
//   - 与段锚定（段首）节奏相差 ±25% 以内的连续间隔构成节奏段（独立重复证据），
//     段节奏 c 为段内间隔的中位数；每个间隔按 g/c 折算。混合节奏满采样窗口
//     （如 60s→15s 过渡）各段按自身节奏计，覆盖率 ~100%，不再被全局中位数
//     错误压低；完整 2× 节奏台阶（15s→30s）超出抖动带必须分段，锚定比较也
//     阻止传递性渐进漂移把不同节奏并入一段（P1-19 R6）；
//   - 缺失轮询（轮询丢失产生的合并间隔）使 g 超出本段节奏 c，超出部分按比例
//     抬高期望采样数，覆盖率随之下降；
//   - 孤立间隔（前后相邻间隔比值 >2，无重复证据，如 15s 节奏中的一次 225s
//     监控中断）回退为相邻间隔中位数（窗口边界单侧邻居即该邻居）；窗口内仅
//     一个间隔时无任何邻居，回退 diagAIGatewayDefaultCadenceSec。孤立大间隔
//     因此按既定节奏折算为多个缺失轮询，而不是自成一档节奏；
//   - 窗口首尾未被采样覆盖的时间按边界间隔的节奏折算进期望；
//   - 期望值绝不低于窗口内归档采样数（P1-19 R7）：每条归档采样都是一次真实
//     轮询机会（无论有效与否），而抖动带内的间隔（如 [12,15]、[18,15]）按段
//     节奏折算 g/c 可以全部 <1，使分段总和低于采样数，把覆盖率分母压小、
//     虚增覆盖率越过 60% 门槛；
//   - 期望值还绝不低于离散轮询机会数 = 归档采样数 + 缺失轮询数（P1-19 R8，
//     反例 C）：内部间隔超出本段节奏（g > 1.25×c）时按 round(g/c)-1 折算缺失
//     轮询，窗口首/尾缺口超出边界节奏时按 floor(gap/c) 折算。孤立大间隔的
//     分段折算可以把分母压到真实机会数之下（如 11 条归档 + 1 次缺失内部轮询
//     折成 11.5），离散机会数阻止该虚增；
//   - 窗口 [from, to) 半开，from 本身是含首的轮询槽位（P1-19 反例 D）：首条
//     观测在 from+lead 且 lead >= 边界节奏 c 时，from 槽位已完整错过，按
//     floor(lead/c) 折算前导缺失轮询（lead 恰为 c 时缺 1 次）。尾部 to 为排他
//     边界，缺失槽位判定相位感知且锚定重复时序证据（P1-19 反例 E/F/G/H/I）：
//     尾部节奏 run 有重复证据（n >= 3 或 run 自身 >= 2 个样本）时重建相位网格
//     （run 相位 p 取 run 内全部样本 (ts-from) mod c 的下中位数，相位聚在
//     0/c-1 两侧时先映射 >c/2 为 v-c 再取下中位、回绕 [0, c)；完成时间戳只
//     会延迟不会提前，相位在 p/p+1 对半分取下中位 p，避免上中位把整条网格
//     前移 1s 丢掉调度槽位，P1-19 R15 反例 J），网格锚 k：相位紧聚（span <=
//     c/4）时 floor((lastTS-(from+p))/c) 保证 gridLast <= lastTS（R20-P1-03：
//     14s 相位 5 末条晚 7s，round 锚到下一槽位 299 > 292 把缺失槽位当作已观测）；
//     末条孤立迟到（runStart == n-1，前段 run 重建相位）时无论相位是否紧聚一律
//     floor，ts[n-1] 是 >= 调度槽位的孤立迟到完成，round 前移同样丢槽位
//     （R21-P1-09：散布相位 round(20.5)=21 锚 299 > 292）；尾部 run 分支相位
//     散布回退下中位偏移时保持 round；gridLast = from+p+k×c），对严格落在
//     (gridLast, to) 内的全部调度槽位逐个累加缺失（反例 I：27s 相位 2 尾部
//     连丢 272/299 两槽，gridLast=245 → 2 次缺失，旧实现 trail >= 1.25×c 时
//     ceil(53/27)-1=1、trail < 1.25×c 时只计 1 槽）；无 run 的孤立尾部间隔按
//     trail >= 1.25×c 取 ceil(trail/c)-1、0.75×c <= trail < 1.25×c 取单样本
//     相位网格下一槽位判定。首条观测晚完成（ts 3,27,...,270）不再把整条 run
//     锚死在首样本上；末条晚 1s（trail 恰为 c）与晚 2s（trail=26 < c=27，反例
//     H：有界抖动可把末条观测推到节奏阈值两侧）同样经相位网格判定。
//   - 单采样无节奏证据：回退 diagAIGatewayDefaultCadenceSec；无采样返回 0
//     （覆盖率记 0）。
func aiWindowExpectedSamples(samples []aiHistSample, from, to int64) float64 {
	ts := make([]int64, 0, len(samples))
	for _, smp := range samples {
		if smp.T >= from && smp.T < to {
			ts = append(ts, smp.T)
		}
	}
	w := float64(to - from)
	switch len(ts) {
	case 0:
		return 0
	case 1:
		return w / diagAIGatewayDefaultCadenceSec
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i] < ts[j] })
	n := len(ts)
	gaps := make([]float64, n-1)
	for i := 0; i < n-1; i++ {
		gaps[i] = float64(ts[i+1] - ts[i])
	}
	gapCad := aiSegmentGapCadences(gaps)

	expected := 0.0
	for i := range gaps {
		expected += gaps[i] / gapCad[i]
	}
	if lead := float64(ts[0] - from); lead > 0 {
		expected += lead / gapCad[0]
	}
	if trail := float64(to - ts[n-1]); trail > 0 {
		expected += trail / gapCad[n-2]
	}
	// Every archived sample represents a real poll opportunity; also account for
	// discrete missed polls across interior, leading, and trailing intervals.
	if obsFloor := float64(n); expected < obsFloor {
		expected = obsFloor
	}
	missed := aiCountInteriorMissedPolls(gaps, gapCad)
	if lead := float64(ts[0] - from); lead > 0 && gapCad[0] > 0 && lead >= gapCad[0] {
		missed += math.Floor(lead / gapCad[0])
	}
	missed += aiCountTrailingMissedPolls(ts, gaps, gapCad, from, to)
	if opp := float64(n) + missed; expected < opp {
		expected = opp
	}
	return expected
}

// aiSegmentGapCadences estimates per-gap cadence by grouping consecutive gaps
// within ±25% of each segment's anchor (preventing gradual drift from merging
// step changes) and taking the segment median; isolated gaps fall back to
// adjacent-gap medians or the default cadence.
func aiSegmentGapCadences(gaps []float64) []float64 {
	m := len(gaps)
	gapCad := make([]float64, m)
	for i := 0; i < m; {
		j := i
		anchor := gaps[i]
		for j+1 < m &&
			gaps[j+1] >= anchor*diagAIGatewayCadenceJitterLo &&
			gaps[j+1] <= anchor*diagAIGatewayCadenceJitterHi {
			j++
		}
		if i == j {
			nb := make([]float64, 0, 2)
			if i > 0 {
				nb = append(nb, gaps[i-1])
			}
			if i < m-1 {
				nb = append(nb, gaps[i+1])
			}
			if len(nb) == 0 {
				gapCad[i] = diagAIGatewayDefaultCadenceSec
			} else {
				sort.Float64s(nb)
				if c := nb[len(nb)/2]; c > 0 {
					gapCad[i] = c
				} else {
					gapCad[i] = 1
				}
			}
			i++
			continue
		}
		nb := append([]float64(nil), gaps[i:j+1]...)
		sort.Float64s(nb)
		c := nb[len(nb)/2]
		if c <= 0 {
			c = 1
		}
		for k := i; k <= j; k++ {
			gapCad[k] = c
		}
		i = j + 1
	}
	return gapCad
}

func aiCountInteriorMissedPolls(gaps, gapCad []float64) float64 {
	missed := 0.0
	for i, g := range gaps {
		c := gapCad[i]
		if c > 0 && g > c*diagAIGatewayCadenceJitterHi {
			missed += math.Max(0, math.Round(g/c)-1)
		}
	}
	return missed
}

// aiAnchorCircularPhase reconstructs the scheduled phase on Z/ciZ from observed
// completion phases. When phases cluster within ci/4 (bounded completion
// delay), the circular arc start is the exact scheduled phase (tight=true);
// otherwise it falls back to the circular-unwrapped lower median.
func aiAnchorCircularPhase(phases []float64, ci int64) (float64, bool) {
	sort.Float64s(phases)
	m := len(phases)
	cf := float64(ci)
	maxGap := -1.0
	maxGapIdx := 0
	for i := 0; i < m-1; i++ {
		if g := phases[i+1] - phases[i]; g > maxGap {
			maxGap = g
			maxGapIdx = i
		}
	}
	if g := phases[0] + cf - phases[m-1]; g > maxGap {
		maxGap = g
		maxGapIdx = m - 1
	}
	arcStart := phases[(maxGapIdx+1)%m]
	if cf-maxGap <= cf/4 {
		return arcStart, true
	}
	unwrapped := make([]float64, 0, m)
	for _, ph := range phases {
		unwrapped = append(unwrapped, math.Mod(ph-arcStart+cf, cf))
	}
	sort.Float64s(unwrapped)
	medOff := unwrapped[(len(unwrapped)-1)/2]
	return math.Mod(arcStart+medOff, cf), false
}

func aiTrailingRunBounds(n int, gaps, gapCad []float64, c float64) (runStart, prevRunStart int) {
	inBand := func(idx int) bool {
		return gapCad[idx] == c &&
			gaps[idx] >= c*diagAIGatewayCadenceJitterLo &&
			gaps[idx] <= c*diagAIGatewayCadenceJitterHi
	}
	runStart = n - 1
	for runStart > 0 && inBand(runStart-1) {
		runStart--
	}
	prevRunStart = -1
	if runStart == n-1 && n >= 3 && gapCad[runStart-1] == c {
		j := runStart - 2
		for j >= 0 && inBand(j) {
			j--
		}
		if runStart-1-j >= 2 {
			prevRunStart = j + 1
		}
	}
	return runStart, prevRunStart
}

// aiCountTrailingMissedPolls counts discrete missed poll slots in (ts[n-1], to)
// using phase-aware floor anchoring (R19-P1-03 / R20-P1-03 / R21-P1-09 / R22-P1-13)
// so delayed completions never claim future slots.
func aiCountTrailingMissedPolls(ts []int64, gaps, gapCad []float64, from, to int64) float64 {
	n := len(ts)
	trail := float64(to - ts[n-1])
	c := gapCad[n-2]
	if trail <= 0 || c <= 0 {
		return 0
	}
	ci := int64(math.Round(c))
	if ci < 1 {
		ci = 1
	}
	cf := float64(ci)
	rawPhase := func(idx int) float64 {
		return float64((ts[idx] - from) % ci)
	}
	countGridSlotsAfter := func(p float64) float64 {
		k := math.Floor((float64(ts[n-1]-from) - p) / cf)
		gridLast := float64(from) + p + k*cf
		missed := 0.0
		for slot := gridLast + cf; slot < float64(to); slot += cf {
			missed++
		}
		return missed
	}

	runStart, prevRunStart := aiTrailingRunBounds(n, gaps, gapCad, c)
	switch {
	case prevRunStart >= 0:
		phases := make([]float64, 0, runStart-prevRunStart)
		for k := prevRunStart; k <= runStart-1; k++ {
			phases = append(phases, rawPhase(k))
		}
		p, _ := aiAnchorCircularPhase(phases, ci)
		return countGridSlotsAfter(p)
	case n >= 3 || n-runStart >= 2:
		phases := make([]float64, 0, n-runStart)
		for k := runStart; k <= n-1; k++ {
			phases = append(phases, rawPhase(k))
		}
		p, _ := aiAnchorCircularPhase(phases, ci)
		return countGridSlotsAfter(p)
	case trail >= c*diagAIGatewayCadenceJitterHi:
		return math.Max(0, math.Ceil(trail/c)-1)
	case trail >= c*diagAIGatewayCadenceJitterLo:
		ph := rawPhase(n - 1)
		if ph > cf/2 {
			ph -= cf
		}
		p := math.Mod(ph, cf)
		if p < 0 {
			p += cf
		}
		k := math.Round((float64(ts[n-1]-from) - p) / cf)
		if float64(from)+p+(k+1)*cf < float64(to) {
			return 1
		}
	}
	return 0
}

// aiGatewayEvidenceForNode 为节点上所有上报过网关累计计数的服务构造当前/基线
// 5 分钟窗口证据。now 为注入的当前 Unix 秒。两个窗口的覆盖率期望值各自由本窗口
// 归档样本的历史节奏独立分段推算（aiWindowExpectedSamples：混合节奏满采样
// ~100%，缺失轮询按比例折减，单采样回退默认节奏），与当前轮询配置无关，周期
// 变更/窗口内过渡均正确处理。窗口增量与网关有效采样数完全复用 S1 告警路径的
// 共享聚合（半开区间 [from, to)，边界样本只属于当前窗口，无丢失无双计；计数器
// 复位/间隔过大/不一致区间在采样归档时已标记为无网关观测）。
func (s *aiHistoryStore) aiGatewayEvidenceForNode(nodeID string, now int64) []aiGatewayEvidence {
	if s == nil || nodeID == "" {
		return nil
	}
	curFrom := now - diagAIGatewayWindowSec
	baseFrom := now - 2*diagAIGatewayWindowSec
	curAggs := s.gatewayWindowAggs(nodeID, "", curFrom, now)
	baseAggs := s.gatewayWindowAggs(nodeID, "", baseFrom, curFrom)
	baseByKey := make(map[string]aiGatewaySvcAgg, len(baseAggs))
	for _, a := range baseAggs {
		baseByKey[a.key] = a
	}
	// 最近一条网关有效采样的时间戳（仅作参考展示，不参与判定）与各窗口独立期望采样数。
	lastT := make(map[string]int64)
	curExp := make(map[string]float64, len(curAggs))
	baseExp := make(map[string]float64, len(baseAggs))
	s.mu.Lock()
	for k, se := range s.data {
		if se.NodeID != nodeID {
			continue
		}
		curExp[k] = aiWindowExpectedSamples(se.Fine, curFrom, now)
		baseExp[k] = aiWindowExpectedSamples(se.Fine, baseFrom, curFrom)
		for i := len(se.Fine) - 1; i >= 0; i-- {
			if se.Fine[i].T >= curFrom && se.Fine[i].GatewayValid {
				lastT[k] = se.Fine[i].T
				break
			}
		}
	}
	s.mu.Unlock()
	var out []aiGatewayEvidence
	for _, cur := range curAggs {
		base := baseByKey[cur.key]
		if cur.req <= 0 && base.req <= 0 {
			continue
		}
		ev := aiGatewayEvidence{
			NodeID:           nodeID,
			ServiceID:        strings.TrimPrefix(cur.key, nodeID+"|"),
			ServiceName:      cur.name,
			CurrentRequests:  uint64(cur.req),
			CurrentErrors:    uint64(cur.errs),
			BaselineRequests: uint64(base.req),
			BaselineErrors:   uint64(base.errs),
			FromUnix:         curFrom,
			ToUnix:           now,
			LastSampleUnix:   lastT[cur.key],
		}
		if cur.req > 0 {
			ev.CurrentRatePct = 100 * cur.errs / cur.req
		}
		if base.req > 0 {
			ev.BaselineRatePct = 100 * base.errs / base.req
		}
		ev.CoveragePct = aiGatewayCoveragePct(cur.valid, curExp[cur.key])
		ev.BaselineCoveragePct = aiGatewayCoveragePct(base.valid, baseExp[cur.key])
		out = append(out, ev)
	}
	return out
}
