package master

// jobs_manager.go — 任务调度器：服务器私有根上下文 + 有界活动任务调度（最多
// jobsMaxActiveJobs 个任务同时执行，其余 FIFO 排队，队列容量 jobsQueueCapacity）
// + 双层并发帽（全局 32 个活动节点操作 / 每任务 concurrency）+ (nodeID, unit)
// 冲突操作排他。任务存活于发起 HTTP 请求之外；每节点独立超时上下文；单节点
// 失败/panic/超时不.cancel兄弟；取消后 pending 节点绝不启动。
//
// 持久化（规格 3.6，P1-09）：每次状态迁移在 run.mu 下递增修订号，先落盘后
// 发布；存储拒绝旧修订覆盖新修订；节点变更派发前持久化 admission，持久化失败
// 的节点不再派发变更。
//
// 生命周期锁（规格 3.7）：closed 检查与 wg.Add 在同一临界区完成；关闭时先拒绝
// 新任务、取消根上下文与全部节点上下文、排空队列、join worker、落盘 interrupted、
// 最后关存储。Shutdown 以单一完成屏障收敛（并发调用全部等待同一结果）。

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
)

type jobRunState struct {
	mu      sync.Mutex
	job     BatchJob
	rev     int64 // 单调修订号（P1-09：存储拒绝旧修订）
	started bool  // 已被调度器启动（m.mu 保护读写）
	// wgReleased 保证每个任务的 wg 名额恰好归还一次（m.mu 保护），杜绝
	// Cancel/关停排空/runJob 多路径交叠造成的负计数。
	wgReleased bool
	ctx        context.Context
	cancel     context.CancelFunc
}

// releaseWg 归还任务的 wg 名额，幂等（至多一次）。
func (m *JobManager) releaseWg(run *jobRunState) {
	m.mu.Lock()
	if run.wgReleased {
		m.mu.Unlock()
		return
	}
	run.wgReleased = true
	m.mu.Unlock()
	m.wg.Done()
}

// jobsKeyedMutex 是 (nodeID, unit) 键控互斥锁表：不同任务对同一服务单元的
// 冲突操作串行执行（P1-10）。
type jobsKeyedMutex struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func newJobsKeyedMutex() *jobsKeyedMutex {
	return &jobsKeyedMutex{locks: map[string]*sync.Mutex{}}
}

func (k *jobsKeyedMutex) get(key string) *sync.Mutex {
	k.mu.Lock()
	defer k.mu.Unlock()
	lk, ok := k.locks[key]
	if !ok {
		lk = &sync.Mutex{}
		k.locks[key] = lk
	}
	return lk
}

type JobManager struct {
	mu      sync.Mutex
	closed  bool
	done    chan struct{}   // 关停完成屏障（P1-12：并发 Shutdown 等待同一收尾）
	audited map[string]bool // 已补记终态审计的任务（关停恢复审计幂等，P1-13）
	rootCtx context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	store   *JobStore
	server  *Server
	runs    map[string]*jobRunState
	queue   []string // FIFO 等待活动槽位的任务 ID
	active  int      // 已启动未结束的任务数（上限 jobsMaxActiveJobs）
	wake    chan struct{}
	idle    chan struct{} // 全局节点操作信号量（容量 jobsGlobalConcurrency）
	units   *jobsKeyedMutex
}

func newJobManager(s *Server, store *JobStore) *JobManager {
	ctx, cancel := context.WithCancel(context.Background())
	m := &JobManager{
		rootCtx: ctx,
		cancel:  cancel,
		done:    make(chan struct{}),
		store:   store,
		server:  s,
		runs:    make(map[string]*jobRunState),
		audited: make(map[string]bool),
		wake:    make(chan struct{}, 1),
		idle:    make(chan struct{}, jobsGlobalConcurrency),
		units:   newJobsKeyedMutex(),
	}
	go m.dispatchLoop()
	return m
}

