// jobs_run.go — 任务执行编排：runJob/runNodeWorker、派发终界一致授权决策与节点结果落盘（自 jobs_manager.go 纯结构拆分）。

package master

import (
	"context"
	"errors"
	"fmt"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"sync"
	"sync/atomic"
	"time"
)

func (m *JobManager) runJob(ctx context.Context, jobID string) {
	run, ok := m.lookupRun(jobID)
	if !ok {
		m.wg.Done()
		return
	}
	defer m.releaseWg(run)
	// run 保留在 m.runs 中直到终态落盘，markNode/applyNodeResult/Cancel 才能
	// 找到运行态；结束时再摘除，并归还活动槽位。终态落盘失败的任务保留供
	// 恢复路径接管（P1-09）。
	defer func() {
		m.mu.Lock()
		if !run.persistFailed {
			delete(m.runs, jobID)
		}
		m.active--
		m.mu.Unlock()
	}()
	defer run.cancel()

	auth, _ := m.store.GetAuth(jobID)
	job := run.snapshot()
	if _, err := m.server.jobsRevalidateCredential(auth, job.Type); err != nil {
		m.finishJobAuthFailure(run, auth, err)
		return
	}

	run.mu.Lock()
	if run.job.Status == JobStatusQueued {
		// P1-12：绝不把已取消（cancelling）的任务覆写为 running。
		run.job.Status = JobStatusRunning
		run.job.StartedAtUnix = time.Now().Unix()
		run.rev++
		recomputeJobProgress(&run.job)
	}
	running := cloneBatchJob(run.job)
	// R3-P1-03：修订号与快照在同一临界区内原子捕获，saveRunLocked 绝不跨
	// 临界区读取 run.rev（并发取消会递增修订号）。
	runningRev := run.rev
	run.mu.Unlock()
	_ = m.saveRunLocked(running, runningRev, auth, "")

	// P1-10：固定 worker 池（worker 数 = concurrency）从索引通道领取节点，
	// 绝不逐目标创建 goroutine。
	idxCh := make(chan int, len(running.Results))
	for i := range running.Results {
		idxCh <- i
	}
	close(idxCh)
	workers := running.Concurrency
	if workers <= 0 {
		workers = 1
	}
	var nodeWG sync.WaitGroup
	// P1-16：任何节点的变更审计未持久化交付时，任务绝不标记完成标记——
	// 周期对账重建未交付义务（Record 按确定性 ID 去重）。
	var auditMu sync.Mutex
	auditDurable := true
	for w := 0; w < workers; w++ {
		nodeWG.Add(1)
		go func() {
			defer nodeWG.Done()
			for idx := range idxCh {
				if !m.runNodeWorker(ctx, run, auth, running, idx) {
					auditMu.Lock()
					auditDurable = false
					auditMu.Unlock()
				}
			}
		}()
	}
	nodeWG.Wait()

	m.mu.Lock()
	shutdown := m.closed
	m.mu.Unlock()
	run.mu.Lock()
	// R8-P2-02：终态兜底循环为任务与每个新终态节点赋同一真实完成时间戳。
	now := time.Now().Unix()
	cancelling := run.job.Status == JobStatusCancelling
	for i := range run.job.Results {
		if isJobNodeTerminalStatus(run.job.Results[i].Status) {
			continue
		}
		if cancelling {
			run.job.Results[i].Status = JobNodeCancelled
			run.job.Results[i].Error = "任务取消"
		} else {
			run.job.Results[i].Status = JobNodeInterrupted
			run.job.Results[i].Error = "Master 关停，执行结果未知"
		}
		run.job.Results[i].FinishedAtUnix = now
	}
	// P1-12：关停驱动的结束记 interrupted，绝不当作普通取消/失败/部分成功。
	if shutdown && !cancelling {
		run.job.Status = JobStatusInterrupted
	} else {
		run.job.Status = jobTerminalSummary(run.job)
	}
	run.job.FinishedAtUnix = now
	run.rev++
	recomputeJobProgress(&run.job)
	final := cloneBatchJob(run.job)
	finalRev := run.rev
	saveErr := m.saveRunLocked(final, finalRev, auth, "")
	if saveErr != nil {
		run.persistFailed = true
		// P1-09：终态落盘失败时终态审计延后到恢复队列重试成功后补记。
		m.requeuePendingSaveLocked(final.ID, jobPendingSave{
			job: final, rev: finalRev, auth: auth, attempts: 1,
			finalAudit: "任务终态落盘失败：" + saveErr.Error(),
		})
	}
	run.mu.Unlock()
	if saveErr == nil {
		m.auditJobFinal(auth, final, "")
		// P1-16：全部 worker 完成且终态落盘成功后，仅当每个节点的变更审计
		// 都已持久化交付时才标记完成标记；未交付义务留在待恢复审计队列，
		// 周期对账重建（Record 去重兜底）。
		if final.Type == JobServiceControl {
			if !auditDurable {
				m.server.logger.Printf("warning: 任务 %s 变更审计未全部持久化，完成标记延后到周期对账", final.ID)
			} else if err := m.store.MarkMutationAudited(final.ID); err != nil {
				m.server.logger.Printf("warning: 任务 %s 变更审计完成标记落盘失败: %v", final.ID, err)
			}
		}
	}
}

