package master

// F-05 AI 回归检测：GET /api/v1/ai/regressions?node_id=&service_id=&window=1h&baseline=previous
// 对当前窗口与前一等长窗口做确定性回归检查：TTFT/TPOT 恶化、可比负载下吞吐持续下降、
// 队列压力、抢占率上升、缓存命中下降、遥测缺失/陈旧。样本覆盖或流量过低时返回
// insufficient_data，不产生伪结论。

import (
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// ---------------- 回归检测 ----------------

const (
	// aiRegressionMinValidSamples / aiRegressionMinCoveragePct：当前与基线窗口
	// 都要达到该有效样本数与覆盖率才允许输出回归/健康结论。
	aiRegressionMinValidSamples = 5
	aiRegressionMinCoveragePct  = 30
)

type aiRegressionFinding struct {
	ServiceID        string  `json:"service_id"`
	ServiceName      string  `json:"service_name,omitempty"`
	NodeID           string  `json:"node_id,omitempty"`
	Metric           string  `json:"metric"` // ttft | tpot | throughput | queue | preemption | cache_hit | telemetry
	Severity         string  `json:"severity"`
	Current          float64 `json:"current"`
	Baseline         float64 `json:"baseline"`
	ChangePct        float64 `json:"change_pct"`
	Message          string  `json:"message"`
	CurrentCoverage  float64 `json:"current_coverage_pct"`
	BaselineCoverage float64 `json:"baseline_coverage_pct"`
}

type aiRegressionsAPIResponse struct {
	Window           string                `json:"window"`
	Baseline         string                `json:"baseline"`
	Generated        int64                 `json:"generated_unix"`
	InsufficientData bool                  `json:"insufficient_data,omitempty"`
	Message          string                `json:"message,omitempty"`
	Findings         []aiRegressionFinding `json:"findings"`
}

// aiWindowAgg 是一个窗口内的聚合统计（仅对 valid 样本计算延迟均值；吞吐/队列含全部样本）。
type aiWindowAgg struct {
	n, valid, gaps int
	// ttftCount/tpotCount/genCount（R19-P1-04）：TTFT/TPOT/Decode 吞吐的正值
	// 有效观测数。指标整体消失（存 0）时计数为 0，回归告警恢复据此排除
	// 「仅 requests_running 等无关指标有效」的伪健康证据。R21-P1-02/03/05：
	// 计数按采样/桶的分指标观测标记精确累计——idle 窗口（显式计数 0）的
	// lifetime 均值回退不计，测得 0 速率的 generation 停滞区间计入。
	// queueCount（R21-P1-04）：排队 gauge 在场（含观测到 0）的 valid 采样数，
	// gauge 缺失（存 0）不计，queue 规则恢复据此阻断伪健康证据。
	ttftCount, tpotCount, genCount, queueCount, preemptCount int
	ttftSum, tpotSum, e2eSum, qtimeSum                       float64
	genSum, promptSum, kvSum, prefixSum                      float64
	preemptSum                                               float64
	runSum, waitSum                                          int
	gwValid                                                  int
	gwReq, gwErr                                             float64
}

// 分指标均值一律除以各自正值观测数（R20-P1-05）：TTFT/TPOT 缺失（存 0）的
// valid 样本只抬高 valid/gen 分母、稀释均值，会把真实回归摊薄到阈值之下
// （59×127ms + 1 缺失 / 60 → 124.883ms，+24.32% < 25% 假恢复）。
func (a aiWindowAgg) ttftAvg() float64 {
	if a.ttftCount == 0 {
		return 0
	}
	return a.ttftSum / float64(a.ttftCount)
}

func (a aiWindowAgg) tpotAvg() float64 {
	if a.tpotCount == 0 {
		return 0
	}
	return a.tpotSum / float64(a.tpotCount)
}

func (a aiWindowAgg) genAvg() float64 {
	if a.genCount == 0 {
		return 0
	}
	return a.genSum / float64(a.genCount)
}

// queueAvg R22-P1-04：排队均值除以排队 gauge 观测数（queueCount >0），而非
// 全部样本数 n：gauge 部分缺失（WaitingValid=false 存 0）时按 n 摊薄均值
// （20×4/30=2.667 vs 20×4/20=4），活跃 queue 告警在窗口滚动前假恢复。
// queueCount==0（窗口内 gauge 全缺失）回退旧语义按 n。
func (a aiWindowAgg) queueAvg() float64 {
	if a.queueCount > 0 {
		return float64(a.waitSum) / float64(a.queueCount)
	}
	return float64(a.waitSum) / float64(max1(a.n))
}

func (a aiWindowAgg) prefixAvg() float64 {
	if a.valid == 0 {
		return 0
	}
	return a.prefixSum / float64(a.valid)
}

type aiRegressionTarget struct {
	key       string
	recordID  string
	node      string
	name      string
	updatedAt int64 // 序列最近一次观测时间（P1-01 R2：恢复证据新鲜度判定）
	// present/lastValid（P1-01 R3）：服务是否出现在最近一次节点快照、最近一次
	// 有效指标观测时间。恢复证据要求 present 且 lastValid 新鲜。
	present   bool
	lastValid int64
	// lastTTFTValid/lastTPOTValid/lastGenValid（R19-P1-04）：TTFT/TPOT/吞吐各自
	// 最近一次有效正观测时间，回归告警恢复的分指标新鲜证据。
	lastTTFTValid int64
	lastTPOTValid int64
	lastGenValid  int64
	// lastQueueValid/lastPreemptValid（R22-P1-04/R22-P1-07）：排队 gauge /
	// 抢占计数器各自最近一次在场观测时间戳，queue/preemption 恢复证据新鲜度。
	lastQueueValid   int64
	lastPreemptValid int64
}

// evaluateAIRegressions 构建回归检测响应。allowedNode（非 nil 时）在目标选择阶段
// 即按节点收窄候选序列——必须发生在确定性排序与 64 上限截断之前，否则作用域外
// 序列会挤掉作用域内序列（截断后作用域内服务整体消失），并让"作用域内全为
// 低覆盖"的场景因作用域外健康序列计入 sufficientCount 而误报健康
// （P1-02，R8-B）。nil 表示不过滤（无限制令牌/Cookie 会话）。
func (s *Server) evaluateAIRegressions(windowStr string, windowSec int64, nodeID, serviceID string, allowedNode func(string) bool, now int64) aiRegressionsAPIResponse {
	// 半开区间 [start, end)：当前窗口 [now-windowSec, now)，基线窗口 [now-2*windowSec, now-windowSec)，
	// 边界样本（T == now-windowSec）只属于当前窗口，绝不双计。
	curFrom, curTo := now-windowSec, now
	baseFrom, baseTo := curFrom-windowSec, curFrom

	// 解析目标服务集合：指定 service_id 时精确匹配，否则取 node（或全集群）有历史的序列。
	// 按 key 确定性排序后再截断：map 遍历顺序随机，不排序会导致 64 上限截断
	// 任意丢弃低序服务、舰队覆盖不可复现。
	var targets []aiRegressionTarget
	s.aiMonitor.history.mu.Lock()
	for k, se := range s.aiMonitor.history.data {
		if serviceID != "" &&
			se.RecordID != serviceID &&
			se.Key != nodeID+"|"+serviceID &&
			!strings.HasSuffix(se.Key, "|"+serviceID) {
			continue
		}
		if nodeID != "" && se.NodeID != nodeID {
			continue
		}
		if se.UpdatedAt < baseFrom {
			continue
		}
		if allowedNode != nil && !allowedNode(se.NodeID) {
			continue
		}
		targets = append(targets, aiRegressionTarget{
			key: k, recordID: se.RecordID, node: se.NodeID, name: se.Name,
			updatedAt: se.UpdatedAt, lastValid: se.LastValidTS,
			lastTTFTValid: se.LastTTFTValidTS, lastTPOTValid: se.LastTPOTValidTS, lastGenValid: se.LastGenValidTS,
			lastQueueValid: se.LastQueueValidTS, lastPreemptValid: se.LastPreemptValidTS,
			present: s.aiMonitor.history.seriesPresent(se),
		})
	}
	s.aiMonitor.history.mu.Unlock()
	resp := aiRegressionsAPIResponse{
		Window: windowStr, Baseline: "previous", Generated: now,
		Findings: []aiRegressionFinding{},
	}
	if len(targets) == 0 {
		resp.InsufficientData = true
		resp.Message = "所选服务暂无历史数据"
		return resp
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].key < targets[j].key })
	if len(targets) > 64 {
		targets = targets[:64]
	}

	findings := []aiRegressionFinding{}
	sufficientCount := 0
	for _, t := range targets {
		cur := s.aiMonitor.history.aggregateWindow(t.key, curFrom, curTo)
		base := s.aiMonitor.history.aggregateWindow(t.key, baseFrom, baseTo)
		res := evaluateAIRegressionTarget(t, cur, base)
		if res.Sufficient {
			sufficientCount++
		}
		findings = append(findings, res.Findings...)
	}
	resp.Findings = findings
	if sufficientCount == 0 {
		resp.InsufficientData = true
		resp.Message = "样本覆盖或流量不足"
	}
	return resp
}