// dispatchLoop 是有界活动任务调度器：活动任务数未达上限时按 FIFO 启动排队任务。
func (m *JobManager) dispatchLoop() {
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return
		}
		started := false
		for m.active < jobsMaxActiveJobs && len(m.queue) > 0 {
			id := m.queue[0]
			m.queue = m.queue[1:]
			run, ok := m.runs[id]
			if !ok {
				continue
			}
			run.started = true
			m.active++
			started = true
			go m.runJob(run.ctx, id)
		}
		m.mu.Unlock()
		if started {
			continue
		}
		select {
		case <-m.wake:
		case <-m.rootCtx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (m *JobManager) signalWake() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Submit 准入并持久化新任务；任务进入 FIFO 队列等待活动槽位。创建先于 HTTP 202 返回。
func (m *JobManager) Submit(job BatchJob, auth jobAuthMeta) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.New("服务器正在关闭，拒绝新任务")
	}
	if m.active+len(m.queue) >= jobsMaxActiveJobs+jobsQueueCapacity {
		m.mu.Unlock()
		return errors.New("任务队列已满")
	}
	m.wg.Add(1)
	jobCtx, cancel := context.WithCancel(m.rootCtx)
	stored := cloneBatchJob(job)
	run := &jobRunState{job: cloneBatchJob(job), ctx: jobCtx, cancel: cancel, rev: 1}
	m.runs[job.ID] = run
	m.mu.Unlock()

	doc := &jobStoreDoc{Version: jobsDocVersion, Revision: 1, Job: stored, Auth: auth}
	if err := m.store.Create(doc); err != nil {
		m.mu.Lock()
		delete(m.runs, job.ID)
		m.mu.Unlock()
		cancel()
		m.releaseWg(run)
		return err
	}
	m.mu.Lock()
	if m.closed {
		// Shutdown 恰在 Create 期间完成：队列已排空，本任务无人执行，立即回收。
		m.mu.Unlock()
		delete(m.runs, job.ID)
		cancel()
		m.releaseWg(run)
		return errors.New("服务器正在关闭，拒绝新任务")
	}
	m.queue = append(m.queue, job.ID)
	m.mu.Unlock()
	m.signalWake()
	return nil
}

// Cancel 请求取消任务：排队中的任务直接标 cancelled（绝不启动）；已启动的任务
// 先传播取消（run.cancel）再落盘 cancelling（P1-12：取消传播先于持久化）。
func (m *JobManager) Cancel(jobID string) (BatchJob, error) {
	m.mu.Lock()
	run, ok := m.runs[jobID]
	if !ok {
		m.mu.Unlock()
		job, _ := m.store.Get(jobID)
		return job, nil
	}
	if run.started {
		m.mu.Unlock()
		run.mu.Lock()
		if isJobTerminalStatus(run.job.Status) {
			saved := cloneBatchJob(run.job)
			run.mu.Unlock()
			return saved, nil
		}
		run.job.Status = JobStatusCancelling
		run.rev++
		saved := cloneBatchJob(run.job)
		run.cancel()
		m.saveRunLocked(run, saved)
		run.mu.Unlock()
		return saved, nil
	}
	// 排队未启动：摘出队列、标 cancelled、释放 wg 名额。
	for i, id := range m.queue {
		if id == jobID {
			m.queue = append(m.queue[:i:i], m.queue[i+1:]...)
			break
		}
	}
	delete(m.runs, jobID)
	m.mu.Unlock()
	run.mu.Lock()
	run.job.Status = JobStatusCancelled
	run.job.FinishedAtUnix = time.Now().Unix()
	for i := range run.job.Results {
		if !isJobNodeTerminalStatus(run.job.Results[i].Status) {
			run.job.Results[i].Status = JobNodeCancelled
			run.job.Results[i].Error = "任务取消，节点未启动"
		}
	}
	recomputeJobProgress(&run.job)
	run.rev++
	saved := cloneBatchJob(run.job)
	m.saveRunLocked(run, saved)
	run.mu.Unlock()
	m.releaseWg(run)
	return saved, nil
}