// runNodeWorker 执行单节点派发全流程：全局信号量 → 取消感知单元锁 → 取消与
// admission 复查 → admission 持久化（阻塞准备）→ 可变状态获取（snapshot +
// 会话查找）→ 一致终界授权决策（节点快照/凭据/节点快照重读同轮）→ 执行 →
// 结果落盘 + 逐目标变更审计。
// P0-02：全部阻塞的锁/IO 获取（单元锁等待、admission 持久化、snapshot、节点
// 查找、会话查找）都在终界授权复核之前完成；一致授权决策（jobsAuthCoherent
// Decision）把节点快照与凭据复核绑定到同一轮，复核与进入执行器之间无任何
// 阻塞操作，已解析的节点直接传入执行器（执行器绝不重复 GetNode/HasSession）。
// 类型专属准备（AI 采集锁/节点/会话/手工端点）中的阻塞查找之后、Agent 执行
// 器调用之前，通过 revalidate 回调重跑同一完整一致复核。
// 返回本节点的变更审计义务是否已持久化（非服务任务恒为 true；P1-16：任何
// 节点审计未持久化时任务绝不标记 MutationAudited）。
func (m *JobManager) runNodeWorker(ctx context.Context, run *jobRunState, auth jobAuthMeta, running BatchJob, idx int) bool {
	select {
	case m.idle <- struct{}{}:
		defer func() { <-m.idle }()
	case <-ctx.Done():
		return m.idleNodeWorker(run, auth, running, idx)
	}
	if ctx.Err() != nil {
		return m.idleNodeWorker(run, auth, running, idx)
	}
	if running.Type == JobServiceControl {
		m.mu.Lock()
		held := m.admissionHeld
		m.mu.Unlock()
		if held {
			return m.failNodeWorker(run, auth, running, idx, JobNodeFailed, "任务状态持久化降级，服务变更准入已挂起", "persist_failed")
		}
		key := running.Results[idx].NodeID + "|" + jobsNormalizeUnit(running.Params.Unit)
		release, err := m.units.acquire(key, ctx)
		if err != nil {
			return m.idleNodeWorker(run, auth, running, idx)
		}
		defer release()
		// P1-12：锁获取后立即复查取消，再进入 admission 与派发。
		if ctx.Err() != nil {
			return m.idleNodeWorker(run, auth, running, idx)
		}
		// P1-09：服务锁获取后复查 admission——等锁期间其他 worker 挂起准入的
		// worker 绝不继续派发。
		m.mu.Lock()
		held = m.admissionHeld
		m.mu.Unlock()
		if held {
			return m.failNodeWorker(run, auth, running, idx, JobNodeFailed, "任务状态持久化降级，服务变更准入已挂起", "persist_failed")
		}
	}
	// 变更派发前持久化 admission（P1-09）：落盘失败绝不派发；持久化降级
	// （admissionHeld）由 saveRunLocked 集中挂起。
	if !m.admitNode(run, auth, idx) {
		return m.failNodeWorker(run, auth, running, idx, JobNodeFailed, "任务状态持久化失败，变更未派发", "persist_failed")
	}
	// P0-02：可变状态获取（snapshot）先于终界授权复核完成。
	job := run.snapshot()
	if idx >= len(job.Results) {
		return m.failNodeWorker(run, auth, running, idx, JobNodeFailed, "节点索引越界", "node_missing")
	}
	target := job.Results[idx]
	// P0-02：阻塞会话查找在终界授权复核之前完成，解析结果直接传入执行器
	// （执行器绝不重复查找）。
	sessionOK := m.server.executor != nil && m.server.executor.HasSession(target.NodeID)
	// P0-02/R9：一致终界授权决策——节点快照、凭据复核、节点快照重读在同一
	// 决策内完成；凭据复核（可能阻塞在授权锁）期间节点分组/在线状态变化时
	// 重跑完整凭据+节点读取（有界重试），目标复核使用与凭据复核同轮的最新
	// 快照，绝不放行混合快照。
	// P0-02/R10：一致终界授权决策——节点快照（含 nodeMetaRev）、凭据复核与
	// 节点快照重读（含 nodeMetaRev）在同一决策内完成，并以 authRev 线性化
	// 凭据观测；任一修订变化（含 ABA 转换）即重跑完整决策（有界重试），
	// 目标复核使用与凭据复核同轮的最新快照，绝不放行混合快照。
	snap, err := m.jobsAuthCoherentDecision(auth, running.Type, target, m.authGateMain)
	if err != nil {
		code := "credential_revoked"
		if errors.Is(err, errJobsAuthSnapshotUnstable) {
			code = "target_ineligible"
		}
		return m.failNodeWorker(run, auth, running, idx, JobNodeFailed, err.Error(), code)
	}
	// 主派发路径：分组/作用域复核先行（离线分类由下方 offline 判定保持既有
	// 错误码）；在线资格强制在 revalidate 回调与准入复核路径（requireOnline）。
	if err := m.server.jobsRevalidateTarget(auth, job, snap.rec, snap.ok, snap.tok, false); err != nil {
		return m.failNodeWorker(run, auth, running, idx, JobNodeFailed, err.Error(), "target_ineligible")
	}
	if ctx.Err() != nil {
		return m.idleNodeWorker(run, auth, running, idx)
	}
	// P1-09/P0-02/R10：最终变更边界复查——admission 持久化/快照获取/节点会话
	// 查找/终界复核期间其他 worker 可能已挂起准入；服务变更在真正进入执行器
	// 前最后一次复查。等 m.mu 期间节点/授权修订变化时释放锁重跑一致授权决策。
	if running.Type == JobServiceControl {
		snap, err = m.serviceControlAdmissionRecheck(auth, running.Type, snap, target, m.authGateMain)
		if err != nil {
			code := "credential_revoked"
			if errors.Is(err, errJobsAuthSnapshotUnstable) {
				code = "target_ineligible"
			}
			if errors.Is(err, errJobsAdmissionHeld) {
				code = "persist_failed"
			}
			return m.failNodeWorker(run, auth, running, idx, JobNodeFailed, err.Error(), code)
		}
		if err := m.server.jobsRevalidateTarget(auth, job, snap.rec, snap.ok, snap.tok, false); err != nil {
			return m.failNodeWorker(run, auth, running, idx, JobNodeFailed, err.Error(), "target_ineligible")
		}
	}
	if !snap.ok || snap.rec.Status != graph.StatusOnline || !sessionOK {
		return m.failNodeWorker(run, auth, running, idx, JobNodeOffline, "Agent not connected", "offline")
	}
	// P0-02/R9：类型专属准备（AI 采集）完成后的 revalidate 回调重跑同一完整
	// 一致终界授权决策（凭据 + 目标 + admission），Agent 执行器调用前生效。
	revalidate := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		resnap, err := m.jobsAuthCoherentDecision(auth, running.Type, target, m.authGateRevalidate)
		if err != nil {
			return fmt.Errorf("%w: %v", errJobsDispatchRevalidate, err)
		}
		// R11-P1-01：AI 采集回调强制在线资格（采集期间节点可能已离线）。
		if err := m.server.jobsRevalidateTarget(auth, job, resnap.rec, resnap.ok, resnap.tok, true); err != nil {
			return fmt.Errorf("%w: %v", errJobsDispatchRevalidate, err)
		}
		// P0-02/R11：AI 采集阻塞准备完成后复核 PAT 自然过期期限（采集期间
		// 期限可能已跨越；修订线性化覆盖不到墙钟期限）。
		if jobsTokenExpired(resnap.tok) {
			return fmt.Errorf("%w: %v", errJobsDispatchRevalidate, errJobsCredentialExpired)
		}
		if running.Type == JobServiceControl {
			resnap, err = m.serviceControlAdmissionRecheck(auth, running.Type, resnap, target, m.authGateRevalidate)
			if err != nil {
				return fmt.Errorf("%w: %v", errJobsDispatchRevalidate, err)
			}
			if err := m.server.jobsRevalidateTarget(auth, job, resnap.rec, resnap.ok, resnap.tok, true); err != nil {
				return fmt.Errorf("%w: %v", errJobsDispatchRevalidate, err)
			}
		}
		return nil
	}
	res := m.runNode(ctx, job, target, snap.rec, sessionOK, revalidate)
	// P1-12：关停驱动的取消一律记 interrupted（执行结果未知）。
	if res.Status == JobNodeCancelled && m.isShutdown() {
		res.Status = JobNodeInterrupted
		res.Error = "Master 关停，执行结果未知"
		res.ErrorCode = "shutdown"
	}
	// P1-09：结果落盘失败的准入挂起由 saveRunLocked 集中处理。
	m.applyNodeResult(run, auth, idx, res)
	// 逐目标服务变更审计（P1-16，含歧义结果）；返回值决定任务完成标记。
	if running.Type == JobServiceControl {
		return m.auditJobNodeMutation(auth, running, res)
	}
	return true
}

