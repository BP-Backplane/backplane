package master

// S1 · AI 回归接入告警引擎：AI 观测源（网关错误率 / 推理性能回归）到既有
// 告警状态机的适配层。
//
// 评估生命周期（每 tick）：读启用规则 → 从 AIMonitor/history 读取新鲜节点与
// 服务身份 → 每个所需聚合只计算一次 → 释放 monitor/history 锁 → 把不可变结果
// 交给既有规则状态机。不在告警 tick 中调用 Agent 命令或 RefreshAll()。
//
// 数据可得性语义：
//   - 至少一个合格服务超阈：dataOK=true, breach=true；
//   - 全部相关服务有足够健康观测：dataOK=true, breach=false（恢复）；
//   - 无有效观测 / 网关请求不足 / 回归仅 info 级数据不足：dataOK=false（证据不足，
//     有活跃事件时保持不恢复）；
//   - 节点离线或快照陈旧：dataOK=false（保持活跃事件不恢复）。
//
// 事件身份沿用 (nodeID, ruleID)；多服务受影响时确定性选取最严重观测，Detail
// 最多列 3 个服务名并附其余数量；规则 Severity 为事件路由级别，观测回归严重度
// 记录在 Detail。受影响服务身份持久化到事件 AIServices（重启 rehydrate 保留）。

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// aiAlertProvider 抽象 AI 观测评估：按节点对启用 AI 规则产出判定结果
// （key = rule.ID）。实现在 ev.mu 临界区内被调用，内部自持 monitor/history 锁。
type aiAlertProvider interface {
	EvaluateNodeAI(nodeID string, rules []AlertRule, now time.Time) map[string]alertCheckResult
}

// aiErrorRateWindows 错误率规则窗口（与 alertValidateAIFields 一致）。
var aiErrorRateWindows = map[string]int64{
	"1m": 60, "5m": 300, "15m": 900, "30m": 1800, "1h": 3600,
}

var aiErrorRateWindowLabels = map[string]string{
	"1m": "1 分钟", "5m": "5 分钟", "15m": "15 分钟", "30m": "30 分钟", "1h": "1 小时",
}

const (
	aiAlertDefaultErrorRateThreshold = 5.0
	aiAlertDefaultMinRequests        = 20
	aiAlertMaxDetailServices         = 3
	// aiAlertServiceFreshSec 单个服务恢复证据的新鲜度上限（秒）：与节点快照
	// 新鲜度（aiSnapshotStaleLocked 90s）同口径。窗口内任意位置的旧观测
	// （如窗口起点的残留流量）不足以作为「当前服务仍在且健康」的证据
	// （P1-01 R2 case 3）。
	aiAlertServiceFreshSec = 90
	// aiAIServicesIdentityVer 受影响服务身份持久化格式版本号（R3-P1-01）：
	// Round-2 持久化显示名，Round-3 持久化稳定 history key。新版本写入的事件
	// 携带该版本号；rehydrate 对版本更低的遗留身份经 aiKeyResolver 迁移。
	aiAIServicesIdentityVer = 2
)

type aiAlertEvaluator struct {
	monitor *AIMonitor
	alerts  *AlertStore
}

func newAIAlertEvaluator(monitor *AIMonitor, alerts *AlertStore) *aiAlertEvaluator {
	return &aiAlertEvaluator{monitor: monitor, alerts: alerts}
}

// ResolveAIIdentities 把遗留持久化的显示名身份迁移为当前稳定 history key
// （R3-P1-01 / R4）：已是稳定 key（nodeID|… 格式）的身份原样保留并视为已
// 解析（不得把未带版本号的 Round-3 稳定 key 误判为未解析显示名）；显示名查
// 节点上恰好同名的序列——唯一匹配映射为该 key，多匹配展开为全部 key（恢复需
// 全部健康）；无匹配保留原名（该身份永不匹配恢复证据，事件保持 firing 直至
// 人工 ack）。返回值第二个分量报告是否全部身份已解析：启动早期历史尚不可得
// 时存在未解析显示名，评估器保留 affectedLegacy 标记，后续 tick 重试解析。
func (p *aiAlertEvaluator) ResolveAIIdentities(nodeID string, names []string) ([]string, bool) {
	out := make([]string, 0, len(names))
	allResolved := true
	for _, n := range names {
		if aiIsStableIdentity(nodeID, n) {
			out = append(out, n)
			continue
		}
		var keys []string
		if p.monitor != nil && p.monitor.history != nil {
			keys = p.monitor.history.seriesKeysByName(nodeID, n)
		}
		if len(keys) == 0 {
			out = append(out, n)
			allResolved = false
			continue
		}
		out = append(out, keys...)
	}
	return out, allResolved
}

