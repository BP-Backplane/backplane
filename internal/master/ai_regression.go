package master

// F-05 AI 回归检测：GET /api/v1/ai/regressions?node_id=&service_id=&window=1h&baseline=previous
// 对当前窗口与前一等长窗口做确定性回归检查：TTFT/TPOT 恶化、可比负载下吞吐持续下降、
// 队列压力、抢占率上升、缓存命中下降、遥测缺失/陈旧。样本覆盖或流量过低时返回
// insufficient_data，不产生伪结论。

import (
	"fmt"
	"math"
	"net/http"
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
	n, valid, gaps                      int
	ttftSum, tpotSum, e2eSum, qtimeSum  float64
	genSum, promptSum, kvSum, prefixSum float64
	preemptSum                          float64
	runSum, waitSum                     int
}

func (a aiWindowAgg) ttftAvg() float64 {
	if a.valid == 0 {
		return 0
	}
	return a.ttftSum / float64(a.valid)
}

func (a aiWindowAgg) tpotAvg() float64 {
	if a.valid == 0 {
		return 0
	}
	return a.tpotSum / float64(a.valid)
}

func (a aiWindowAgg) genAvg() float64 {
	if a.n == 0 {
		return 0
	}
	return a.genSum / float64(a.n)
}

func (a aiWindowAgg) prefixAvg() float64 {
	if a.valid == 0 {
		return 0
	}
	return a.prefixSum / float64(a.valid)
}

type aiRegressionTarget struct {
	key      string
	recordID string
	node     string
	name     string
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
	now := time.Now().Unix()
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
		targets = append(targets, aiRegressionTarget{key: k, recordID: se.RecordID, node: se.NodeID, name: se.Name})
	}
	s.aiMonitor.history.mu.Unlock()
	if len(targets) == 0 {
		writeJSON(w, http.StatusOK, aiRegressionsAPIResponse{
			Window: windowStr, Baseline: "previous", Generated: now,
			InsufficientData: true, Message: "所选服务暂无历史数据", Findings: []aiRegressionFinding{},
		})
		return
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
		curCov := coveragePct(cur)
		baseCov := coveragePct(base)
		// 当前与基线窗口都必须有足够样本覆盖才下结论（回归或健康），否则只报 info。
		curOK := cur.valid >= aiRegressionMinValidSamples && curCov >= aiRegressionMinCoveragePct
		baseOK := base.valid >= aiRegressionMinValidSamples && baseCov >= aiRegressionMinCoveragePct
		if !curOK || !baseOK {
			findings = append(findings, aiRegressionFinding{
				ServiceID: t.svcID(), ServiceName: t.name, NodeID: t.node, Metric: "telemetry", Severity: "info",
				Current: curCov, Baseline: baseCov,
				Message:          fmt.Sprintf("当前或基线窗口样本覆盖不足（当前 %.0f%% / 基线 %.0f%%），无法判定回归", curCov, baseCov),
				CurrentCoverage:  curCov,
				BaselineCoverage: baseCov,
			})
			continue
		}
		sufficientCount++

		// TTFT/TPOT 恶化 >25% warn / >60% critical。
		checkLatencyRegression(&findings, t, "ttft", "TTFT", cur.ttftAvg(), base.ttftAvg(), curCov, baseCov, 25, 60)
		checkLatencyRegression(&findings, t, "tpot", "TPOT", cur.tpotAvg(), base.tpotAvg(), curCov, baseCov, 25, 60)

		// 可比负载下吞吐持续下降：gen 均值降 >30% 且运行/排队并发变化 <30%。
		curGen, baseGen := cur.genAvg(), base.genAvg()
		curLoad := float64(cur.runSum+cur.waitSum) / float64(max1(cur.n))
		baseLoad := float64(base.runSum+base.waitSum) / float64(max1(base.n))
		if baseGen > 1 && curGen < baseGen*0.7 && math.Abs(pctChange(curLoad, baseLoad)) < 30 {
			findings = append(findings, aiRegressionFinding{
				ServiceID: t.svcID(), ServiceName: t.name, NodeID: t.node, Metric: "throughput", Severity: "warn",
				Current: round1(curGen), Baseline: round1(baseGen), ChangePct: round1(pctChange(curGen, baseGen)),
				Message:          fmt.Sprintf("可比负载下 Decode 吞吐下降 %.0f%%", math.Abs(pctChange(curGen, baseGen))),
				CurrentCoverage:  curCov,
				BaselineCoverage: baseCov,
			})
		}

		// 队列压力：等待均值 >=2 且较基线升 >50%。
		curWait := float64(cur.waitSum) / float64(max1(cur.n))
		baseWait := float64(base.waitSum) / float64(max1(base.n))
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
	}
	resp := aiRegressionsAPIResponse{
		Window: windowStr, Baseline: "previous", Generated: now,
		Findings: findings,
	}
	if sufficientCount == 0 {
		resp.InsufficientData = true
		resp.Message = "样本覆盖或流量不足"
	}
	writeJSON(w, http.StatusOK, resp)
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