// errJobsAuthSnapshotUnstable 标记派发终界凭据复核期间节点/授权状态持续变化、
// 一致快照无法建立（P0-02/R9/R10）：fail closed。
var errJobsAuthSnapshotUnstable = errors.New("派发终界授权快照不稳定")

// errJobsAdmissionHeld 标记服务变更准入挂起（任务状态持久化降级）。
var errJobsAdmissionHeld = errors.New("任务状态持久化降级，服务变更准入已挂起")

// errJobsCredentialExpired 标记 PAT 自然过期（P0-02/R11）：ExpiresAt 是墙钟
// 期限，修订线性化（nodeMetaRev/authRev）覆盖不到它，最终授权决策必须在
// 阻塞窗口结束后复核凭据期限。
var errJobsCredentialExpired = errors.New("令牌已自然过期")

// jobsTokenExpired 报告 PAT 是否已自然过期（P0-02/R11）。tok 为 nil（Cookie
// 路径）或 ExpiresAt == 0（无期限）时不视为过期。
func jobsTokenExpired(tok *apiToken) bool {
	return tok != nil && tok.ExpiresAt != 0 && tok.ExpiresAt < time.Now().Unix()
}

// jobsAuthCoherentAttempts 是一致终界授权决策与服务变更准入复核的快照重跑
// 次数上限（P0-02/R9/R10）。
const jobsAuthCoherentAttempts = 4

