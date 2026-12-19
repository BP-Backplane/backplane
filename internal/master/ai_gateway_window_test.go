package master

// S1 网关历史窗口增量测试：累计计数器差值/复位/加权错误率/分层边界/作用域合并。

import (
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// seedGatewaySnap 在 hist 中为一个稳定身份服务落一次网关累计计数观测。
func seedGatewaySnap(t *testing.T, hist *aiHistoryStore, nodeID, container, name string, ts time.Time, req, errs float64) {
	t.Helper()
	svc := protocol.AIServiceRecord{
		ID: name, NodeID: nodeID, Name: name, ContainerID: container,
		Metrics: &protocol.AIMetricsSnapshot{
			SampleValid:          true,
			GatewayCountersValid: true,
			RequestsTotal:        req,
			RequestErrorsTotal:   errs,
		},
	}
	hist.recordSnapshot(nodeID, []protocol.AIServiceRecord{svc}, ts)
}

// TestGatewayHistoryCounterDelta 计数器 100/2 → 140/6 产生 40 请求、4 错误、10%。
func TestGatewayHistoryCounterDelta(t *testing.T) {
	hist := newAIHistoryStore("")
	t0 := time.Unix(1700000000, 0)
	seedGatewaySnap(t, hist, "n1", "c1", "svc-a", t0, 100, 2)
	seedGatewaySnap(t, hist, "n1", "c1", "svc-a", t0.Add(15*time.Second), 140, 6)

	pts := hist.queryAIHistory("n1", "", t0.Unix(), t0.Add(30*time.Second).Unix(), 15)
	if len(pts) != 3 {
		t.Fatalf("点数 = %d, 期望 3", len(pts))
	}
	// 首观测只建立基线（无推断流量）。
	if pts[0].RequestsDelta != 0 || pts[0].GatewayValidSamples != 1 {
		t.Fatalf("首观测点异常: %+v", pts[0])
	}
	p := pts[1]
	if p.RequestsDelta != 40 || p.RequestErrorsDelta != 4 {
		t.Fatalf("增量 = (%v, %v), 期望 (40, 4)", p.RequestsDelta, p.RequestErrorsDelta)
	}
	if p.ErrorRatePct == nil || *p.ErrorRatePct != 10 {
		t.Fatalf("错误率 = %v, 期望 10%%", p.ErrorRatePct)
	}
}

// TestGatewayHistoryCounterReset 复位重新基线，不产生人为尖刺或负值。
func TestGatewayHistoryCounterReset(t *testing.T) {
	hist := newAIHistoryStore("")
	t0 := time.Unix(1700000000, 0)
	seedGatewaySnap(t, hist, "n1", "c1", "svc-a", t0, 100, 2)
	seedGatewaySnap(t, hist, "n1", "c1", "svc-a", t0.Add(15*time.Second), 140, 6)
	seedGatewaySnap(t, hist, "n1", "c1", "svc-a", t0.Add(30*time.Second), 20, 1)   // 复位：区间不可用
	seedGatewaySnap(t, hist, "n1", "c1", "svc-a", t0.Add(45*time.Second), 25, 2.5) // 新基线后增量 5/1.5

	pts := hist.queryAIHistory("n1", "", t0.Unix(), t0.Add(60*time.Second).Unix(), 15)
	if len(pts) != 5 {
		t.Fatalf("点数 = %d, 期望 5", len(pts))
	}
	if pts[2].GatewayValidSamples != 0 || pts[2].RequestsDelta != 0 {
		t.Fatalf("复位区间应不可用: %+v", pts[2])
	}
	if pts[3].RequestsDelta != 5 || pts[3].RequestErrorsDelta != 1.5 {
		t.Fatalf("复位后增量 = (%v, %v), 期望 (5, 1.5)", pts[3].RequestsDelta, pts[3].RequestErrorsDelta)
	}
	var totReq, totErr float64
	for _, p := range pts {
		if p.RequestsDelta < 0 || p.RequestErrorsDelta < 0 {
			t.Fatalf("出现负增量: %+v", p)
		}
		totReq += p.RequestsDelta
		totErr += p.RequestErrorsDelta
	}
	// 40+5=45 请求，4+1.5=5.5 错误；复位点不得贡献 20（旧累计）尖刺。
	if totReq != 45 || totErr != 5.5 {
		t.Fatalf("窗口合计 = (%v, %v), 期望 (45, 5.5)", totReq, totErr)
	}
}

// TestGatewayHistoryWeightedRate 1/10 + 9/990 加权得 1%，而非百分比算术平均。
func TestGatewayHistoryWeightedRate(t *testing.T) {
	hist := newAIHistoryStore("")
	t0 := time.Unix(1700000000, 0)
	seedGatewaySnap(t, hist, "n1", "ca", "svc-a", t0, 0, 0)
	seedGatewaySnap(t, hist, "n1", "ca", "svc-a", t0.Add(15*time.Second), 10, 1)
	seedGatewaySnap(t, hist, "n1", "cb", "svc-b", t0, 0, 0)
	seedGatewaySnap(t, hist, "n1", "cb", "svc-b", t0.Add(15*time.Second), 990, 9)

	pts := hist.queryAIHistory("n1", "", t0.Unix(), t0.Add(30*time.Second).Unix(), 15)
	if len(pts) != 3 {
		t.Fatalf("点数 = %d, 期望 3", len(pts))
	}
	p := pts[1]
	if p.RequestsDelta != 1000 || p.RequestErrorsDelta != 10 {
		t.Fatalf("合计 = (%v, %v), 期望 (1000, 10)", p.RequestsDelta, p.RequestErrorsDelta)
	}
	if p.ErrorRatePct == nil || *p.ErrorRatePct != 1 {
		t.Fatalf("加权错误率 = %v, 期望 1%%（算术平均为 5.45%%）", p.ErrorRatePct)
	}
}

// TestGatewayHistoryTierBoundary fine/minute/coarse 重叠采样只计一次。
func TestGatewayHistoryTierBoundary(t *testing.T) {
	hist := newAIHistoryStore("")
	t0 := time.Unix(1700000000, 0)
	// 10 个 15s 采样跨入分钟桶：每次观测增量 10/1。
	seedGatewaySnap(t, hist, "n1", "c1", "svc-a", t0.Add(-15*time.Second), 0, 0)
	for i := 1; i <= 10; i++ {
		seedGatewaySnap(t, hist, "n1", "c1", "svc-a", t0.Add(time.Duration(i)*15*time.Second), float64(10*i), float64(i))
	}
	// 粗粒度查询（step=60，走 minute 桶补层）与细粒度查询（step=15，fine 层）
	// 的网关合计必须一致：同一物理采样只计一次。
	fine := hist.queryAIHistory("n1", "", t0.Unix(), t0.Add(150*time.Second).Unix(), 15)
	coarse := hist.queryAIHistory("n1", "", t0.Unix(), t0.Add(150*time.Second).Unix(), 60)
	var fineReq, coarseReq, fineErr, coarseErr float64
	var fineValid, coarseValid int
	for _, p := range fine {
		fineReq += p.RequestsDelta
		fineErr += p.RequestErrorsDelta
		fineValid += p.GatewayValidSamples
	}
	for _, p := range coarse {
		coarseReq += p.RequestsDelta
		coarseErr += p.RequestErrorsDelta
		coarseValid += p.GatewayValidSamples
	}
	if fineReq != coarseReq || fineErr != coarseErr || fineValid != coarseValid {
		t.Fatalf("分层合计不一致: fine=(%v,%v,%d) coarse=(%v,%v,%d)", fineReq, fineErr, fineValid, coarseReq, coarseErr, coarseValid)
	}
	if fineReq <= 0 {
		t.Fatalf("网关合计为空: %v", fine)
	}
}

// TestGatewayHistoryScopedMerge 作用域外节点流量不计入分子与分母。
func TestGatewayHistoryScopedMerge(t *testing.T) {
	hist := newAIHistoryStore("")
	t0 := time.Unix(1700000000, 0)
	// 节点 A：80 请求 8 错误（10%）；节点 B（作用域外）：20 请求 0 错误。
	seedGatewaySnap(t, hist, "na", "ca", "svc-a", t0, 0, 0)
	seedGatewaySnap(t, hist, "na", "ca", "svc-a", t0.Add(15*time.Second), 80, 8)
	seedGatewaySnap(t, hist, "nb", "cb", "svc-b", t0, 80, 0)
	seedGatewaySnap(t, hist, "nb", "cb", "svc-b", t0.Add(15*time.Second), 100, 0)

	ptA := hist.queryAIHistory("na", "", t0.Unix(), t0.Add(30*time.Second).Unix(), 15)[1]
	ptB := hist.queryAIHistory("nb", "", t0.Unix(), t0.Add(30*time.Second).Unix(), 15)[1]

	// 仅节点 A（受限令牌作用域）：10%。
	scoped := mergeAIHistoryPoints([][]aiHistoryPoint{{ptA}})[0]
	if scoped.RequestsDelta != 80 || scoped.RequestErrorsDelta != 8 || scoped.ErrorRatePct == nil || *scoped.ErrorRatePct != 10 {
		t.Fatalf("作用域合并异常: %+v", scoped)
	}
	// 全量合并（A+B）：80/100=8%（B 的 20 请求同时进入分子分母）。
	combined := mergeAIHistoryPoints([][]aiHistoryPoint{{ptA}, {ptB}})[0]
	if combined.RequestsDelta != 100 || combined.RequestErrorsDelta != 8 || combined.ErrorRatePct == nil || *combined.ErrorRatePct != 8 {
		t.Fatalf("全量合并异常: %+v", combined)
	}
}
