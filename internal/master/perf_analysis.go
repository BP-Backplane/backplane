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
// 实际生效值取自 Server.perfCacheTTL（初始化为本常量，声明为 Server 字段便于单测注入）。
const perfAnalysisRefreshTTL = 60 * time.Second

// perfAnalysisTask 表示一次进行中的诊断采集，用于并发防重入。result 在采集结束后
// 写入不可变结果，done 为完成即关闭的通道：多个并发等待方全部能观察到完成（旧的
// 单消费 chan 形态只会让一个等待方收到结果）。result==nil 表示采集失败（502）。
type perfAnalysisTask struct {
	result *protocol.PerfAnalysisReport
	done   chan struct{}
}

// perfReportForPAT 为受限 PAT 生成授权特定的响应副本（绝不原地修改共享缓存报告）：
//   - ai.read 缺失：整体剔除 category=ai 的诊断 finding（含其 AI 证据与严重度）；
//   - alerts.read 缺失：剔除全部「告警事件 」开头的佐证证据行；
//   - 过滤后基于剩余 findings 重算 overall_severity。
func perfReportForPAT(rep *protocol.PerfAnalysisReport, scope tokenPolicyScope) *protocol.PerfAnalysisReport {
	if rep == nil || !scope.active() {
		return rep
	}
	allowAI := scope.policy.allowsPermission(PermAIRead)
	allowAlerts := scope.policy.allowsPermission(PermAlertsRead)
	out := *rep
	findings := make([]protocol.DiagFinding, 0, len(rep.Findings))
	rank := map[string]int{"critical": 0, "warning": 1, "info": 2}
	overall := "none"
	overallRank := 99
	for _, f := range rep.Findings {
		if f.Category == "ai" && !allowAI {
			continue
		}
		if !allowAlerts {
			ev := make([]string, 0, len(f.Evidence))
			changed := false
			for _, e := range f.Evidence {
				if strings.HasPrefix(e, "告警事件 ") {
					changed = true
					continue
				}
				ev = append(ev, e)
			}
			if changed {
				f.Evidence = ev
			}
		}
		if r, ok := rank[f.Severity]; ok && r < overallRank {
			overallRank = r
			overall = f.Severity
		}
		findings = append(findings, f)
	}
	out.Findings = findings
	out.OverallSeverity = overall
	return &out
}

// runPerfAnalysis 执行完整采集流程；返回 nil 表示深度快照获取失败且无可复用报告。
// redacted 为 true 时对全部错误拼接与 Warnings 做凭据脱敏（供 handleWebSvcMetrics 的
// 502 回显路径复用，杜绝 Agent 错误消息泄露明文凭据）。
// staleCache 为 true 表示调用方已持有该节点的旧缓存（哪怕已过 TTL）：此时离线
// 场景必须返回离线降级报告（供调用方原样回显但绝不写入缓存），而非 nil。
func (s *Server) runPerfAnalysis(ctx context.Context, nodeID string, online, staleCache, redacted bool) *protocol.PerfAnalysisReport {
	report := &protocol.PerfAnalysisReport{
		NodeID:            nodeID,
		AnalyzedAtUnix:    time.Now().Unix(),
		PlatformSupported: false,
		WebServices:       []protocol.WebSvcMetric{},
		Findings:          []protocol.DiagFinding{},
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
				out.warn = fmt.Sprintf("性能深度快照采集失败: %v", redactErrRedacted(s, nodeID, err, redacted))
			case !resp.OK:
				out.warn = fmt.Sprintf("性能深度快照采集失败: %s", redactStr(s, nodeID, strings.TrimSpace(resp.Error), redacted))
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
				out.warn = fmt.Sprintf("Web 服务指标采集失败（已降级跳过）: %v", redactErrRedacted(s, nodeID, err, redacted))
			case !resp.OK:
				out.warn = fmt.Sprintf("Web 服务指标采集失败（已降级跳过）: %s", redactStr(s, nodeID, strings.TrimSpace(resp.Error), redacted))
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
		report.Warnings = append(report.Warnings, redactStr(s, nodeID, snapOut.warn, redacted))
	}
	if metricOut.metrics != nil {
		report.WebServices = metricOut.metrics
	} else {
		report.WebServices = []protocol.WebSvcMetric{}
	}
	if metricOut.warn != "" {
		report.Warnings = append(report.Warnings, redactStr(s, nodeID, metricOut.warn, redacted))
	}
	if snapOut.snapshot != nil {
		report.PlatformSupported = snapOut.snapshot.PlatformSupported
	}

	// 深度快照获取失败且没有任何可分析内容时，不对外返回伪报告；
	// 唯一例外：离线且已有旧缓存（staleCache），返回离线降级报告供调用方回显（不覆写缓存）。
	if snapOut.snapshot == nil {
		if !online && staleCache {
			return report
		}
		return nil
	}

	// 2. 最近 30 分钟心跳趋势（真实存储数据；PerfAnalysisReport 不含趋势字段，仅作为诊断输入）。
	recentHeartbeats := s.store.GetNodeMetricsHistory(nodeID, time.Now().Add(-perfRecentHeartbeatWindow).Unix())

	// 3. 真实规则引擎诊断（纯函数，不捏造任何数据）。S5：附上网关错误率窗口证据、
	// 加速卡观测环证据与近期告警事件（全部为预先准备好的不可变输入）。
	nowUnix := time.Now().Unix()
	diagInput := DiagnoseInput{
		NodeID:           nodeID,
		Snapshot:         report.Snapshot,
		WebServices:      report.WebServices,
		RecentHeartbeats: recentHeartbeats,
		NowUnix:          nowUnix,
	}
	if s.aiMonitor != nil {
		// P1-19：覆盖率期望值按实际生效的 AI 轮询周期计算。
		diagInput.AIGateways = s.aiMonitor.history.aiGatewayEvidenceForNode(nodeID, nowUnix, s.aiMonitor.PollIntervalSeconds())
		diagInput.Accelerators = s.aiMonitor.accelHistory.evidence(nodeID, nowUnix)
	}
	if alertStore := s.alertStore.Load(); alertStore != nil {
		if events, _ := alertStore.ListEvents(""); len(events) > 0 {
			// 仅保留本节点、且触发/解决时间落在骤升评估窗口附近的事件。
			cutoff := nowUnix - 15*60
			for _, e := range events {
				if e.NodeID != nodeID {
					continue
				}
				if e.TriggeredAtUnix < cutoff {
					continue
				}
				diagInput.RecentAlertEvents = append(diagInput.RecentAlertEvents, e)
			}
		}
	}
	findings, overall := DiagnosePerformance(diagInput)
	report.Findings = findings
	report.OverallSeverity = overall
	return report
}