// aiIsStableIdentity 报告身份是否为当前稳定 history key 格式（nodeID|id，
// aiServiceHistoryKey 产物；含 docker:/systemd:/manual:/pid: 前缀）。显示名
// 一般不含 "|"，即便含 "|" 也要求以 nodeID| 开头才算稳定 key。
func aiIsStableIdentity(nodeID, identity string) bool {
	prefix := nodeID + "|"
	return nodeID != "" && strings.HasPrefix(identity, prefix) && len(identity) > len(prefix)
}

// aiAllStableIdentities 报告身份集合是否全部为当前稳定 history key 格式
// （R3-P1-01 R5）：混有未解析遗留显示名时整份集合视为未完成迁移，持久化必须
// 保留遗留版本（AIServicesVer=0），使再次重启 rehydrate 仍标记 affectedLegacy
// 并继续重试解析未出现的身份。
func aiAllStableIdentities(nodeID string, identities []string) bool {
	for _, id := range identities {
		if !aiIsStableIdentity(nodeID, id) {
			return false
		}
	}
	return true
}

func (p *aiAlertEvaluator) EvaluateNodeAI(nodeID string, rules []AlertRule, now time.Time) map[string]alertCheckResult {
	out := make(map[string]alertCheckResult, len(rules))
	for _, rule := range rules {
		switch rule.Type {
		case AlertTypeAIErrorRateHigh:
			out[rule.ID] = p.evalErrorRate(rule, nodeID, now)
		case AlertTypeAIRegression:
			out[rule.ID] = p.evalRegression(rule, nodeID, now)
		}
	}
	return out
}

// nodeAIFresh 节点 AI 快照是否新鲜（最近一次成功采集在 90s 内）。
func (p *aiAlertEvaluator) nodeAIFresh(nodeID string, nowUnix int64) bool {
	if p.monitor == nil {
		return false
	}
	return p.monitor.NodeAIFresh(nodeID, nowUnix)
}

// nodeRegressionTargetsFrom 构造节点回归目标（确定性 key 排序，无 64 上限——
// 告警评估器必须覆盖全部服务，展示上限仅属于 HTTP 端点）。lastSnapGen 为节点
// 最近一次快照的单调代号（在场判定基准，P1-01 R3/R4）。
func nodeRegressionTargetsFrom(se *aiHistorySeries, lastSnapGen uint64) aiRegressionTarget {
	return aiRegressionTarget{
		key: se.Key, recordID: se.RecordID, node: se.NodeID, name: se.Name,
		updatedAt: se.UpdatedAt, lastValid: se.LastValidTS,
		lastTTFTValid: se.LastTTFTValidTS, lastTPOTValid: se.LastTPOTValidTS, lastGenValid: se.LastGenValidTS,
		lastQueueValid: se.LastQueueValidTS, lastPreemptValid: se.LastPreemptValidTS,
		present: lastSnapGen != 0 && se.LastSnapGen == lastSnapGen,
	}
}

// aiServiceMatchesFilter 报告序列是否命中规则的 service_id 精确过滤（空 = 全部）。
func aiServiceMatchesFilter(se *aiHistorySeries, serviceID string) bool {
	if serviceID == "" {
		return true
	}
	return se.RecordID == serviceID ||
		se.Key == se.NodeID+"|"+serviceID ||
		strings.HasSuffix(se.Key, "|"+serviceID)
}

// ---------------- 网关错误率 ----------------