// jobsAuthGate 是派发终界一致授权决策的确定性门（P0-02/R9/R10 测试注入）：
// entered/gate 在节点快照预读之后、凭据复核之前发信号并阻塞；entered2/gate2
// 在凭据复核通过之后、第二次节点快照重读之前发信号并阻塞（可为 nil）。
// release 幂等（sync.Once），同时释放两道门。attempts 统计一致决策的 wait
// 进入次数（每次尝试一次），供 R11-P2-03 断言重跑确实发生。
type jobsAuthGate struct {
	entered  chan struct{}
	gate     chan struct{}
	entered2 chan struct{}
	gate2    chan struct{}
	once     sync.Once
	attempts atomic.Int64
}

func (g *jobsAuthGate) release() {
	g.once.Do(func() {
		close(g.gate)
		if g.gate2 != nil {
			close(g.gate2)
		}
	})
}

func (g *jobsAuthGate) wait() {
	g.attempts.Add(1)
	g.entered <- struct{}{}
	<-g.gate
}

func (g *jobsAuthGate) waitSecond() {
	if g == nil || g.entered2 == nil {
		return
	}
	g.entered2 <- struct{}{}
	<-g.gate2
}

// jobsAuthSnapshot 是派发终界一致授权决策的快照（P0-02/R9/R10）：节点记录、
// 节点存续标志、存活凭据与两个线性化修订计数（nodeRev/authRev）在同一轮
// 决策内固化，供目标复核与准入复核立即使用（其后无任何阻塞操作）。
type jobsAuthSnapshot struct {
	rec     NodeRecord
	ok      bool
	tok     *apiToken
	nodeRev uint64
	authRev uint64
}

