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
//   - 计数器复位/网关重启（当前窗口累计低于基线）不得制造伪骤升。

import (
	"fmt"
	"sort"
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
	// diagAIGatewayPollSec AI 轮询周期，用于窗口覆盖率期望值。
	diagAIGatewayPollSec = int64(15)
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
type aiAccelHit struct {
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
	if ev.CurrentRequests < diagAIGatewayMinWindowReqs || ev.BaselineRequests < diagAIGatewayMinWindowReqs {
		return false, ""
	}
	if ev.CurrentErrors > ev.CurrentRequests || ev.BaselineErrors > ev.BaselineRequests {
		return false, "" // 计数不自洽，不评估
	}
	if ev.CurrentRequests < ev.BaselineRequests {
		return false, "" // 累计计数器复位/网关重启：绝不制造伪骤升
	}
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
		var hits []aiAccelHit
		seenDev := make(map[string]bool)
		var devLabels []string
		for _, a := range input.Accelerators {
			if input.NodeID != "" && a.NodeID != input.NodeID {
				continue
			}
			if a.Timestamp < ev.FromUnix-diagAIAccelProximitySec || a.Timestamp > ev.ToUnix+diagAIAccelProximitySec {
				continue
			}
			label := aiAccelLabel(a.Vendor, a.Index, a.Name)
			hit := aiAccelHit{label: label, timestamp: a.Timestamp, tempC: a.TempC, memUsedMB: a.MemUsedMB, memTotalMB: a.MemTotalMB}
			if pct, ok := aiAccelVRAMPct(a.MemUsedMB, a.MemTotalMB); ok {
				hit.hasVRAM = true
				hit.vramPct = pct
				if pct >= diagAIAccelVRAMPressurePct {
					hits = append(hits, hit)
				}
			}
			if a.TempC >= diagAIAccelTempCHigh {
				hit.hot = true
				hits = append(hits, hit)
			}
			if !seenDev[label] {
				seenDev[label] = true
				devLabels = append(devLabels, label)
			}
		}
		if len(hits) < diagAIAccelMinReadings {
			continue
		}
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].timestamp < hits[j].timestamp })

		hasVRAM, hasTemp := false, false
		var devEvidence []string
		for _, h := range hits {
			if h.hasVRAM && h.vramPct >= diagAIAccelVRAMPressurePct {
				hasVRAM = true
			}
			if h.hot {
				hasTemp = true
			}
		}
		// 去重后按设备输出证据行（显存 + 温度各一行，最多 4 行）。
		shown := make(map[string]bool)
		for _, h := range hits {
			if h.hasVRAM && h.vramPct >= diagAIAccelVRAMPressurePct && !shown["v:"+h.label] {
				shown["v:"+h.label] = true
				devEvidence = append(devEvidence, fmt.Sprintf("%s 显存 %d/%d MiB（%.1f%%）", h.label, h.memUsedMB, h.memTotalMB, h.vramPct))
			}
			if h.hot && !shown["t:"+h.label] {
				shown["t:"+h.label] = true
				devEvidence = append(devEvidence, fmt.Sprintf("%s 温度 %.1f°C", h.label, h.tempC))
			}
			if len(devEvidence) >= 4 {
				break
			}
		}

		// 告警事件佐证：仅 temp_high 且同期确有加速卡实测高温读数时才引用；
		// 通用 CPU/主板温度事件绝不单独确立加速卡过热。
		var alertEvidence []string
		if hasTemp {
			for _, e := range input.RecentAlertEvents {
				if e.NodeID != "" && e.NodeID != input.NodeID {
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
		condText := []string{}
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

		f := baseFindingWithAdvice("ai_gateway_accelerator_pressure:"+ev.ServiceID, "ai", severity,
			"AI 网关错误率骤升与加速卡资源压力同时出现", summary, evidence, culprits,
			[]string{
				"检查推理实例并发量、KV Cache 配置与显存余量",
				"检查 Decode 后端健康和网关失败请求",
				"检查加速卡散热及温度变化趋势",
			})
		out = append(out, f)
	}
	return out
}

// ---------------------------------------------------------------------------
// 网关窗口聚合（复用 S1 AI 历史 Fine 层累计计数）
// ---------------------------------------------------------------------------

// aiGatewayWinAgg 是一个时间窗口内网关累计计数的增量聚合。
type aiGatewayWinAgg struct {
	requests uint64
	errors   uint64
	samples  int
	valid    int
	lastT    int64
}

// aiFoldGatewayWindow 折叠 [from, to) 内的 Fine 采样：请求/错误取窗口内首末累计值
// 之差；计数器在窗口内复位（末值 < 首值）时取末值单独作为增量（新计数器 alone）。
func aiFoldGatewayWindow(samples []aiHistSample, from, to int64) aiGatewayWinAgg {
	var agg aiGatewayWinAgg
	var firstReq, lastReq, firstErr, lastErr float64
	have := false
	for _, s := range samples {
		if s.T < from || s.T >= to {
			continue
		}
		agg.samples++
		if s.Gap {
			continue
		}
		agg.valid++
		if s.ReqT <= 0 && s.ErrT <= 0 {
			continue
		}
		if !have {
			firstReq, firstErr, have = s.ReqT, s.ErrT, true
		}
		lastReq, lastErr = s.ReqT, s.ErrT
		agg.lastT = s.T
	}
	if have {
		if lastReq >= firstReq {
			agg.requests = uint64(lastReq - firstReq)
		} else {
			agg.requests = uint64(lastReq)
		}
		if lastErr >= firstErr {
			agg.errors = uint64(lastErr - firstErr)
		} else {
			agg.errors = uint64(lastErr)
		}
	}
	return agg
}

// aiGatewayEvidenceForNode 为节点上所有上报过网关累计计数的服务构造当前/基线
// 5 分钟窗口证据。now 为注入的当前 Unix 秒。
func (s *aiHistoryStore) aiGatewayEvidenceForNode(nodeID string, now int64) []aiGatewayEvidence {
	if s == nil || nodeID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	curFrom := now - diagAIGatewayWindowSec
	baseFrom := now - 2*diagAIGatewayWindowSec
	expected := float64(diagAIGatewayWindowSec / diagAIGatewayPollSec)
	var out []aiGatewayEvidence
	for _, se := range s.data {
		if se == nil || se.NodeID != nodeID {
			continue
		}
		cur := aiFoldGatewayWindow(se.Fine, curFrom, now)
		base := aiFoldGatewayWindow(se.Fine, baseFrom, curFrom)
		if cur.requests == 0 && base.requests == 0 {
			continue
		}
		ev := aiGatewayEvidence{
			NodeID:           nodeID,
			ServiceID:        se.RecordID,
			ServiceName:      se.Name,
			CurrentRequests:  cur.requests,
			CurrentErrors:    cur.errors,
			BaselineRequests: base.requests,
			BaselineErrors:   base.errors,
			FromUnix:         curFrom,
			ToUnix:           now,
			LastSampleUnix:   cur.lastT,
		}
		if cur.requests > 0 {
			ev.CurrentRatePct = 100 * float64(cur.errors) / float64(cur.requests)
		}
		if base.requests > 0 {
			ev.BaselineRatePct = 100 * float64(base.errors) / float64(base.requests)
		}
		if expected > 0 {
			ev.CoveragePct = float64(cur.samples) / expected * 100
			if ev.CoveragePct > 100 {
				ev.CoveragePct = 100
			}
		}
		out = append(out, ev)
	}
	return out
}