type aiGatewaySvcAgg struct {
	key         string
	name        string
	valid       int
	req         float64
	errs        float64
	updatedAt   int64 // 序列最近一次观测时间（P1-01 R2：恢复证据新鲜度判定）
	present     bool  // 服务出现在最近一次节点快照（P1-01 R3：消失服务不得充当恢复证据）
	lastGwValid int64 // 最近一次有效网关观测时间（P1-01 R3：无网关观测轮次不推进）
}

func (p *aiAlertEvaluator) evalErrorRate(rule AlertRule, nodeID string, now time.Time) alertCheckResult {
	nowUnix := now.Unix()
	if !p.nodeAIFresh(nodeID, nowUnix) {
		return alertCheckResult{} // 节点离线/快照陈旧：保持活跃事件，不恢复
	}
	windowStr := strings.TrimSpace(rule.Window)
	if windowStr == "" {
		windowStr = "5m"
	}
	windowSec, ok := aiErrorRateWindows[windowStr]
	if !ok {
		return alertCheckResult{}
	}
	from := nowUnix - windowSec
	threshold := rule.Threshold
	if threshold <= 0 {
		threshold = aiAlertDefaultErrorRateThreshold
	}
	minReqs := rule.MinRequests
	if minReqs <= 0 {
		minReqs = aiAlertDefaultMinRequests
	}

	hist := p.monitor.history
	if hist == nil {
		return alertCheckResult{}
	}
	aggs := hist.gatewayWindowAggs(nodeID, rule.ServiceID, from, nowUnix)

	var eligible, breached []aiGatewaySvcAgg
	var totReq, totErr float64
	for _, a := range aggs {
		if a.valid <= 0 || a.req <= 0 || a.req < float64(minReqs) {
			continue // 网关无观测/流量不足：证据不足，不计入分子分母
		}
		eligible = append(eligible, a)
		totReq += a.req
		totErr += a.errs
		if a.errs*100/a.req >= threshold {
			breached = append(breached, a)
		}
	}
	if len(eligible) == 0 {
		return alertCheckResult{} // 无合格服务：证据不足（不触发也不误恢复）
	}
	// P1-01（R2/R3）：服务身份 = history key（aiServiceHistoryKey 模型），显示名
	// 仅用于 Detail。恢复证据要求：服务出现在最近一次快照（present，消失服务
	// 不得凭历史流量充当证据）且最近一次有效网关观测在 aiAlertServiceFreshSec
	// 内（无指标载荷的轮次只推进 UpdatedAt，不构成证据）。
	var healthy []string
	for _, a := range eligible {
		if a.present && a.lastGwValid > 0 && nowUnix-a.lastGwValid <= aiAlertServiceFreshSec {
			healthy = append(healthy, a.key)
		}
	}
	if len(breached) == 0 {
		// 全部健康：恢复。healthy 携带本轮全部新鲜合格服务身份（P1-01）：
		// 评估器据此核对既有活跃事件的受影响服务是否都有新鲜恢复证据。
		return alertCheckResult{dataOK: true, sampleTS: nowUnix, healthy: healthy}
	}

	// 确定性选取最严重观测：错误率降序，同率按名称升序。
	sort.SliceStable(breached, func(i, j int) bool {
		ri, rj := breached[i].errs*100/breached[i].req, breached[j].errs*100/breached[j].req
		if ri != rj {
			return ri > rj
		}
		return breached[i].name < breached[j].name
	})
	worst := breached[0]
	worstRate := worst.errs * 100 / worst.req
	label := aiErrorRateWindowLabels[windowStr]
	if label == "" {
		label = windowStr
	}
	detail := fmt.Sprintf("%s 网关错误率 %s ≥ %s\n最近 %s %d 次请求，%d 次失败",
		aiSvcDisplayName(worst), aiFmtPct(worstRate), aiFmtPct(threshold), label,
		int64(math.Round(totReq)), int64(math.Round(totErr)))
	if len(breached) > 1 {
		detail += fmt.Sprintf("\n另有 %d 个服务错误率超阈", len(breached)-1)
	}
	services := make([]string, 0, len(breached))
	for _, b := range breached {
		services = append(services, b.key)
	}
	// 活跃刷新合并（P1-01 R2 case 2）：healthy 同时携带，评估器据此保留尚未
	// 恢复的既有受影响身份，仅移除本轮已有新鲜健康证据者。
	return alertCheckResult{dataOK: true, breach: true, sampleTS: nowUnix, detail: detail, services: services, healthy: healthy}
}