// aiRegressionResult 是单目标回归判定的可复用结果：Sufficient 表示当前与基线
// 窗口都达到样本覆盖门槛（可下回归或健康结论）；Findings 含覆盖不足的 info
// 提示与全部可行动发现（warn/critical）。HTTP 回归端点与告警评估器共用
// evaluateAIRegressionTarget，保证两侧判定完全一致。
type aiRegressionResult struct {
	Sufficient bool
	Findings   []aiRegressionFinding
}

// evaluateAIRegressionTarget 对单个服务目标执行回归判定（纯计算，无 I/O）。
func evaluateAIRegressionTarget(t aiRegressionTarget, cur, base aiWindowAgg) aiRegressionResult {
	curCov := coveragePct(cur)
	baseCov := coveragePct(base)
	// 当前与基线窗口都必须有足够样本覆盖才下结论（回归或健康），否则只报 info。
	curOK := cur.valid >= aiRegressionMinValidSamples && curCov >= aiRegressionMinCoveragePct
	baseOK := base.valid >= aiRegressionMinValidSamples && baseCov >= aiRegressionMinCoveragePct
	if !curOK || !baseOK {
		return aiRegressionResult{Findings: []aiRegressionFinding{{
			ServiceID: t.svcID(), ServiceName: t.name, NodeID: t.node, Metric: "telemetry", Severity: "info",
			Current: curCov, Baseline: baseCov,
			Message:          fmt.Sprintf("当前或基线窗口样本覆盖不足（当前 %.0f%% / 基线 %.0f%%），无法判定回归", curCov, baseCov),
			CurrentCoverage:  curCov,
			BaselineCoverage: baseCov,
		}}}
	}

	findings := []aiRegressionFinding{}

	// TTFT/TPOT 恶化 >25% warn / >60% critical。
	checkLatencyRegression(&findings, t, "ttft", "TTFT", cur.ttftAvg(), base.ttftAvg(), curCov, baseCov, 25, 60)
	checkLatencyRegression(&findings, t, "tpot", "TPOT", cur.tpotAvg(), base.tpotAvg(), curCov, baseCov, 25, 60)

	// 可比负载下吞吐持续下降：gen 均值降 >30% 且运行/排队并发变化 <30%。
	// R22-P1-06：当前窗口 generation 计数器观测数为 0（计数器整体消失存 0）
	// 证据不足，不得当作 100% 吞吐下降（0 < 100×0.7 伪回归）。
	curGen, baseGen := cur.genAvg(), base.genAvg()
	curLoad := float64(cur.runSum+cur.waitSum) / float64(max1(cur.n))
	baseLoad := float64(base.runSum+base.waitSum) / float64(max1(base.n))
	if baseGen > 1 && cur.genCount > 0 && base.genCount > 0 && curGen < baseGen*0.7 && math.Abs(pctChange(curLoad, baseLoad)) < 30 {
		findings = append(findings, aiRegressionFinding{
			ServiceID: t.svcID(), ServiceName: t.name, NodeID: t.node, Metric: "throughput", Severity: "warn",
			Current: round1(curGen), Baseline: round1(baseGen), ChangePct: round1(pctChange(curGen, baseGen)),
			Message:          fmt.Sprintf("可比负载下 Decode 吞吐下降 %.0f%%", math.Abs(pctChange(curGen, baseGen))),
			CurrentCoverage:  curCov,
			BaselineCoverage: baseCov,
		})
	}

	// 队列压力：等待均值 >=2 且较基线升 >50%。R22-P1-04：均值分母用排队
	// gauge 观测数（queueAvg），gauge 部分缺失时不按 n 摊薄。
	curWait := cur.queueAvg()
	baseWait := base.queueAvg()
	if curWait >= 2 && curWait > baseWait*1.5 {
		findings = append(findings, aiRegressionFinding{
			ServiceID: t.svcID(), ServiceName: t.name, NodeID: t.node, Metric: "queue", Severity: "warn",
			Current: round1(curWait), Baseline: round1(baseWait), ChangePct: round1(pctChange(curWait, baseWait)),
			Message:          "排队等待显著上升",
			CurrentCoverage:  curCov,
			BaselineCoverage: baseCov,
		})
	}

	// 抢占率上升：当前窗口抢占增量 > 基线 2 倍且 >0。
	curPre, basePre := cur.preemptSum, base.preemptSum
	if curPre > 0 && curPre > basePre*2 {
		findings = append(findings, aiRegressionFinding{
			ServiceID: t.svcID(), ServiceName: t.name, NodeID: t.node, Metric: "preemption", Severity: "warn",
			Current: round1(curPre), Baseline: round1(basePre), ChangePct: round1(pctChange(curPre, basePre)),
			Message:          "抢占次数显著上升",
			CurrentCoverage:  curCov,
			BaselineCoverage: baseCov,
		})
	}

	// 前缀缓存命中下降：基线 >20% 且当前低于基线 15 个百分点以上。
	curPrefix, basePrefix := cur.prefixAvg(), base.prefixAvg()
	if basePrefix > 20 && curPrefix < basePrefix-15 {
		findings = append(findings, aiRegressionFinding{
			ServiceID: t.svcID(), ServiceName: t.name, NodeID: t.node, Metric: "cache_hit", Severity: "warn",
			Current: round1(curPrefix), Baseline: round1(basePrefix), ChangePct: round1(pctChange(curPrefix, basePrefix)),
			Message:          "前缀缓存命中率下降",
			CurrentCoverage:  curCov,
			BaselineCoverage: baseCov,
		})
	}

	// 遥测缺失/陈旧：覆盖率 <60% 或 gap 占比高。
	if curCov < 60 || (cur.n > 0 && float64(cur.gaps)/float64(cur.n) > 0.4) {
		findings = append(findings, aiRegressionFinding{
			ServiceID: t.svcID(), ServiceName: t.name, NodeID: t.node, Metric: "telemetry", Severity: "warn",
			Current: curCov, Baseline: baseCov,
			Message:          fmt.Sprintf("遥测覆盖不足（当前 %.0f%%）", curCov),
			CurrentCoverage:  curCov,
			BaselineCoverage: baseCov,
		})
	}

	return aiRegressionResult{Sufficient: true, Findings: findings}
}