// aggregateWindow 汇总序列在 [from,to) 的采样：统一使用原始（30m 内）、分钟桶（24h 内）、
// 15 分钟桶（30d）三层互不重叠的区间——某一层只统计落在更细层覆盖范围之外的桶/采样，
// 保证 24h/7d 的当前窗口与前一等长基线窗口都有完整且不重复计数的数据。
// 区间一律半开 [start, end)：边界样本只属于一个窗口。
//
// 层间划分（按桶/采样的窗口起点 T）：
//   - fine：T >= fineLo（fineLo 为首条原始采样时间，无原始层时为 +Inf）；
//   - minute：minuteLo <= T 且 T+60 <= fineLo（无分钟层时为空）；
//   - coarse：coarseLo <= T 且 T+900 <= minuteLo（无分钟层时上界取 fineLo）。
func (s *aiHistoryStore) aggregateWindow(key string, from, to int64) aiWindowAgg {
	s.mu.Lock()
	defer s.mu.Unlock()
	se := s.data[key]
	if se == nil {
		return aiWindowAgg{}
	}
	fineLo := int64(math.MaxInt64)
	if len(se.Fine) > 0 {
		fineLo = se.Fine[0].T
	}
	minuteLo := int64(math.MaxInt64)
	if len(se.Minute) > 0 {
		minuteLo = se.Minute[0].T
	}
	coarseLo := int64(math.MaxInt64)
	if len(se.Coarse) > 0 {
		coarseLo = se.Coarse[0].T
	}
	// 层间不重叠：minute 覆盖 [minuteLo, fineLo-60)，coarse 覆盖 [coarseLo, minuteLo-900)；
	// 无分钟层时 coarse 直接补到原始层起点。
	minuteFrom := max64(from, minuteLo)
	minuteTo := min64(to, fineLo-aiHistMinBucketSec)
	coarseFrom := max64(from, coarseLo)
	coarseCap := minuteLo - aiHistCoarseBucketSec
	if minuteLo == math.MaxInt64 {
		coarseCap = fineLo - aiHistCoarseBucketSec
	}
	coarseTo := min64(to, coarseCap)

	var agg aiWindowAgg
	for _, b := range se.Coarse {
		if b.T < coarseFrom || b.T >= coarseTo {
			continue
		}
		foldAIBucket(&agg, b)
	}
	for _, b := range se.Minute {
		if b.T < minuteFrom || b.T >= minuteTo {
			continue
		}
		foldAIBucket(&agg, b)
	}
	if se.MinOpen != nil && se.MinOpen.T >= minuteFrom && se.MinOpen.T < minuteTo {
		foldAIBucket(&agg, *se.MinOpen)
	}
	if se.CoarseOpen != nil && se.CoarseOpen.T >= coarseFrom && se.CoarseOpen.T < coarseTo {
		foldAIBucket(&agg, *se.CoarseOpen)
	}
	for _, samp := range se.Fine {
		if samp.T < from || samp.T >= to || samp.T < fineLo {
			continue
		}
		foldAISample(&agg, samp)
	}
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
}

func foldAISample(agg *aiWindowAgg, samp aiHistSample) {
	agg.n++
	if samp.Gap {
		agg.gaps++
		return
	}
	if samp.Valid {
		agg.valid++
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
}