// ---------------- 推理性能回归 ----------------

func (p *aiAlertEvaluator) evalRegression(rule AlertRule, nodeID string, now time.Time) alertCheckResult {
	nowUnix := now.Unix()
	if !p.nodeAIFresh(nodeID, nowUnix) {
		return alertCheckResult{}
	}
	windowStr := strings.TrimSpace(rule.Window)
	if windowStr == "" {
		windowStr = "1h"
	}
	windowSec, ok := aiHistoryRanges[windowStr]
	if !ok || windowSec > 7*24*3600 {
		return alertCheckResult{}
	}
	curFrom, curTo := nowUnix-windowSec, nowUnix
	baseFrom, baseTo := curFrom-windowSec, curFrom

	hist := p.monitor.history
	if hist == nil {
		return alertCheckResult{}
	}
	// R21-P1-01：活跃事件的触发指标身份（事件 AIMetricTriggers，触发/活跃刷新
	// 持久化，rehydrate 还原）。rule.Metric=="" 时恢复证据必须覆盖每个曾经触发
	// 的指标——基线滚动后触发指标从基线消失（base 计数 0）不得丢失该要求。
	var activeTriggers map[string][]string
	if p.alerts != nil {
		if evs, _ := p.alerts.ListEvents(AlertStatusFiring); len(evs) > 0 {
			for _, e := range evs {
				if e.NodeID == nodeID && e.RuleID == rule.ID && len(e.AIMetricTriggers) > 0 {
					activeTriggers = e.AIMetricTriggers
				}
			}
		}
	}
	// P1-02：只把「比较窗口内仍有观测」的序列当作当前监控集。历史保留期内已
	// 退役（最后观测早于基线窗口起点）的无关服务不参与充分性判定，否则其
	// 数据不足会永久阻塞当前健康服务的恢复。既有活跃事件的受影响服务身份
	// （事件 AIServices / 评估器 affectedServices）仍由评估器单独核对恢复证据。
	targets := hist.nodeRegressionTargets(nodeID, rule.ServiceID, baseFrom)
	if len(targets) == 0 {
		return alertCheckResult{} // 无任何比较窗口内序列：证据不足
	}

	type svcOutcome struct {
		key        string
		name       string
		findings   []aiRegressionFinding
		sufficient bool
		hasData    bool
		present    bool
		lastValid  int64
		// R19-P1-04：当前窗口聚合与分指标最近有效观测时间，恢复证据按规则
		// 目标指标核对。R20-P1-05：基线窗口聚合同样保留，ttft/tpot/throughput
		// 规则要求基线窗口存在该指标正观测（可比基线）才可恢复。
		cur            aiWindowAgg
		base           aiWindowAgg
		lastTTFTValid  int64
		lastTPOTValid  int64
		lastGenValid   int64
		lastQueueValid int64
		// R22-P1-07：抢占计数器最近一次在场观测时间戳。
		lastPreemptValid int64
	}
	var outcomes []svcOutcome
	for _, t := range targets {
		cur := hist.aggregateWindow(t.key, curFrom, curTo)
		base := hist.aggregateWindow(t.key, baseFrom, baseTo)
		hasData := cur.n > 0 || base.n > 0
		res := evaluateAIRegressionTarget(t, cur, base)
		var actionable []aiRegressionFinding
		for _, f := range res.Findings {
			if f.Severity == "info" {
				continue
			}
			if rule.Metric != "" && f.Metric != rule.Metric {
				continue
			}
			actionable = append(actionable, f)
		}
		outcomes = append(outcomes, svcOutcome{
			key: t.key, name: t.name, findings: actionable, sufficient: res.Sufficient, hasData: hasData,
			present: t.present, lastValid: t.lastValid, cur: cur, base: base,
			lastTTFTValid: t.lastTTFTValid, lastTPOTValid: t.lastTPOTValid, lastGenValid: t.lastGenValid,
			lastQueueValid: t.lastQueueValid, lastPreemptValid: t.lastPreemptValid,
		})
	}

	var breaching []aiRegressionFinding
	for _, o := range outcomes {
		breaching = append(breaching, o.findings...)
	}
	// P1-01（R2/R3）：服务身份 = history key（aiServiceHistoryKey 模型），显示名
	// 仅用于 Detail。恢复证据要求：样本充分（Sufficient）且无可行动发现、服务
	// 出现在最近一次快照（present）、最近一次有效指标观测在 aiAlertServiceFreshSec
	// 内。证据不足的序列不得充当其他服务超阈期间的健康证据。
	// R19-P1-04：还要求规则目标指标本身在当前窗口有新鲜正观测证据（仅
	// requests_running 等无关指标的 SampleValid 不足以恢复）。
	var healthy []string
	for _, o := range outcomes {
		if !o.sufficient || len(o.findings) > 0 || !o.present || o.lastValid <= 0 || nowUnix-o.lastValid > aiAlertServiceFreshSec {
			continue
		}
		if !aiRegressionMetricFreshEvidence(rule.Metric, activeTriggers[o.key], o.cur, o.base, o.lastTTFTValid, o.lastTPOTValid, o.lastGenValid, o.lastQueueValid, o.lastPreemptValid, nowUnix) {
			continue
		}
		healthy = append(healthy, o.key)
	}
	if len(breaching) == 0 {
		// 无当前超阈：即使部分序列证据不足也返回 dataOK=true + healthy（P1-01 R3）：
		// 评估器据此把已有新鲜健康证据的身份从受影响集合增量移除并持久化，
		// 不再要求全部先前受影响服务同时健康才允许部分恢复。
		return alertCheckResult{dataOK: true, sampleTS: nowUnix, healthy: healthy}
	}

	// R21-P1-01：全指标规则（Metric==""）记录每个超阈服务的触发指标（发现
	// 指标去重，evaluateAIRegressionTarget 的追加顺序确定性），随事件持久化
	// 供后续 tick 的恢复证据核对。
	var metricTriggers map[string][]string
	if rule.Metric == "" {
		for _, o := range outcomes {
			if len(o.findings) == 0 {
				continue
			}
			seen := make(map[string]bool, len(o.findings))
			var ms []string
			for _, f := range o.findings {
				if !seen[f.Metric] {
					seen[f.Metric] = true
					ms = append(ms, f.Metric)
				}
			}
			if len(ms) > 0 {
				if metricTriggers == nil {
					metricTriggers = make(map[string][]string, len(outcomes))
				}
				metricTriggers[o.key] = ms
			}
		}
	}

	// 确定性选取最严重观测：严重度降序，变化幅度降序，名称升序。
	rank := func(s string) int {
		switch s {
		case "critical":
			return 2
		case "warn":
			return 1
		}
		return 0
	}
	sort.SliceStable(breaching, func(i, j int) bool {
		ri, rj := rank(breaching[i].Severity), rank(breaching[j].Severity)
		if ri != rj {
			return ri > rj
		}
		mi, mj := math.Abs(breaching[i].ChangePct), math.Abs(breaching[j].ChangePct)
		if mi != mj {
			return mi > mj
		}
		return breaching[i].ServiceName < breaching[j].ServiceName
	})
	worst := breaching[0]
	detail := fmt.Sprintf("%s %s 回归 %s\n当前 %s，基线 %s，窗口 %s，覆盖率 %s",
		aiRegressionSvcName(worst), aiMetricLabel(worst.Metric), aiFmtPct(worst.ChangePct),
		aiFmtMetricValue(worst.Metric, worst.Current), aiFmtMetricValue(worst.Metric, worst.Baseline),
		windowStr, aiFmtPct(worst.CurrentCoverage))
	if len(breaching) > 1 {
		detail += fmt.Sprintf("\n另有 %d 项回归发现", len(breaching)-1)
	}
	// 受影响服务身份 = 有可行动发现的序列 history key（确定性 target 排序）。
	var services []string
	for _, o := range outcomes {
		if len(o.findings) > 0 {
			services = append(services, o.key)
		}
	}
	// 活跃刷新合并（P1-01 R2 case 2）：healthy 同时携带，评估器据此保留尚未
	// 恢复的既有受影响身份，仅移除本轮已有新鲜健康证据者。
	return alertCheckResult{dataOK: true, breach: true, sampleTS: nowUnix, detail: detail, services: services, healthy: healthy, metricTriggers: metricTriggers}
}