func (s *Server) handleAIRegressions(w http.ResponseWriter, r *http.Request) {
	nodeID := strings.TrimSpace(r.URL.Query().Get("node_id"))
	serviceID := strings.TrimSpace(r.URL.Query().Get("service_id"))
	windowStr := strings.TrimSpace(r.URL.Query().Get("window"))
	if windowStr == "" {
		windowStr = "1h"
	}
	windowSec, ok := aiHistoryRanges[windowStr]
	if !ok || windowSec > 7*24*3600 {
		writeJSONError(w, http.StatusBadRequest, "不支持的 window，可选 30m/1h/6h/24h/7d")
		return
	}
	// baseline 与文档一致：仅支持 previous（空值缺省 previous）；其余 400。
	if !validateAIRegressionsBaseline(r.URL.Query()) {
		writeJSONError(w, http.StatusBadRequest, "不支持的 baseline，仅支持 previous")
		return
	}
	writeJSON(w, http.StatusOK, s.evaluateAIRegressions(windowStr, windowSec, nodeID, serviceID, nil, time.Now().Unix()))
}

// validateAIRegressionsBaseline 校验 baseline 查询参数：空值缺省 previous，
// 仅接受 previous。无限制（handleAIRegressions）与受限令牌作用域
// （handleAIRegressionsScoped）两条路径共用，保证文档与实现一致。
func validateAIRegressionsBaseline(q url.Values) bool {
	b := strings.TrimSpace(q.Get("baseline"))
	return b == "" || b == "previous"
}