// jobsAuthCoherentDecision 是派发终界的一致授权决策（P0-02/R9/R10）：节点快照
// 预读、凭据复核与节点快照重读在同一决策内完成，并以两个严格单调修订计数
// 线性化（P0-02/R10）：
//   - nodeMetaRev（store）：SaveNode/UpdateNodeMeta/SetNodeStatus/DeleteNode
//     与 UpdateHeartbeat/MarkOfflineIfExpired 的在线状态实际转换（R11-P1-01）
//     递增；与节点读取同临界区采样。
//   - authRev（ConsoleAuth）：用户/角色/密码/删除与令牌创建/撤销/更新递增。
//
// 仅当 nodeRev1 == nodeRev2 且 authRev1 == authRev2 时接受本轮快照：凭据复核
// 阻塞在授权锁期间发生的任何凭据变更、以及 prod → dev → prod 的 ABA 分组
// 转换（值相等但修订不等）都被 100% 检出并重跑完整决策（至多
// jobsAuthCoherentAttempts 次），持续不稳定 fail closed。修订相等时还须复核
// PAT 自然过期期限（P0-02/R11：墙钟期限不被修订线性化覆盖）。返回的快照与
// 凭据复核同轮，供 jobsRevalidateTarget 立即使用（其后无任何阻塞操作）。
// gate 为测试确定性门（生产为 nil）。
func (m *JobManager) jobsAuthCoherentDecision(auth jobAuthMeta, jobType string, target JobNodeResult, gate *jobsAuthGate) (jobsAuthSnapshot, error) {
	for attempt := 0; attempt < jobsAuthCoherentAttempts; attempt++ {
		before, nodeRev1, beforeOK := m.server.store.GetNodeWithRev(target.NodeID)
		authRev1 := m.server.jobsAuthRev()
		if gate != nil {
			gate.wait()
		}
		tok, err := m.server.jobsRevalidateCredential(auth, jobType)
		if err != nil {
			return jobsAuthSnapshot{nodeRev: nodeRev1, authRev: authRev1}, err
		}
		if gate != nil {
			gate.waitSecond()
		}
		_, nodeRev2, _ := m.server.store.GetNodeWithRev(target.NodeID)
		authRev2 := m.server.jobsAuthRev()
		if nodeRev1 == nodeRev2 && authRev1 == authRev2 {
			// P0-02/R11：自然过期是墙钟期限，修订相等不能证明凭据仍存活；
			// 阻塞窗口（凭据复核/第二次节点重读）结束后接受快照前复核期限。
			if jobsTokenExpired(tok) {
				return jobsAuthSnapshot{tok: tok, nodeRev: nodeRev1, authRev: authRev1}, errJobsCredentialExpired
			}
			var rec NodeRecord
			if beforeOK {
				rec = *before
			}
			return jobsAuthSnapshot{rec: rec, ok: beforeOK, tok: tok, nodeRev: nodeRev1, authRev: authRev1}, nil
		}
		// 凭据复核窗口内节点修订或授权修订已变化（含 ABA 转换）：重跑完整决策。
	}
	return jobsAuthSnapshot{}, errJobsAuthSnapshotUnstable
}