// aiRegressionMetricFreshEvidence 回归规则恢复的健康证据按规则目标指标核对
// （R19-P1-04 / R20-P1-04 / R20-P1-05 / R20-P1-06 / R21-P1-01 / R21-P1-04）：
//   - metric = ttft/tpot/throughput：要求基线窗口存在该指标正观测
//     （base 计数 >0，可比基线；完全缺失的基线不得凭空恢复），且当前窗口
//     该指标有正观测（计数 >0、窗口均值 >0）且该指标最近一次有效正观测
//     时间戳新鲜。
//   - metric = queue：要求当前窗口排队 gauge 在场（queueCount >0，含观测到
//     0 的 gauge）且最近一次在场观测新鲜（R21-P1-04 / R22-P1-04：gauge 消失
//     后旧观测不得充当恢复证据）。
//   - metric = preemption：要求当前窗口抢占计数器在场观测（preemptCount >0，
//     含观测到 0）且最近一次在场观测新鲜（R22-P1-07：计数器消失不得恢复）。
//   - metric = cache_hit/telemetry：调用方已核对 sufficient +
//     present + lastValid 新鲜（调用处循环），通用观测即构成恢复证据，
//     绝不要求无关的 TTFT/TPOT/吞吐正观测（R20-P1-06）。
//   - metric = ""（全部指标规则）：先要求每个触发指标（triggers，事件
//     AIMetricTriggers 持久化）在当前窗口有新鲜有效证据（R21-P1-01：基线
//     滚动后触发指标从基线消失不得丢失该要求）；升级前事件（triggers 为空）
//     保守要求序列上每个曾观测过的核心指标（分指标时间戳 >0，随
//     ai_history.json 持久化）都有当前窗口新鲜正观测证据（R22-P1-01）；
//     再要求基线出现过的每个核心指标（含排队 gauge）都在当前窗口有新鲜正观测
//     证据（R20-P1-04）；基线核心指标计数全为 0（如 queue-only Prometheus
//     服务）且从未观测过核心指标时回退通用证据。
//
// requests_running 等无关 Prometheus 指标的 SampleValid 不足以构成核心指标
// 证据：目标指标整体消失（历史存 0）时计数为 0、分指标时间戳停更，不得误恢复。
func aiRegressionMetricFreshEvidence(ruleMetric string, triggers []string, cur, base aiWindowAgg, lastTTFTValid, lastTPOTValid, lastGenValid, lastQueueValid, lastPreemptValid, nowUnix int64) bool {
	fresh := func(ts int64) bool { return ts > 0 && nowUnix-ts <= aiAlertServiceFreshSec }
	metricOK := func(metric string) bool {
		switch metric {
		case "ttft":
			return cur.ttftCount > 0 && cur.ttftAvg() > 0 && fresh(lastTTFTValid)
		case "tpot":
			return cur.tpotCount > 0 && cur.tpotAvg() > 0 && fresh(lastTPOTValid)
		case "throughput":
			return cur.genCount > 0 && cur.genAvg() > 0 && fresh(lastGenValid)
		case "queue":
			return cur.queueCount > 0 && fresh(lastQueueValid)
		case "preemption":
			return cur.preemptCount > 0 && fresh(lastPreemptValid)
		default:
			// cache_hit/telemetry 等：通用有效观测即证据。
			return cur.valid > 0
		}
	}
	switch ruleMetric {
	case "ttft":
		return base.ttftCount > 0 && metricOK("ttft")
	case "tpot":
		return base.tpotCount > 0 && metricOK("tpot")
	case "throughput":
		return base.genCount > 0 && metricOK("throughput")
	case "queue":
		return cur.queueCount > 0 && fresh(lastQueueValid)
	case "preemption":
		return cur.preemptCount > 0 && fresh(lastPreemptValid)
	case "cache_hit", "telemetry":
		return true
	}
	// R21-P1-01：触发指标优先——基线滚动后触发指标可能从基线消失（base 计数
	// 0），事件持久化的触发身份仍要求当前窗口新鲜有效证据。
	for _, m := range triggers {
		if !metricOK(m) {
			return false
		}
	}
	// R22-P1-01：升级前事件（AIMetricTriggers 为空，触发身份未持久化）：
	// 序列上每个曾观测过的核心指标（分指标时间戳 >0，随 ai_history.json
	// 持久化，重启后仍有效）都要求当前窗口新鲜正观测证据；任一指标消失
	// （计数 0、时间戳停更）即阻断恢复——触发身份丢失不得静默豁免要求
	// （TTFT 消失而 TPOT 健康时旧逻辑凭 base.tpotCount>0 直接放行）。
	if len(triggers) == 0 && (lastTTFTValid > 0 || lastTPOTValid > 0 || lastGenValid > 0 || lastQueueValid > 0 || lastPreemptValid > 0) {
		if lastTTFTValid > 0 && !metricOK("ttft") {
			return false
		}
		if lastTPOTValid > 0 && !metricOK("tpot") {
			return false
		}
		if lastGenValid > 0 && !metricOK("throughput") {
			return false
		}
		if lastQueueValid > 0 && !metricOK("queue") {
			return false
		}
		if lastPreemptValid > 0 && !metricOK("preemption") {
			return false
		}
		return true
	}
	if base.ttftCount == 0 && base.tpotCount == 0 && base.genCount == 0 && base.queueCount == 0 && base.preemptCount == 0 {
		return true
	}
	if base.ttftCount > 0 && !metricOK("ttft") {
		return false
	}
	if base.tpotCount > 0 && !metricOK("tpot") {
		return false
	}
	if base.genCount > 0 && !metricOK("throughput") {
		return false
	}
	if base.queueCount > 0 && !metricOK("queue") {
		return false
	}
	if base.preemptCount > 0 && !metricOK("preemption") {
		return false
	}
	return true
}