// saveRunLocked 在持有 run.mu 时持久化任务状态（修订号单调；失败仅记日志，
// 内存态仍为权威）。每任务的保存经 run.mu 串行，杜绝并发快照乱序覆盖（P1-09）。
func (m *JobManager) saveRunLocked(run *jobRunState, job BatchJob) {
	if err := m.store.Save(job, run.rev); err != nil {
		m.server.logger.Printf("warning: 任务 %s 状态落盘失败（rev %d）: %v", job.ID, run.rev, err)
	}
}

// mutateRun 在 run.mu 下应用状态变更、递增修订号、重算进度并落盘；
// 返回落盘是否成功（调用方据此决定是否阻断变更派发，P1-09）。
func (m *JobManager) mutateRun(run *jobRunState, fn func(job *BatchJob)) bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	fn(&run.job)
	run.rev++
	recomputeJobProgress(&run.job)
	saved := cloneBatchJob(run.job)
	if err := m.store.Save(saved, run.rev); err != nil {
		m.server.logger.Printf("warning: 任务 %s 状态落盘失败（rev %d）: %v", saved.ID, run.rev, err)
		return false
	}
	return true
}

func (m *JobManager) runJob(ctx context.Context, jobID string) {
	run, ok := m.lookupRun(jobID)
	if !ok {
		m.wg.Done()
		return
	}
	defer m.releaseWg(run)
	// run 保留在 m.runs 中直到终态落盘，markNode/applyNodeResult/Cancel 才能
	// 找到运行态；结束时再摘除，并归还活动槽位。
	defer func() {
		m.mu.Lock()
		delete(m.runs, jobID)
		m.active--
		m.mu.Unlock()
	}()
	defer run.cancel()

	auth, _ := m.store.GetAuth(jobID)
	job := run.snapshot()
	if err := m.server.jobsRevalidateCredential(auth, job.Type); err != nil {
		m.finishJobAuthFailure(run, err)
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
	m.saveRunLocked(run, running)
	run.mu.Unlock()

	perJob := make(chan struct{}, running.Concurrency)
	var nodeWG sync.WaitGroup
	for i := range running.Results {
		idx := i
		nodeWG.Add(1)
		go func() {
			defer nodeWG.Done()
			select {
			case perJob <- struct{}{}:
				defer func() { <-perJob }()
			case <-ctx.Done():
				m.markNodeIdle(run, idx)
				return
			}
			select {
			case m.idle <- struct{}{}:
				defer func() { <-m.idle }()
			case <-ctx.Done():
				m.markNodeIdle(run, idx)
				return
			}
			if ctx.Err() != nil {
				m.markNodeIdle(run, idx)
				return
			}
			// 派发前集中复核：凭据/角色 + 目标资格（节点存在/分组成员/令牌作用域）。
			target := running.Results[idx]
			if err := m.server.jobsRevalidateCredential(auth, running.Type); err != nil {
				m.markNodeResult(run, idx, JobNodeFailed, err.Error(), "credential_revoked")
				return
			}
			if err := m.server.jobsRevalidateTarget(auth, running, target); err != nil {
				m.markNodeResult(run, idx, JobNodeFailed, err.Error(), "target_ineligible")
				return
			}
			// (nodeID, unit) 冲突操作排他（P1-10）。
			var unitLock *sync.Mutex
			if running.Type == JobServiceControl {
				unitLock = m.units.get(target.NodeID + "|" + running.Params.Unit)
				unitLock.Lock()
				defer unitLock.Unlock()
			}
			// 变更派发前持久化 admission（P1-09）：落盘失败绝不派发。
			if !m.admitNode(run, idx) {
				m.markNodeResult(run, idx, JobNodeFailed, "任务状态持久化失败，变更未派发", "persist_failed")
				return
			}
			res := m.runNode(ctx, jobID, idx)
			m.applyNodeResult(run, idx, res)
			// 逐目标服务变更审计（P1-16，含歧义结果）。
			if running.Type == JobServiceControl {
				m.auditJobNodeMutation(auth, running, res)
			}
		}()
	}
	nodeWG.Wait()

	m.mu.Lock()
	shutdown := m.closed
	m.mu.Unlock()
	run.mu.Lock()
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
	}
	// P1-12：关停驱动的结束记 interrupted，绝不当作普通取消/失败/部分成功。
	if shutdown && !cancelling {
		run.job.Status = JobStatusInterrupted
	} else {
		run.job.Status = jobTerminalSummary(run.job)
	}
	run.job.FinishedAtUnix = time.Now().Unix()
	run.rev++
	recomputeJobProgress(&run.job)
	final := cloneBatchJob(run.job)
	m.saveRunLocked(run, final)
	run.mu.Unlock()
	m.auditJobFinal(auth, final, "")
}

