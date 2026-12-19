package master

// jobs_runners.go — 四类任务的节点执行实现（规格 3.5）。
//
// A service_control：复用 Agent service_control 处理器，仅 start/stop/restart；
//   Master 侧校验单元名，Agent 保留平台校验；记录确认状态 vs 异步接受；超时后
//   绝不自动重试歧义变更。
// B hardware_snapshot：复用 GetTopologyReport / disk_smart / decodeSmartReport /
//   computeInspectionHealth / healthCoverageFindings；保留拓扑原始采集时间；
//   采集成功但硬件退化仍是成功节点（健康是独立维度）。
// C ai_snapshot：AIMonitor.CollectNode（复用 ai_services_list/手工端点注入/所有权/
//   超时/监控生命周期），只存白名单字段。
// D package_check：pkg_check_updates 只读检查；老 Agent / 不支持平台记 unsupported。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"git.itouc.cn/Backplane/backplane/internal/topology"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

var serviceUnitPattern = regexp.MustCompile(`^[A-Za-z0-9@._:/-]{1,256}$`)

// errJobsDispatchRevalidate 标记类型专属准备完成后终界授权复核拒绝派发
// （P0-02）；runner 将其分类为 credential_revoked。
var errJobsDispatchRevalidate = errors.New("派发终界授权复核失败")

var jobServiceOperations = map[string]bool{"start": true, "stop": true, "restart": true}

// jobPkgManagers 与 Agent 端实际执行路径对齐（P1-15：Agent 无独立 yum 后端，
// yum 主机由 dnf 后端覆盖；Master 绝不接受无执行路径的管理器）。
var jobPkgManagers = map[string]bool{"apt": true, "dnf": true, "pacman": true, "apk": true, "zypper": true, "brew": true}

// validateJobParams 在创建时校验参数组合（规格 3.4）。
func validateJobParams(jobType string, params JobParams) error {
	switch jobType {
	case JobServiceControl:
		unit := strings.TrimSpace(params.Unit)
		if unit == "" || len(unit) > jobsMaxUnitLen || !serviceUnitPattern.MatchString(unit) {
			return errors.New("服务单元名无效（最长 256 字节，仅字母数字与 ._-/@:/）")
		}
		op := strings.TrimSpace(params.Operation)
		if !jobServiceOperations[op] {
			return errors.New("服务操作仅支持 start/stop/restart")
		}
	case JobHardwareSnapshot:
	case JobAISnapshot:
	case JobPackageCheck:
		if mgr := strings.TrimSpace(params.Manager); mgr != "" && !jobPkgManagers[strings.ToLower(mgr)] {
			return fmt.Errorf("不支持的包管理器 %q", mgr)
		}
	default:
		return fmt.Errorf("未知任务类型 %q", jobType)
	}
	return nil
}

// runJobNode 执行单节点任务并返回终态结果（自行解析节点与会话）。
func (s *Server) runJobNode(ctx context.Context, job BatchJob, target JobNodeResult) JobNodeResult {
	node, ok := s.store.GetNode(target.NodeID)
	if !ok {
		return JobNodeResult{NodeID: target.NodeID, Hostname: target.Hostname, Status: JobNodeOffline, Error: "节点不存在", ErrorCode: "node_missing"}
	}
	sessionOK := s.executor != nil && s.executor.HasSession(node.ID)
	return s.runJobNodeWith(ctx, job, target, *node, sessionOK, nil)
}

