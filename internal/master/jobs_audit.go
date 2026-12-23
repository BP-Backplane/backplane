// jobs_audit.go — 任务审计：终态审计、逐目标变更审计与启动对账（自 jobs_manager.go 纯结构拆分）。

package master

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// pruneAuditedLocked 有界清理审计去重表（P1-13：进程本地表绝不无界增长）：
// 超限时仅保留存储中仍存在的任务 ID。调用方持有 m.mu。
func (m *JobManager) pruneAuditedLocked() {
	if len(m.audited) <= jobsAuditedMapLimit {
		return
	}
	known := make(map[string]bool, len(m.audited))
	for _, job := range m.store.List() {
		known[job.ID] = true
	}
	for id := range m.audited {
		if !known[id] {
			delete(m.audited, id)
		}
	}
}

// auditJobFinal 为终态任务补记审计（P1-16：归因取任务私有元数据中的不可变
// 发起身份；每任务仅记一次，关停恢复审计幂等）。审计写入带 jobsSaveRetries
// 次有界重试；全部失败时撤销去重标记（可重试）并记日志；成功后持久化
// FinalAudited 标记（P1-13：重启后不重复补记）。
func (m *JobManager) auditJobFinal(auth jobAuthMeta, job BatchJob, summary string) {
	st := m.server.readAuditStore()
	if st == nil {
		return
	}
	m.mu.Lock()
	if m.audited[job.ID] {
		m.mu.Unlock()
		return
	}
	m.pruneAuditedLocked()
	m.audited[job.ID] = true
	m.mu.Unlock()
	status := AuditStatusSuccess
	if job.Status == JobStatusFailed || job.Status == JobStatusCancelled || job.Status == JobStatusInterrupted || job.Status == JobStatusPartial {
		status = AuditStatusFailed
	}
	text := summary
	if text == "" {
		text = "任务 " + job.ID + " 终态 " + job.Status
	}
	actor := auth.Actor
	if actor == "" {
		actor = job.CreatedBy
	}
	authMethod := auth.AuthMethod
	if authMethod == "" {
		authMethod = "system"
	}
	ev := AuditEvent{
		// P1-13：确定性事件 ID——AuditStore.Record 按 ID 去重，重试/重启对账
		// 绝不产生重复终态事件。
		ID:            "jfa_" + job.ID,
		TimestampUnix: time.Now().Unix(),
		Category:      AuditCategoryOperations,
		Action:        "job_final_" + job.Type,
		Target:        job.ID,
		Status:        status,
		Summary:       text,
		Actor:         actor,
		AuthMethod:    authMethod,
		CredentialID:  auth.CredentialID,
	}
	var err error
	for attempt := 0; attempt < jobsSaveRetries; attempt++ {
		if err = st.Record(ev); err == nil {
			break
		}
	}
	if err != nil {
		m.mu.Lock()
		delete(m.audited, job.ID)
		m.mu.Unlock()
		m.server.logger.Printf("warning: 任务 %s 终态审计写入失败: %v", job.ID, err)
		return
	}
	if err := m.store.MarkFinalAudited(job.ID); err != nil {
		// P1-13：标记持久化重试与审计事件去重分离——标记落盘失败时撤销去重
		// 标记，周期对账重试（Record 按确定性 ID 去重，绝不产生重复事件）。
		m.mu.Lock()
		delete(m.audited, job.ID)
		m.mu.Unlock()
		m.server.logger.Printf("warning: 任务 %s 审计标记落盘失败（保留重试义务）: %v", job.ID, err)
	}
}