// svcID 优先返回记录 ID（与前端服务选择器的 value 一致），无记录 ID 时回退历史 key。
func (t aiRegressionTarget) svcID() string {
	if t.recordID != "" {
		return t.recordID
	}
	return t.key
}

func checkLatencyRegression(findings *[]aiRegressionFinding, t aiRegressionTarget, metric, label string, cur, base, curCov, baseCov float64, warnPct, critPct float64) {
	if base <= 0 || cur <= 0 {
		return
	}
	chg := pctChange(cur, base)
	if chg < warnPct {
		return
	}
	sev := "warn"
	if chg >= critPct {
		sev = "critical"
	}
	*findings = append(*findings, aiRegressionFinding{
		ServiceID: t.svcID(), ServiceName: t.name, NodeID: t.node, Metric: metric, Severity: sev,
		Current: round1(cur), Baseline: round1(base), ChangePct: round1(chg),
		Message:          fmt.Sprintf("%s 恶化 %.0f%%", label, chg),
		CurrentCoverage:  curCov,
		BaselineCoverage: baseCov,
	})
}

func coveragePct(a aiWindowAgg) float64 {
	if a.n == 0 {
		return 0
	}
	return round1(float64(a.valid) * 100 / float64(a.n))
}

func pctChange(cur, base float64) float64 {
	if base == 0 {
		if cur == 0 {
			return 0
		}
		return 100
	}
	return (cur - base) / math.Abs(base) * 100
}