// runJobNodeWith 是派发终界已解析节点/会话后的执行入口（P0-02：绝不重复
// store.GetNode / executor.HasSession 阻塞查找）。revalidate 在类型专属阻塞
// 准备完成后、Agent 执行器调用前重跑完整终界授权复核（AI 采集用，可为 nil）。
func (s *Server) runJobNodeWith(ctx context.Context, job BatchJob, target JobNodeResult, node NodeRecord, sessionOK bool, revalidate func() error) JobNodeResult {
	res := JobNodeResult{NodeID: target.NodeID, Hostname: target.Hostname, Status: JobNodeRunning, StartedAtUnix: time.Now().Unix()}
	start := time.Now()
	res.Hostname = node.Host.Hostname
	if node.Status != graph.StatusOnline || !sessionOK {
		res.Status = JobNodeOffline
		res.Error = "Agent 未连接"
		res.ErrorCode = "offline"
		return res
	}
	nodeCtx, cancel := context.WithTimeout(ctx, time.Duration(job.TimeoutSec)*time.Second)
	defer cancel()

	var err error
	switch job.Type {
	case JobServiceControl:
		err = s.runJobServiceControl(nodeCtx, job, &res)
	case JobHardwareSnapshot:
		err = s.runJobHardwareSnapshot(nodeCtx, node, sessionOK, &res)
	case JobAISnapshot:
		err = s.runJobAISnapshot(nodeCtx, job, node, revalidate, &res)
	case JobPackageCheck:
		err = s.runJobPackageCheck(nodeCtx, job, &res)
	}
	res.DurationMs = time.Since(start).Milliseconds()
	res.FinishedAtUnix = time.Now().Unix()
	if err != nil {
		var trunc bool
		res.Error, trunc = truncateJobText(err.Error(), jobsMaxNodeOutput)
		res.Truncated = res.Truncated || trunc
		switch {
		case errors.Is(nodeCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded):
			res.Status = JobNodeTimedOut
			res.ErrorCode = "timeout"
			if job.Type == JobServiceControl {
				res.Output = "执行结果未知（超时后不自动重试）"
			}
		case errors.Is(err, context.Canceled) || nodeCtx.Err() != nil:
			// P1-12：节点上下文已取消（操作者取消/关停）时，传输层的普通断连
			// 错误（hub 把取消映射为普通流错误）同样归类 cancelled，绝不当失败。
			res.Status = JobNodeCancelled
			res.ErrorCode = "cancelled"
		default:
			res.Status = JobNodeFailed
			switch {
			case errors.Is(err, errJobsDispatchRevalidate):
				// P0-02：类型专属准备完成后的终界授权复核拒绝派发。
				res.ErrorCode = "credential_revoked"
			case job.Type == JobServiceControl:
				// P1-16：service_control 派发后的传输/断连失败属歧义变更结果。
				res.ErrorCode = "mutation_outcome_unknown"
				res.Output = "执行结果未知（派发后连接中断或执行失败，不自动重试）"
			}
		}
	}
	return res
}

func (s *Server) runJobServiceControl(ctx context.Context, job BatchJob, res *JobNodeResult) error {
	unit := strings.TrimSpace(job.Params.Unit)
	op := strings.TrimSpace(job.Params.Operation)
	resp, err := s.executor.ExecuteCommand(ctx, res.NodeID, protocol.CommandRequest{
		Action: "service_control",
		Params: map[string]any{"unit": unit, "operation": op},
	})
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("节点未返回执行结果")
	}
	var trunc bool
	res.Output, trunc = truncateJobText(resp.Output, jobsMaxNodeOutput)
	res.Truncated = res.Truncated || trunc
	data := &JobServiceData{Unit: unit, Operation: op}
	if resp.OK {
		res.Status = JobNodeSucceeded
		// Linux Agent 返回嵌套 service 数据（systemctl show 解析结果）；
		// 旧版/其他平台的扁平 confirmed/state 形态继续兼容。
		// P1-14：操作专属确认——start/restart 期望 active/running，stop 期望
		// inactive/failed；状态与操作不符或状态缺失只记异步接受（Confirmed=false）。
		if raw, ok := resp.Data["service"]; ok && raw != nil {
			b, mErr := json.Marshal(raw)
			if mErr == nil {
				var svc struct {
					ActiveState string `json:"active_state"`
					SubState    string `json:"sub_state"`
				}
				if json.Unmarshal(b, &svc) == nil {
					state := svc.ActiveState
					if state == "" {
						state = svc.SubState
					}
					if state != "" {
						data.Confirmed, data.Outcome = confirmServiceState(op, state)
						data.State = state
					}
				}
			}
		}
		if state, ok := resp.Data["state"].(string); ok && state != "" {
			data.State = state
			data.Confirmed, data.Outcome = confirmServiceState(op, state)
		} else if raw, ok := resp.Data["confirmed"].(bool); ok && data.State == "" {
			// 旧版扁平形态且无状态：沿用 Agent 的 confirmed 标志。
			data.Confirmed = raw
			if raw {
				data.Outcome = "confirmed"
			} else {
				data.Outcome = "unknown"
			}
		}
		if data.Outcome == "" {
			// P1-14（R6）：接受响应但操作后状态观测缺失/为 null/为空——无法建立
			// 有意的异步接受，按 unknown 分类（与显式 unknown 一致），绝不发布
			// succeeded/async_accepted。仅明确过渡态（activating/deactivating）
			// 才是 async。
			data.Outcome = "unknown"
		}
		// P1-14：outcome 分类一致传导到节点状态——contradictory（状态与操作
		// 矛盾）与 unknown（状态缺失/无法判定）绝不发布成功，任务摘要/进度/
		// 审计/导出随节点状态自然收敛。
		switch data.Outcome {
		case "contradictory":
			res.Status = JobNodeFailed
			res.ErrorCode = "outcome_contradictory"
			res.Error = "服务状态与操作语义矛盾（视同失败）"
		case "unknown":
			res.Status = JobNodeFailed
			res.ErrorCode = "outcome_unknown"
			res.Error = "服务状态缺失或无法判定，执行结果未知（不自动重试）"
		}
	} else {
		res.Status = JobNodeFailed
		// P1-16：Agent 显式 Code 透传（service_partial 等），无 Code 才是明确拒绝。
		res.ErrorCode = resp.Code
		if res.ErrorCode == "" {
			res.ErrorCode = "agent_error"
		}
		res.Error, trunc = truncateJobText(resp.Error, jobsMaxNodeOutput)
		res.Truncated = res.Truncated || trunc
	}
	res.Data = &JobNodeData{Service: data}
	return nil
}