// reconcileFinalAudits 启动时对账终态审计（P1-13：持久化幂等）：恢复的
// interrupted 任务与崩溃前审计写入失败的任务补记一次，绝不重复。同时重建
// 逐目标变更审计义务（P1-16）：只重建尚未完成变更审计对账（MutationAudited
// 为假）的终态服务任务，按确定性 ID（jsm_<job>_<node>）重建，Record 去重
// 保证幂等；已完成对账的任务绝不每周期重放（绝不复活已过期审计事件）。
func (m *JobManager) reconcileFinalAudits() {
	for _, job := range m.store.PendingMutationAudit() {
		auth, _ := m.store.GetAuth(job.ID)
		allDurable := true
		for _, res := range job.Results {
			if !m.auditJobNodeMutation(auth, job, res) {
				allDurable = false
			}
		}
		if allDurable {
			if err := m.store.MarkMutationAudited(job.ID); err != nil {
				m.server.logger.Printf("warning: 任务 %s 变更审计完成标记落盘失败: %v", job.ID, err)
			}
		}
	}
	for _, job := range m.store.PendingFinalAudit() {
		auth, _ := m.store.GetAuth(job.ID)
		m.auditJobFinal(auth, job, "启动对账：补记终态审计")
	}
}

// auditJobNodeMutation 为单个目标的服务变更记审计（P1-16：含歧义结果；
// 归因沿用任务发起身份）。写入带 jobsSaveRetries 次有界重试；全部失败时
// 进入待恢复审计队列（有界），由 recoveryLoop 重试（Record 按确定性 ID 去重）。
// 返回变更审计是否已持久化（去重的幂等成功同样算持久化）。
// P1-14：结果分类以结构化 outcome 为权威（与节点状态/任务摘要/导出一致）：
// contradictory/unknown 无论节点状态如何都按失败处理，绝不当作 confirmed。
func (m *JobManager) auditJobNodeMutation(auth jobAuthMeta, job BatchJob, res JobNodeResult) bool {
	st := m.server.readAuditStore()
	if st == nil {
		return false
	}
	var svc *JobServiceData
	if res.Data != nil {
		svc = res.Data.Service
	}
	// P1-16（R7）：变更结果分类——确定拒绝 / 部分执行 / 派发前失败 / 异步接受 /
	// 状态矛盾 / 取消 / 关停中断未知 / 派发后未知。
	outcome := "confirmed"
	switch {
	case svc != nil && svc.Outcome == "contradictory":
		outcome = "contradictory（返回状态与操作语义矛盾，视同失败）"
	case svc != nil && svc.Outcome == "unknown":
		outcome = "unknown（状态缺失或无法判定，执行结果未知，不自动重试）"
	case svc != nil && res.Status == JobNodeSucceeded && !svc.Confirmed && svc.Outcome == "async":
		// P1-14：仅明确过渡态（activating/deactivating）才是异步接受。
		outcome = "async_accepted（Agent 明确过渡态，仅异步接受）"
	case svc != nil && res.Status == JobNodeSucceeded && !svc.Confirmed && svc.Outcome == "":
		// P1-14：接受响应但状态观测缺失（历史文档兼容）：绝不当作异步接受。
		outcome = "unknown（状态观测缺失，执行结果未知，不自动重试）"
	case res.ErrorCode == "not_dispatched" || res.ErrorCode == "offline" || res.ErrorCode == "node_missing":
		// P1-16（R7）：派发前结束（取消/关停未启动、离线、索引越界）——变更
		// 从未执行，绝非歧义结果。
		outcome = "pre_dispatch_failed（派发前结束，变更未执行）"
	case res.Status == JobNodeCancelled:
		outcome = "cancelled（任务取消，变更结果未知，不自动重试）"
	case res.ErrorCode == "service_partial":
		// P1-16：Windows restart 停止成功、启动失败属部分执行（服务停在停止态），
		// 绝非明确拒绝。
		outcome = "partial_applied（变更部分执行：停止成功、启动失败，服务当前为停止态）"
	case res.ErrorCode == "agent_error":
		outcome = "rejected（Agent 明确拒绝）"
	case res.Status == JobNodeTimedOut:
		outcome = "ambiguous（超时，执行结果未知，不自动重试）"
	case res.ErrorCode == "credential_revoked" || res.ErrorCode == "target_ineligible" || res.ErrorCode == "persist_failed":
		outcome = "pre_dispatch_failed（派发前失败，变更未执行）"
	case res.Status == JobNodeInterrupted:
		// P1-14：关停中断的已派发变更属未知执行结果，绝不当作普通失败/拒绝。
		outcome = "unknown（Master 关停中断，执行结果未知，不自动重试）"
	case res.Status == JobNodeFailed:
		// P1-16：派发后断连/传输失败属歧义变更结果，绝不当作确定失败。
		outcome = "ambiguous（派发后连接中断或执行失败，执行结果未知，不自动重试）"
	case res.Status != JobNodeSucceeded:
		outcome = "failed"
	}
	// P1-14：审计状态由结果分类派生——confirmed/async_accepted 之外一律失败
	// （contradictory 视同失败；unknown/ambiguous 绝不当作成功）。
	status := AuditStatusFailed
	if strings.HasPrefix(outcome, "confirmed") || strings.HasPrefix(outcome, "async_accepted") {
		status = AuditStatusSuccess
	}
	actor := auth.Actor
	if actor == "" {
		actor = job.CreatedBy
	}
	// P1-16（R7）：历史重建保留原始节点完成时间戳（绝不冒充重建时刻）。
	ts := res.FinishedAtUnix
	if ts <= 0 {
		ts = time.Now().Unix()
	}
	ev := AuditEvent{
		// P1-13/P1-16：确定性 ID + Record 去重，重试幂等。
		ID:            "jsm_" + job.ID + "_" + res.NodeID,
		TimestampUnix: ts,
		Category:      AuditCategoryOperations,
		Action:        "job_service_mutation",
		NodeID:        res.NodeID,
		Target:        job.Params.Unit,
		Status:        status,
		Summary:       fmt.Sprintf("任务 %s 服务变更 %s %s@%s：%s", job.ID, job.Params.Operation, job.Params.Unit, res.NodeID, outcome),
		Actor:         actor,
		AuthMethod:    auth.AuthMethod,
		CredentialID:  auth.CredentialID,
		Detail: map[string]string{
			"job_id":    job.ID,
			"unit":      job.Params.Unit,
			"operation": job.Params.Operation,
			"node":      res.NodeID,
			"outcome":   outcome,
		},
	}
	var err error
	for attempt := 0; attempt < jobsSaveRetries; attempt++ {
		if err = st.Record(ev); err == nil {
			return true
		}
	}
	m.server.logger.Printf("warning: 任务 %s 节点 %s 变更审计写入失败（进入恢复队列）: %v", job.ID, res.NodeID, err)
	m.mu.Lock()
	if _, ok := m.pendingAudits[ev.ID]; !ok && len(m.pendingAudits) < jobsAuditedMapLimit {
		m.pendingAudits[ev.ID] = ev
	}
	m.mu.Unlock()
	return false
}

// runNode 执行单节点任务（含 panic 恢复与逐类型实现，见 jobs_runners.go）。
// P0-02：可变状态（run/job/target/node/session）由调用方在终界授权复核前
// 解析并传入，本函数到执行器之间无任何锁获取/阻塞 IO；revalidate 在类型
// 专属阻塞准备完成后、Agent 执行器调用前重跑完整终界授权复核（AI 采集用，
// 可为 nil）。
func (m *JobManager) runNode(ctx context.Context, job BatchJob, target JobNodeResult, node NodeRecord, sessionOK bool, revalidate func() error) (res JobNodeResult) {
	defer func() {
		if rec := recover(); rec != nil {
			res = JobNodeResult{
				NodeID:    target.NodeID,
				Hostname:  target.Hostname,
				Status:    JobNodeFailed,
				Error:     "执行器内部错误",
				ErrorCode: "panic",
				// R8-P2-02：panic 恢复的终态节点结果同样携带真实完成时间戳，
				// 历史重建绝不回退到重建时刻。
				FinishedAtUnix: time.Now().Unix(),
			}
		}
	}()
	return m.server.runJobNodeWith(ctx, job, target, node, sessionOK, revalidate)
}