func max1(v int) int {
	if v < 1 {
		return 1
	}
	return v
}

// aggregateWindow 汇总序列在 [from,to) 的采样：与 queryAIHistory 共用同一个
// collectTieredSamples 无损分层算法（fine 原始采样优先 → minute 桶补 fine 覆盖
// 不到的桶 → coarse 桶补更细层覆盖不到的桶；同一物理采样只计一次），保证
// 24h/7d 的当前窗口与前一等长基线窗口都有完整、不丢失且不重复计数的数据。
// 区间一律半开 [start, end)：边界样本只属于一个窗口。
//
// 层间划分（R5-E P1-06，桶起点 T 对齐桶格点划界）：
//   - fine：[from, to) 内全部原始采样（最精确，优先）；
//   - minute：minuteLo <= T < max(from, ceil(fineLo/60)*60)（fineLo 为首条原始
//     采样时间；无原始层时上界取 from，即 minute 桶全计）；
//   - coarse：coarseLo <= T < min(ceil(minuteLo/900)*900, ceil(fineLo/900)*900)
//     （无 minute 层时上界取 fine 对齐值；均无时 +Inf）。
func (s *aiHistoryStore) aggregateWindow(key string, from, to int64) aiWindowAgg {
	s.mu.Lock()
	defer s.mu.Unlock()
	se := s.data[key]
	if se == nil {
		return aiWindowAgg{}
	}
	var agg aiWindowAgg
	collectTieredSamples(se, from, to,
		func(b aiHistBucket) { foldAIBucket(&agg, b) },
		func(samp aiHistSample) { foldAISample(&agg, samp) },
	)
	return agg
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func foldAIBucket(agg *aiWindowAgg, b aiHistBucket) {
	agg.n += b.N
	agg.valid += b.Valid
	agg.gaps += b.Gaps
	agg.genSum += b.SumGen
	agg.promptSum += b.SumPrompt
	agg.ttftSum += b.SumTTFT
	agg.tpotSum += b.SumTPOT
	agg.e2eSum += b.SumE2E
	agg.qtimeSum += b.SumQTime
	agg.kvSum += b.SumKV
	agg.prefixSum += b.SumPrefix
	agg.preemptSum += b.SumPre
	agg.runSum += b.RunSum
	agg.waitSum += b.WaitSum
	agg.gwValid += b.GwValid
	agg.gwReq += b.SumGwReq
	agg.gwErr += b.SumGwErr
	// 桶层分指标观测数（R21-P1-02）：新桶携带精确计数；升级前落盘的旧桶
	//（计数为 0）回退「和 >0 按桶 valid 数近似」的旧语义（缺失指标存 0 不贡献和）。
	// R22-P1-03：ObsVer>0 的新桶绝不回退 Valid（全 idle 桶 TTFTCount=0、
	// SumTTFT>0 不得被误判为旧桶）。
	agg.ttftCount += aiFoldBucketMetricCount(b.TTFTCount, b.Valid, b.SumTTFT > 0, b.ObsVer)
	agg.tpotCount += aiFoldBucketMetricCount(b.TPOTCount, b.Valid, b.SumTPOT > 0, b.ObsVer)
	agg.genCount += aiFoldBucketMetricCount(b.GenCount, b.Valid, b.SumGen > 0, b.ObsVer)
	agg.queueCount += aiFoldBucketMetricCount(b.QueueCount, b.Valid, b.WaitSum > 0, b.ObsVer)
	agg.preemptCount += aiFoldBucketMetricCount(b.PreemptCount, b.Valid, b.SumPre > 0, b.ObsVer)
}

// aiFoldBucketMetricCount 返回桶折叠进窗口聚合时的分指标观测数：新桶用精确
// 计数；旧桶（ObsVer==0 且计数 0）在对应和 >0 时按桶 valid 数近似（旧行为）。
func aiFoldBucketMetricCount(count, valid int, sumPositive bool, obsVer int) int {
	if count > 0 {
		return count
	}
	if obsVer > 0 {
		return 0
	}
	if sumPositive {
		return valid
	}
	return 0
}

func foldAISample(agg *aiWindowAgg, samp aiHistSample) {
	agg.n++
	if samp.Gap {
		agg.gaps++
		return
	}
	if samp.Valid {
		agg.valid++
		// R21-P1-02/03/04/05：分指标观测数按采样标记精确累计；ObsVer==0 的
		// 升级前旧采样回退旧语义（正值即观测）。idle 窗口（显式计数 0）的
		// lifetime 均值回退不计 TTFT/TPOT 观测；测得 0 速率的 generation
		// 停滞区间计入 genCount；排队 gauge 在场（含观测 0）计入 queueCount。
		legacy := samp.ObsVer == 0
		if samp.TTFTObs || (legacy && samp.TTFT > 0) {
			agg.ttftCount++
		}
		if samp.TPOTObs || (legacy && samp.TPOT > 0) {
			agg.tpotCount++
		}
		if samp.GenObs || (legacy && samp.Gen > 0) {
			agg.genCount++
		}
		if samp.WaitObs || (legacy && samp.Wait > 0) {
			agg.queueCount++
		}
		if samp.PreemptObs || (legacy && samp.Preempt > 0) {
			agg.preemptCount++
		}
	}
	agg.genSum += samp.Gen
	agg.promptSum += samp.Prompt
	agg.ttftSum += samp.TTFT
	agg.tpotSum += samp.TPOT
	agg.e2eSum += samp.E2E
	agg.qtimeSum += samp.QTime
	agg.kvSum += samp.KV
	agg.prefixSum += samp.Prefix
	agg.preemptSum += samp.Preempt
	agg.runSum += samp.Run
	agg.waitSum += samp.Wait
	if samp.GatewayValid {
		agg.gwValid++
		agg.gwReq += samp.GatewayRequests
		agg.gwErr += samp.GatewayErrors
	}
}