// confirmServiceState 按操作语义判定返回状态并给出精确分类（P1-14）：
//   - confirmed：start/restart 后 active/running；stop 后 inactive/dead；
//   - async：过渡态（activating/deactivating），仅异步接受；
//   - contradictory：状态与操作矛盾（start 后 inactive/failed、stop 后
//     active/activating/failed）；
//   - unknown：状态缺失或无法判定。
func confirmServiceState(op, state string) (bool, string) {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "":
		return false, "unknown"
	}
	switch op {
	case "start", "restart":
		switch strings.ToLower(strings.TrimSpace(state)) {
		case "active", "running":
			return true, "confirmed"
		case "activating":
			return false, "async"
		case "inactive", "failed":
			return false, "contradictory"
		}
	case "stop":
		switch strings.ToLower(strings.TrimSpace(state)) {
		case "inactive", "dead":
			return true, "confirmed"
		case "deactivating", "stopping":
			return false, "async"
		case "active", "running", "activating", "failed":
			return false, "contradictory"
		}
	}
	return false, "unknown"
}

// runJobHardwareSnapshot 执行硬件快照采集。P0-02：会话有效性由派发终界已解析
// 的 sessionOK 决定，绝不重复 executor.HasSession 阻塞查找。
func (s *Server) runJobHardwareSnapshot(ctx context.Context, node NodeRecord, sessionOK bool, res *JobNodeResult) error {
	categories := []string{"raid", "smart", "network", "firmware", "pressure"}
	var smartReport *topology.DiskManagementReport
	var smartErr error
	if sessionOK {
		resp, err := s.executor.ExecuteCommand(ctx, node.ID, protocol.CommandRequest{Action: "disk_smart"})
		switch {
		case err != nil:
			smartErr = err
		case resp == nil || !resp.OK:
			msg := "disk_smart 采集失败"
			if resp != nil && strings.TrimSpace(resp.Error) != "" {
				msg = resp.Error
			}
			smartErr = errors.New(msg)
		default:
			smartReport = decodeSmartReport(resp)
			if smartReport == nil {
				smartErr = errors.New("disk_smart 结果解析失败")
			}
		}
	}
	covs := s.computeInspectionHealth(node, categories, smartReport)
	hw := &JobHardwareData{Health: covs, Findings: healthCoverageFindings(covs)}
	if rep, ok := s.store.GetTopologyReport(node.ID); ok {
		hw.TopologyCollectedAtUnix = rep.CollectedAt
		// 加速卡显式输出：温度/显存/ECC（规格 3.5B）。
		for _, g := range rep.GPUMetrics {
			hw.GPUs = append(hw.GPUs, JobAIGPUData{
				Name:       g.Name,
				UtilPct:    g.UtilGPU,
				MemUsedMB:  g.MemUsedMB,
				MemTotalMB: g.MemTotalMB,
				ECCErr:     g.ECCCorrected + g.ECCUncorrected,
				TempC:      g.TempC,
			})
		}
	}
	if smartErr != nil {
		// P1-14：结构化发现摘要同样受输出上限约束（省略 SMART 超长错误）。
		summary, _ := truncateJobText("disk_smart 采集失败："+smartErr.Error(), jobsMaxNodeOutput)
		hw.Findings = append(hw.Findings, nodeInspectionFinding{Check: "smart", Severity: "warning", Summary: summary})
	}
	res.Data = &JobNodeData{Hardware: hw}
	// P1-14：SMART 采集失败（含超时/取消传播）不再产出成功目标。
	if nodeCtxErr := ctx.Err(); nodeCtxErr != nil {
		return nodeCtxErr
	}
	if smartErr != nil {
		res.Status = JobNodeFailed
		res.ErrorCode = "smart_collect_failed"
		var trunc bool
		res.Error, trunc = truncateJobText("disk_smart 采集失败："+smartErr.Error(), jobsMaxNodeOutput)
		res.Truncated = res.Truncated || trunc
		return nil
	}
	res.Status = JobNodeSucceeded
	res.Output = fmt.Sprintf("硬件快照完成（%d 项健康类别）", len(covs))
	return nil
}