// ---------------- 展示辅助 ----------------

func aiSvcDisplayName(a aiGatewaySvcAgg) string {
	if a.name != "" {
		return a.name
	}
	return a.key
}

func aiRegressionSvcName(f aiRegressionFinding) string {
	if f.ServiceName != "" {
		return f.ServiceName
	}
	return f.ServiceID
}

func aiMetricLabel(metric string) string {
	switch metric {
	case "ttft":
		return "TTFT"
	case "tpot":
		return "TPOT"
	case "throughput":
		return "吞吐"
	case "queue":
		return "排队"
	case "preemption":
		return "抢占"
	case "cache_hit":
		return "缓存命中"
	case "telemetry":
		return "遥测"
	}
	return metric
}

func aiMetricUnit(metric string) string {
	switch metric {
	case "ttft", "tpot":
		return "ms"
	case "throughput":
		return "tok/s"
	case "cache_hit", "telemetry":
		return "%"
	}
	return ""
}

// aiFmtPct 百分比格式化：最多 1 位小数，整数去尾零（12.5% / 5%）。
func aiFmtPct(v float64) string {
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.1f", v), "0"), ".") + "%"
}

// aiFmtMetricValue 指标值格式化：缺省显示 —，整数去尾零并附单位。
func aiFmtMetricValue(metric string, v float64) string {
	if v <= 0 {
		return "—"
	}
	unit := aiMetricUnit(metric)
	s := strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.1f", v), "0"), ".")
	if unit != "" {
		s += unit
	}
	return s
}