// serviceControlAdmissionRecheck 是服务变更在 m.mu 准入锁上的最终复核
// （P0-02/R10）：一致终界授权决策之后、进入执行器之前获取 m.mu 复查
// admissionHeld；等锁期间节点修订或授权修订变化时释放 m.mu 并重跑一致授权
// 决策（有界重试），admission 挂起时返回 errJobsAdmissionHeld。
func (m *JobManager) serviceControlAdmissionRecheck(auth jobAuthMeta, jobType string, snap jobsAuthSnapshot, target JobNodeResult, gate *jobsAuthGate) (jobsAuthSnapshot, error) {
	var err error
	for attempt := 0; attempt < jobsAuthCoherentAttempts; attempt++ {
		if m.admissionGate != nil {
			select {
			case m.admissionGate <- struct{}{}:
			default:
			}
			<-m.admissionRelease
		}
		m.mu.Lock()
		held := m.admissionHeld
		m.mu.Unlock()
		if held {
			return snap, errJobsAdmissionHeld
		}
		_, curNodeRev, _ := m.server.store.GetNodeWithRev(target.NodeID)
		curAuthRev := m.server.jobsAuthRev()
		if curNodeRev == snap.nodeRev && curAuthRev == snap.authRev {
			// P0-02/R11：等准入锁可能跨过 PAT 自然过期期限；修订相等时
			// 接受快照前复核凭据期限。
			if jobsTokenExpired(snap.tok) {
				return snap, errJobsCredentialExpired
			}
			return snap, nil
		}
		// 等 m.mu 期间节点/授权状态已变化：重跑一致授权决策后再复查。
		snap, err = m.jobsAuthCoherentDecision(auth, jobType, target, gate)
		if err != nil {
			return snap, err
		}
	}
	return snap, errJobsAuthSnapshotUnstable
}

// idleNodeWorker 结束未派发节点（取消/关停中断路径）并记变更审计。
func (m *JobManager) idleNodeWorker(run *jobRunState, auth jobAuthMeta, running BatchJob, idx int) bool {
	status, msg, finishedAt := m.markNodeIdle(run, auth, idx)
	return m.auditNodeWorkerMutation(auth, running, idx, status, msg, "not_dispatched", finishedAt)
}

// failNodeWorker 记录节点终态结果（派发前失败路径）并记变更审计。
func (m *JobManager) failNodeWorker(run *jobRunState, auth jobAuthMeta, running BatchJob, idx int, status, msg, code string) bool {
	finishedAt := m.markNodeResult(run, auth, idx, status, msg, code)
	return m.auditNodeWorkerMutation(auth, running, idx, status, msg, code, finishedAt)
}

// auditNodeWorkerMutation 为未派发/派发前结束的节点结果记逐目标变更审计
// （P1-16：派发前失败/取消/离线路径同样计入审计义务，绝不静默跳过）。
// finishedAt 是落盘前已盖章的节点完成时间戳（R11-P2-02：审计绝不重新取
// time.Now()——慢速落盘会使审计时间戳晚于持久化结果，重启重建与实时审计
// 对同一终态迁移产生不同时间戳）；为 0 时由 auditJobNodeMutation 回退当前时刻。
func (m *JobManager) auditNodeWorkerMutation(auth jobAuthMeta, running BatchJob, idx int, status, msg, code string, finishedAt int64) bool {
	if running.Type != JobServiceControl {
		return true
	}
	res := JobNodeResult{Status: status, Error: msg, ErrorCode: code, FinishedAtUnix: finishedAt}
	if idx < len(running.Results) {
		res.NodeID = running.Results[idx].NodeID
		res.Hostname = running.Results[idx].Hostname
	}
	return m.auditJobNodeMutation(auth, running, res)
}