// runJobAISnapshot 执行 AI 快照采集。P0-02：CollectNode 的全部阻塞准备
// （采集锁/节点查找/会话查找/手工端点注入）完成后、Agent 执行器调用前，通过
// revalidate 回调重跑完整终界授权复核。
func (s *Server) runJobAISnapshot(ctx context.Context, job BatchJob, node NodeRecord, revalidate func() error, res *JobNodeResult) error {
	if s.aiMonitor == nil {
		return errors.New("AI 监控未初始化")
	}
	snap, err := s.aiMonitor.CollectNodeWithRevalidate(ctx, node.ID, revalidate)
	if err != nil {
		return err
	}
	data := &JobAISnapshotData{CollectedAtUnix: snap.CollectedAtUnix}
	now := time.Now().Unix()
	const gatewayWindowSec = 3600
	gwFrom := now - gatewayWindowSec
	for _, svc := range snap.Services {
		item := JobAIServiceData{
			Name:       svc.Name,
			Engine:     svc.Engine,
			Health:     svc.Status,
			Ready:      svc.Status == "healthy" || svc.Status == "running",
			ModelCount: len(svc.Models),
		}
		if svc.Metrics != nil {
			item.RequestsRun = svc.Metrics.RequestsRunning
			item.RequestsWait = svc.Metrics.RequestsWaiting
			item.TTFTMs = svc.Metrics.AvgTTFTMs
			item.TPOTMs = svc.Metrics.AvgTPOTMs
			item.Throughput = svc.Metrics.GenToksPerSec
			item.KVCachePct = svc.Metrics.KVCacheUsagePct
		}
		if svc.Gateway != nil {
			item.GatewayMode = svc.Gateway.Mode
			item.GatewayActive = svc.Gateway.ActiveCount
		}
		// P1-14：网关窗口摘要用共享历史的 1h 窗口增量（绝非生命周期累计计数）。
		if svc.Gateway != nil {
			aggs := s.aiMonitor.history.gatewayWindowAggs(node.ID, svc.ID, gwFrom, now)
			var req, errs float64
			var valid bool
			for _, a := range aggs {
				req += a.req
				errs += a.errs
				valid = valid || a.valid > 0
			}
			if valid {
				item.GatewayRequests = req
				item.GatewayErrors = errs
				item.GatewayWindowSec = gatewayWindowSec
				if req > 0 {
					item.GatewayErrorRatePct = errs * 100 / req
				}
			}
		}
		data.Services = append(data.Services, item)
	}
	for _, gpu := range snap.GPUs {
		data.GPUs = append(data.GPUs, JobAIGPUData{
			Name:       gpu.Name,
			UtilPct:    gpu.UtilGPU,
			MemUsedMB:  gpu.MemUsedMB,
			MemTotalMB: gpu.MemTotalMB,
			ECCErr:     gpu.ECCCorrected + gpu.ECCUncorrected,
			TempC:      gpu.TempC,
		})
	}
	// 既有回归发现（历史足够时才出现；1h 窗口，节点级）。P1-14：排除
	// informational 的覆盖不足提示，只附实际回归/告警发现。
	reg := s.evaluateAIRegressions("1h", 3600, node.ID, "", nil, now)
	for _, f := range reg.Findings {
		if f.Severity == "info" {
			continue
		}
		data.Regressions = append(data.Regressions, JobAIRegressionData{
			ServiceID:   f.ServiceID,
			ServiceName: f.ServiceName,
			Metric:      f.Metric,
			Severity:    f.Severity,
			Current:     f.Current,
			Baseline:    f.Baseline,
			ChangePct:   f.ChangePct,
			Message:     f.Message,
		})
	}
	res.Data = &JobNodeData{AI: data}
	res.Status = JobNodeSucceeded
	res.Output = fmt.Sprintf("AI 快照完成（%d 个服务）", len(data.Services))
	return nil
}