// finishJobAuthFailure 处理任务启动复核失败：全部未结束节点标失败并落盘终态。
func (m *JobManager) finishJobAuthFailure(run *jobRunState, err error) {
	run.mu.Lock()
	run.job.Status = JobStatusFailed
	run.job.FinishedAtUnix = time.Now().Unix()
	for i := range run.job.Results {
		if !isJobNodeTerminalStatus(run.job.Results[i].Status) {
			run.job.Results[i].Status = JobNodeFailed
			run.job.Results[i].Error = err.Error()
			run.job.Results[i].ErrorCode = "credential_revoked"
		}
	}
	run.rev++
	recomputeJobProgress(&run.job)
	saved := cloneBatchJob(run.job)
	m.saveRunLocked(run, saved)
	run.mu.Unlock()
	m.auditJobFinal(jobAuthMeta{}, saved, "任务派发复核失败："+err.Error())
}

// admitNode 在变更派发前持久化节点 admission（running + 开始时间）。
func (m *JobManager) admitNode(run *jobRunState, idx int) bool {
	return m.mutateRun(run, func(job *BatchJob) {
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
// Master 关停 → interrupted（P1-12：区分操作者取消与关停中断）。
func (m *JobManager) markNodeIdle(run *jobRunState, idx int) {
	status, msg := JobNodeCancelled, "任务取消，节点未启动"
	run.mu.Lock()
	if run.job.Status != JobStatusCancelling && !isJobTerminalStatus(run.job.Status) {
		status, msg = JobNodeInterrupted, "Master 关停，节点未启动"
	}
	run.mu.Unlock()
	m.markNodeResult(run, idx, status, msg, "")
}

func (m *JobManager) markNodeResult(run *jobRunState, idx int, status, msg, code string) {
	m.mutateRun(run, func(job *BatchJob) {
		if idx < len(job.Results) && !isJobNodeTerminalStatus(job.Results[idx].Status) {
			job.Results[idx].Status = status
			job.Results[idx].Error = msg
			job.Results[idx].ErrorCode = code
		}
	})
}

func (m *JobManager) applyNodeResult(run *jobRunState, idx int, res JobNodeResult) {
	m.mutateRun(run, func(job *BatchJob) {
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

// auditJobFinal 为终态任务补记审计（P1-16：归因取任务私有元数据中的不可变
// 发起身份；每任务仅记一次，关停恢复审计幂等）。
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
	_ = st.Record(AuditEvent{
		ID:            auditNewID(),
		TimestampUnix: time.Now().Unix(),
		Category:      AuditCategoryOperations,
		Action:        "job_final_" + job.Type,
		Target:        job.ID,
		Status:        status,
		Summary:       text,
		Actor:         actor,
		AuthMethod:    authMethod,
		CredentialID:  auth.CredentialID,
	})
}

// auditJobNodeMutation 为单个目标的服务变更记审计（P1-16：含歧义结果；
// 归因沿用任务发起身份）。
func (m *JobManager) auditJobNodeMutation(auth jobAuthMeta, job BatchJob, res JobNodeResult) {
	st := m.server.readAuditStore()
	if st == nil {
		return
	}
	status := AuditStatusSuccess
	if res.Status != JobNodeSucceeded {
		status = AuditStatusFailed
	}
	outcome := "confirmed"
	switch {
	case res.Status == JobNodeTimedOut:
		outcome = "ambiguous（超时，执行结果未知，不自动重试）"
	case res.Status == JobNodeSucceeded && res.Data != nil && res.Data.Service != nil && !res.Data.Service.Confirmed:
		outcome = "async_accepted（Agent 仅接受异步操作）"
	case res.Status != JobNodeSucceeded:
		outcome = "failed"
	}
	actor := auth.Actor
	if actor == "" {
		actor = job.CreatedBy
	}
	_ = st.Record(AuditEvent{
		ID:            auditNewID(),
		TimestampUnix: time.Now().Unix(),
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
	})
}

// runNode 执行单节点任务（含 panic 恢复与逐类型实现，见 jobs_runners.go）。
func (m *JobManager) runNode(ctx context.Context, jobID string, idx int) (res JobNodeResult) {
	run, ok := m.lookupRun(jobID)
	if !ok {
		return JobNodeResult{Status: JobNodeFailed, Error: "任务状态丢失"}
	}
	job := run.snapshot()
	if idx >= len(job.Results) {
		return JobNodeResult{Status: JobNodeFailed, Error: "节点索引越界"}
	}
	target := job.Results[idx]
	defer func() {
		if rec := recover(); rec != nil {
			res = JobNodeResult{
				NodeID:    target.NodeID,
				Hostname:  target.Hostname,
				Status:    JobNodeFailed,
				Error:     "执行器内部错误",
				ErrorCode: "panic",
			}
		}
	}()
	return m.server.runJobNode(ctx, job, target)
}

// Shutdown 执行关停序列：拒绝新任务 → 取消调度器与节点上下文 → 排空队列 →
// join worker → 落盘 interrupted → 由调用方（Server.Close）继续关闭审计/AI 等
// 子系统。并发调用经单一完成屏障收敛（P1-12）：后到者等待首完成者收尾。
func (m *JobManager) Shutdown() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		<-m.done
		return
	}
	m.closed = true
	// 关停时仍非终态的任务 ID（interrupted 审计只归因本次关停中断的任务，
	// 历史中断任务绝不重复补记，P1-13）。
	pendingAudit := make(map[string]bool, len(m.runs))
	for id, run := range m.runs {
		run.mu.Lock()
		if !isJobTerminalStatus(run.job.Status) {
			pendingAudit[id] = true
		}
		run.mu.Unlock()
	}
	cancels := make([]context.CancelFunc, 0, len(m.runs))
	for _, run := range m.runs {
		cancels = append(cancels, run.cancel)
	}
	// 排空队列：未启动任务归还 wg 名额并摘除（终态由 MarkInterruptedActive 落盘）。
	for _, id := range m.queue {
		if run, ok := m.runs[id]; ok && !run.wgReleased {
			run.wgReleased = true
			m.wg.Done()
		}
		delete(m.runs, id)
	}
	m.queue = nil
	m.mu.Unlock()
	m.cancel()
	for _, cancel := range cancels {
		cancel()
	}
	m.wg.Wait()
	// 兜底：任何残留非终态任务（竞态窗口）标 interrupted 并落盘。
	m.store.MarkInterruptedActive("Master 关停，执行结果未知")
	// 关停落盘的 interrupted 任务补记终态审计（先于审计存储摘除；幂等）。
	for _, job := range m.store.List() {
		if pendingAudit[job.ID] && job.Status == JobStatusInterrupted {
			auth, _ := m.store.GetAuth(job.ID)
			m.auditJobFinal(auth, job, "Master 关停，任务中断（执行结果未知）")
		}
	}
	close(m.done)
	_ = m.store.Close()
}

// nodeOnline 判断节点当前在线且会话存活（派发前即时复核）。
func nodeOnline(s *Server, nodeID string) bool {
	rec, ok := s.store.GetNode(nodeID)
	if !ok || rec.Status != graph.StatusOnline {
		return false
	}
	return s.executor == nil || s.executor.HasSession(nodeID)
}