// redactCredentials 用该节点已存目标凭据（s.wsTargets 中 nodeID 下所有目标的
// 非空 Password/APIKey）对字符串 s 做字面替换为 "***"。
// 所有可能把 Agent Error 拼入 502 响应或 report.Warnings 的路径都必须经过本函数，
// 杜绝任何错误回显路径泄露明文凭据。redacted=false 时直接原样返回（仅供内部按需关闭）。
func (s *Server) redactCredentials(nodeID, str string, redacted bool) string {
	if !redacted || str == "" || s == nil || s.wsTargets == nil {
		return str
	}
	for _, t := range s.wsTargets.listByNode(nodeID) {
		if t.Password != "" && strings.Contains(str, t.Password) {
			str = strings.ReplaceAll(str, t.Password, "***")
		}
		if t.APIKey != "" && strings.Contains(str, t.APIKey) {
			str = strings.ReplaceAll(str, t.APIKey, "***")
		}
	}
	return str
}

// redactErr 是 redactCredentials 的便捷包装（error 自动转字符串），
// 始终脱敏（用于所有对外回显路径）。redactErrRedacted 供 runPerfAnalysis 内部按开关使用。
func (s *Server) redactErr(nodeID string, err error) string {
	if err == nil {
		return ""
	}
	return s.redactCredentials(nodeID, err.Error(), true)
}

func redactStr(s *Server, nodeID, str string, redacted bool) string {
	return s.redactCredentials(nodeID, str, redacted)
}

func redactErrRedacted(s *Server, nodeID string, err error, redacted bool) string {
	if err == nil {
		return ""
	}
	return s.redactCredentials(nodeID, err.Error(), redacted)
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
			normalizePerfSnapshotSlices(&snap)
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

func normalizePerfSnapshotSlices(snap *protocol.PerfSnapshot) {
	if snap == nil {
		return
	}
	if snap.PerCoreCPU == nil {
		snap.PerCoreCPU = []protocol.CoreCPUStat{}
	}
	if snap.Disks == nil {
		snap.Disks = []protocol.DiskPerfStat{}
	}
	if snap.DStateProcesses == nil {
		snap.DStateProcesses = []protocol.ProcessPerfItem{}
	}
	if snap.TopCPUProcesses == nil {
		snap.TopCPUProcesses = []protocol.ProcessPerfItem{}
	}
	if snap.TopIOProcesses == nil {
		snap.TopIOProcesses = []protocol.ProcessPerfItem{}
	}
	if snap.Softirqs != nil && snap.Softirqs.PerCore == nil {
		snap.Softirqs.PerCore = []protocol.SoftirqCoreStat{}
	}
}