func (s *Server) runJobPackageCheck(ctx context.Context, job BatchJob, res *JobNodeResult) error {
	params := map[string]any{}
	if mgr := strings.TrimSpace(job.Params.Manager); mgr != "" {
		params["manager"] = strings.ToLower(mgr)
	}
	resp, err := s.executor.ExecuteCommand(ctx, res.NodeID, protocol.CommandRequest{Action: protocol.ActionPkgCheckUpdates, Params: params})
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("节点未返回检查结果")
	}
	var trunc bool
	res.Output, trunc = truncateJobText(resp.Output, jobsMaxNodeOutput)
	res.Truncated = res.Truncated || trunc
	// P1-15/P1-16：Agent 显式报告的执行失败（pkg_check_failed）记节点失败，
	// 绝不混入 unsupported（后端不可用）语义。
	if !resp.OK && resp.Code == "pkg_check_failed" {
		res.Status = JobNodeFailed
		res.ErrorCode = "check_failed"
		var trunc bool
		res.Error, trunc = truncateJobText(resp.Error, jobsMaxNodeOutput)
		res.Truncated = res.Truncated || trunc
		return nil
	}
	var check protocol.PackageUpdateCheck
	if resp.OK && resp.Data != nil {
		if raw, ok := resp.Data["pkg_check"]; ok && raw != nil {
			b, mErr := json.Marshal(raw)
			if mErr == nil && json.Unmarshal(b, &check) == nil {
				res.Data = &JobNodeData{Package: &check}
			}
		}
	}
	if res.Data == nil {
		// 老 Agent 不识别动作 / 无结构化结果：per-node unsupported，不中断其他目标。
		reason := resp.Error
		if reason == "" {
			reason = "Agent 未返回包检查结果（可能为旧版本）"
		}
		res.Status = JobNodeUnsupported
		res.ErrorCode = "unsupported"
		var trunc bool
		res.Output, trunc = truncateJobText(reason, jobsMaxNodeOutput)
		res.Truncated = res.Truncated || trunc
		return nil
	}
	if !check.Supported {
		res.Status = JobNodeUnsupported
		res.ErrorCode = "unsupported"
		if check.UnavailableReason != "" {
			var trunc bool
			res.Output, trunc = truncateJobText(check.UnavailableReason, jobsMaxNodeOutput)
			res.Truncated = res.Truncated || trunc
		}
		return nil
	}
	res.Status = JobNodeSucceeded
	return nil
}

// truncateJobText 按字节上限截断节点文本输出（回退到 rune 边界，不产生替换符），
// 返回截断文本与是否发生截断。P1-14/P1-17：省略号（UTF-8 3 字节）计入上限，截断后
// 总长度绝不超 max，与文档化的 ≤64KiB 契约一致。
func truncateJobText(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	const ellipsis = "…" // 3 字节
	cut := max - len(ellipsis)
	if cut < 0 {
		cut = 0
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis, true
}
