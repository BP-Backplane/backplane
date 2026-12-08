package master

// GET /api/v1/nodes/{id}/perf-analysis 的采集流程实现。
//
// 设计要点：
//   - 深度快照（ActionPerfDeepSnapshot）与 Web 服务指标（ActionWebSvcMetrics，注入真实凭据）
//     并发下发（30s 超时），Web 服务失败仅记 Warning 不阻断；
//   - 心跳趋势取自 store 的真实存储（近 30 分钟），绝不捏造；
//   - Findings/OverallSeverity 由真实 DiagnosePerformance 规则引擎生成；
//   - 结果按节点缓存，供后续无 refresh 请求直接命中。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// perfSnapshotTimeout 放宽到 30s：深度快照需要 /proc 采样与进程扫描，耗时可能较长。
const perfSnapshotTimeout = 30 * time.Second

// webSvcPerfTimeout 与 webSvcCollectTimeout 一致，perf-analysis 聚合中的 Web 服务采集同样放宽。
const webSvcPerfTimeout = 30 * time.Second

// perfRecentHeartbeatWindow 心跳趋势取近 30 分钟真实存储数据。
const perfRecentHeartbeatWindow = 30 * time.Minute

// perfAnalysisRefreshTTL 是节点缓存的最短有效时间：TTL 内的静默请求直接返回缓存，
// 超过 TTL 后即使不带 refresh=1 也允许自动重采（避免前端长期展示过期报告）。
const perfAnalysisRefreshTTL = 60 * time.Second

// perfAnalysisTask 表示一次进行中的诊断采集，用于并发防重入：
// done 收到非 nil 报告表示可对外返回 200，nil 表示采集失败（调用方回 502）。
type perfAnalysisTask struct {
	done chan *protocol.PerfAnalysisReport
}

// runPerfAnalysis 执行完整采集流程；返回 nil 表示深度快照获取失败且无可复用报告。
func (s *Server) runPerfAnalysis(ctx context.Context, nodeID string, online bool) *protocol.PerfAnalysisReport {
	report := &protocol.PerfAnalysisReport{
		NodeID:            nodeID,
		AnalyzedAtUnix:    time.Now().Unix(),
		PlatformSupported: false,
	}

	// 1. 深度快照与 Web 服务指标并发下发，互不阻塞。
	type snapOutcome struct {
		snapshot *protocol.PerfSnapshot
		warn     string
	}
	type metricOutcome struct {
		metrics []protocol.WebSvcMetric
		warn    string
	}
	snapCh := make(chan snapOutcome, 1)
	metricCh := make(chan metricOutcome, 1)

	if online {
		go func() {
			out := snapOutcome{}
			snapCtx, cancel := context.WithTimeout(ctx, perfSnapshotTimeout)
			defer cancel()
			resp, err := s.executor.ExecuteCommand(snapCtx, nodeID, protocol.CommandRequest{
				Action: protocol.ActionPerfDeepSnapshot,
			})
			switch {
			case err != nil:
				out.warn = fmt.Sprintf("性能深度快照采集失败: %v", err)
			case !resp.OK:
				out.warn = fmt.Sprintf("性能深度快照采集失败: %s", strings.TrimSpace(resp.Error))
			default:
				out.snapshot = decodePerfSnapshot(resp.Data)
				if out.snapshot == nil {
					out.warn = "节点未返回有效的 PerfSnapshot 数据结构"
				} else if !out.snapshot.PlatformSupported {
					out.warn = "当前节点平台不支持性能指标采集，CPU/IO/内存/网络瓶颈规则未执行"
				}
			}
			snapCh <- out
		}()
		go func() {
			out := metricOutcome{}
			metricCtx, cancel := context.WithTimeout(ctx, webSvcPerfTimeout)
			defer cancel()
			resp, err := s.executor.ExecuteCommand(metricCtx, nodeID, protocol.CommandRequest{
				Action: protocol.ActionWebSvcMetrics,
				Params: map[string]any{"targets": s.wsTargets.enabledByNode(nodeID)},
			})
			switch {
			case err != nil:
				out.warn = fmt.Sprintf("Web 服务指标采集失败（已降级跳过）: %v", err)
			case !resp.OK:
				out.warn = fmt.Sprintf("Web 服务指标采集失败（已降级跳过）: %s", strings.TrimSpace(resp.Error))
			default:
				out.metrics = decodeAgentSlice[protocol.WebSvcMetric](resp.Data, "metrics")
			}
			metricCh <- out
		}()
	} else {
		snapCh <- snapOutcome{warn: "节点当前离线，本次诊断仅复用历史心跳趋势，未执行深度快照与 Web 服务采集"}
		metricCh <- metricOutcome{warn: "节点当前离线，Web 服务指标采集已跳过"}
	}

	snapOut := <-snapCh
	metricOut := <-metricCh

	report.Snapshot = snapOut.snapshot
	if snapOut.warn != "" {
		report.Warnings = append(report.Warnings, snapOut.warn)
	}
	report.WebServices = metricOut.metrics
	if metricOut.warn != "" {
		report.Warnings = append(report.Warnings, metricOut.warn)
	}
	if snapOut.snapshot != nil {
		report.PlatformSupported = snapOut.snapshot.PlatformSupported
	}

	// 深度快照获取失败且没有任何可分析内容时，不对外返回伪报告。
	if snapOut.snapshot == nil {
		return nil
	}

	// 2. 最近 30 分钟心跳趋势（真实存储数据；PerfAnalysisReport 不含趋势字段，仅作为诊断输入）。
	recentHeartbeats := s.store.GetNodeMetricsHistory(nodeID, time.Now().Add(-perfRecentHeartbeatWindow).Unix())

	// 3. 真实规则引擎诊断（纯函数，不捏造任何数据）。
	findings, overall := DiagnosePerformance(DiagnoseInput{
		NodeID:           nodeID,
		Snapshot:         report.Snapshot,
		WebServices:     report.WebServices,
		RecentHeartbeats: recentHeartbeats,
	})
	report.Findings = findings
	report.OverallSeverity = overall
	return report
}

// decodePerfSnapshot 兼容 Agent 返回 Data 为 {"snapshot": {...}} 或直接为快照结构的两种形态，
// 解析失败返回 nil（绝不捏造）。
func decodePerfSnapshot(data map[string]any) *protocol.PerfSnapshot {
	if data == nil {
		return nil
	}
	tryDecode := func(raw any) *protocol.PerfSnapshot {
		if raw == nil {
			return nil
		}
		b, err := json.Marshal(raw)
		if err != nil {
			return nil
		}
		var snap protocol.PerfSnapshot
		if json.Unmarshal(b, &snap) == nil && (snap.CollectedAtUnix > 0 || snap.PlatformSupported) {
			return &snap
		}
		return nil
	}
	if snap, ok := data["snapshot"]; ok {
		return tryDecode(snap)
	}
	return tryDecode(data)
}

// decodeAgentSlice 从 Agent 响应 Data 中按候选 key 解析类型化切片，解析失败返回 nil。
func decodeAgentSlice[T any](data map[string]any, keys ...string) []T {
	if data == nil {
		return nil
	}
	for _, key := range keys {
		raw, ok := data[key]
		if !ok || raw == nil {
			continue
		}
		b, err := json.Marshal(raw)
		if err != nil {
			continue
		}
		var out []T
		if json.Unmarshal(b, &out) == nil && len(out) > 0 {
			return out
		}
	}
	return nil
}