// finishJobAuthFailure 处理任务启动复核失败：全部未结束节点标失败并落盘终态。
// 审计归因沿用任务落盘的发起身份（P1-16：绝不丢弃）。
func (m *JobManager) finishJobAuthFailure(run *jobRunState, auth jobAuthMeta, err error) {
	run.mu.Lock()
	run.job.Status = JobStatusFailed
	run.job.FinishedAtUnix = time.Now().Unix()
	for i := range run.job.Results {
		if !isJobNodeTerminalStatus(run.job.Results[i].Status) {
			run.job.Results[i].Status = JobNodeFailed
			run.job.Results[i].Error = err.Error()
			run.job.Results[i].ErrorCode = "credential_revoked"
			// R8-P2-02：启动凭据失败路径的节点结果同样携带真实完成时间戳，
			// 历史重建绝不回退到重建时刻。
			run.job.Results[i].FinishedAtUnix = time.Now().Unix()
		}
	}
	run.rev++
	recomputeJobProgress(&run.job)
	saved := cloneBatchJob(run.job)
	finalRev := run.rev
	saveErr := m.saveRunLocked(saved, finalRev, auth, "任务派发复核失败："+err.Error())
	if saveErr != nil {
		run.persistFailed = true
	}
	run.mu.Unlock()
	// P1-09：落盘成功才补记终态审计；失败时随恢复队列重试成功后补记。
	if saveErr == nil {
		m.auditJobFinal(auth, saved, "任务派发复核失败："+err.Error())
	}
}

// admitNode 在变更派发前持久化节点 admission（running + 开始时间）。
func (m *JobManager) admitNode(run *jobRunState, auth jobAuthMeta, idx int) bool {
	return m.mutateRun(run, auth, func(job *BatchJob) {
		if idx < len(job.Results) && !isJobNodeTerminalStatus(job.Results[idx].Status) {
			job.Results[idx].Status = JobNodeRunning
			job.Results[idx].StartedAtUnix = time.Now().Unix()
		}
	})
}

// snapshot 返回任务当前副本（内部加锁，调用方不得持有 run.mu）。
func (r *jobRunState) snapshot() BatchJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneBatchJob(r.job)
}

// markNodeIdle 标记未启动节点因 ctx 取消而结束：任务取消 → cancelled；
// Master 关停 → interrupted（P1-12：区分操作者取消与关停中断）。返回记录的
// 状态、消息与落盘前盖章的完成时间戳（调用方据此记变更审计，P1-16；
// R11-P2-02：审计复用同一时间戳）。
func (m *JobManager) markNodeIdle(run *jobRunState, auth jobAuthMeta, idx int) (string, string, int64) {
	status, msg := JobNodeCancelled, "任务取消，节点未启动"
	run.mu.Lock()
	if run.job.Status != JobStatusCancelling && !isJobTerminalStatus(run.job.Status) {
		status, msg = JobNodeInterrupted, "Master 关停，节点未启动"
	}
	run.mu.Unlock()
	finishedAt := m.markNodeResult(run, auth, idx, status, msg, "not_dispatched")
	return status, msg, finishedAt
}

// markNodeResult 落盘节点终态结果并返回落盘前盖章的完成时间戳（R8-P2-02；
// R11-P2-02：派发前路径的变更审计复用该时间戳，绝不重新取时刻）。
func (m *JobManager) markNodeResult(run *jobRunState, auth jobAuthMeta, idx int, status, msg, code string) int64 {
	var finishedAt int64
	m.mutateRun(run, auth, func(job *BatchJob) {
		if idx < len(job.Results) && !isJobNodeTerminalStatus(job.Results[idx].Status) {
			job.Results[idx].Status = status
			job.Results[idx].Error = msg
			job.Results[idx].ErrorCode = code
			// R8-P2-02：派发前/取消路径的节点结果同样携带真实完成时间戳，
			// 历史重建绝不回退到重建时刻。
			finishedAt = time.Now().Unix()
			job.Results[idx].FinishedAtUnix = finishedAt
		}
	})
	return finishedAt
}

// applyNodeResult 落盘单节点执行结果；返回落盘是否成功（P1-09）。
func (m *JobManager) applyNodeResult(run *jobRunState, auth jobAuthMeta, idx int, res JobNodeResult) bool {
	return m.mutateRun(run, auth, func(job *BatchJob) {
		if idx < len(job.Results) {
			job.Results[idx] = res
		}
	})
}

func (m *JobManager) lookupRun(jobID string) (*jobRunState, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	run, ok := m.runs[jobID]
	return run, ok
}
