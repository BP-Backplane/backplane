package master

// jobs_manager.go — 任务调度器：服务器私有根上下文 + 固定 worker 池 + 双层并发帽
// （全局 32 个活动节点操作 / 每任务 concurrency）。任务存活于发起 HTTP 请求之外；
// 每节点独立超时上下文；单节点失败/panic/超时不.cancel兄弟；取消后 pending 节点绝不启动。
//
// 生命周期锁（规格 3.7）：closed 检查与 wg.Add 在同一临界区完成；关闭时先拒绝新任务、
// 取消根上下文与全部节点上下文、join worker、落盘 interrupted、最后关存储。

import (
	"context"
	"errors"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
)

type jobRunState struct {
	mu     sync.Mutex
	job    BatchJob
	cancel context.CancelFunc
}

type JobManager struct {
	mu      sync.Mutex
	closed  bool
	rootCtx context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	store   *JobStore
	server  *Server
	runs    map[string]*jobRunState
	idle    chan struct{} // 全局节点操作信号量（容量 jobsGlobalConcurrency）
}

func newJobManager(s *Server, store *JobStore) *JobManager {
	ctx, cancel := context.WithCancel(context.Background())
	return &JobManager{
		rootCtx: ctx,
		cancel:  cancel,
		store:   store,
		server:  s,
		runs:    make(map[string]*jobRunState),
		idle:    make(chan struct{}, jobsGlobalConcurrency),
	}
}

// Submit 准入并持久化新任务，随后异步执行。任务创建先于 HTTP 202 返回。
func (m *JobManager) Submit(job BatchJob, auth jobAuthMeta) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.New("服务器正在关闭，拒绝新任务")
	}
	if m.store.ActiveCount() >= jobsMaxActiveJobs+jobsQueueCapacity {
		m.mu.Unlock()
		return errors.New("任务队列已满")
	}
	m.wg.Add(1)
	jobCtx, cancel := context.WithCancel(m.rootCtx)
	stored := cloneBatchJob(job)
	m.runs[job.ID] = &jobRunState{job: cloneBatchJob(job), cancel: cancel}
	m.mu.Unlock()

	doc := &jobStoreDoc{Version: jobsDocVersion, Job: stored, Auth: auth}
	if err := m.store.Create(doc); err != nil {
		m.mu.Lock()
		delete(m.runs, job.ID)
		m.mu.Unlock()
		cancel()
		m.wg.Done()
		return err
	}
	go m.runJob(jobCtx, job.ID)
	return nil
}

// Cancel 请求取消任务：置 cancelling 并取消节点上下文；pending 节点不再启动。
func (m *JobManager) Cancel(jobID string) (BatchJob, error) {
	m.mu.Lock()
	run, ok := m.runs[jobID]
	m.mu.Unlock()
	if !ok {
		job, _ := m.store.Get(jobID)
		return job, nil
	}
	run.mu.Lock()
	if isJobTerminalStatus(run.job.Status) {
		run.mu.Unlock()
		return run.job, nil
	}
	run.job.Status = JobStatusCancelling
	job := cloneBatchJob(run.job)
	run.mu.Unlock()
	_ = m.store.Save(job)
	run.cancel()
	return job, nil
}

func (m *JobManager) runJob(ctx context.Context, jobID string) {
	defer m.wg.Done()
	run, ok := m.lookupRun(jobID)
	if !ok {
		return
	}
	// run 保留在 m.runs 中直到终态落盘，markNode/applyNodeResult/Cancel 才能
	// 找到运行态；结束时再摘除。
	defer func() {
		m.mu.Lock()
		delete(m.runs, jobID)
		m.mu.Unlock()
	}()
	defer run.cancel()

	job := run.snapshot()
	auth, _ := m.store.GetAuth(jobID)
	if err := m.server.jobsRevalidateAuth(auth, job.Type); err != nil {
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
		recomputeJobProgress(&run.job)
		saved := cloneBatchJob(run.job)
		run.mu.Unlock()
		_ = m.store.Save(saved)
		m.auditJobFinal(saved, "任务派发复核失败："+err.Error())
		return
	}

	run.mu.Lock()
	run.job.Status = JobStatusRunning
	run.job.StartedAtUnix = time.Now().Unix()
	running := cloneBatchJob(run.job)
	run.mu.Unlock()
	_ = m.store.Save(running)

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
				m.markNode(ctx, jobID, idx, JobNodeCancelled, "任务取消，节点未启动", "")
				return
			}
			select {
			case m.idle <- struct{}{}:
				defer func() { <-m.idle }()
			case <-ctx.Done():
				m.markNode(ctx, jobID, idx, JobNodeCancelled, "任务取消，节点未启动", "")
				return
			}
			if ctx.Err() != nil {
				m.markNode(ctx, jobID, idx, JobNodeCancelled, "任务取消，节点未启动", "")
				return
			}
			// 派发前即时复核凭据（任务启动后令牌可能被撤销/账号角色变更）。
			if err := m.server.jobsRevalidateAuth(auth, running.Type); err != nil {
				m.markNode(ctx, jobID, idx, JobNodeFailed, err.Error(), "credential_revoked")
				return
			}
			res := m.runNode(ctx, jobID, idx)
			m.applyNodeResult(jobID, idx, res)
		}()
	}
	nodeWG.Wait()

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
	run.job.Status = jobTerminalSummary(run.job)
	run.job.FinishedAtUnix = time.Now().Unix()
	recomputeJobProgress(&run.job)
	final := cloneBatchJob(run.job)
	run.mu.Unlock()
	_ = m.store.Save(final)
	m.auditJobFinal(final, "")
}

// snapshot 返回任务当前副本（内部加锁，调用方不得持有 run.mu）。
func (r *jobRunState) snapshot() BatchJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneBatchJob(r.job)
}

func (m *JobManager) markNode(ctx context.Context, jobID string, idx int, status, msg, code string) {
	run, ok := m.lookupRun(jobID)
	if !ok {
		return
	}
	run.mu.Lock()
	if idx < len(run.job.Results) && !isJobNodeTerminalStatus(run.job.Results[idx].Status) {
		run.job.Results[idx].Status = status
		run.job.Results[idx].Error = msg
		run.job.Results[idx].ErrorCode = code
	}
	recomputeJobProgress(&run.job)
	saved := cloneBatchJob(run.job)
	run.mu.Unlock()
	_ = m.store.Save(saved)
}

func (m *JobManager) applyNodeResult(jobID string, idx int, res JobNodeResult) {
	run, ok := m.lookupRun(jobID)
	if !ok {
		return
	}
	run.mu.Lock()
	if idx < len(run.job.Results) {
		run.job.Results[idx] = res
	}
	recomputeJobProgress(&run.job)
	saved := cloneBatchJob(run.job)
	run.mu.Unlock()
	_ = m.store.Save(saved)
}

func (m *JobManager) lookupRun(jobID string) (*jobRunState, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	run, ok := m.runs[jobID]
	return run, ok
}

// auditJobFinal 为终态任务补记审计（无请求上下文：归因取任务私有元数据）。
func (m *JobManager) auditJobFinal(job BatchJob, summary string) {
	st := m.server.readAuditStore()
	if st == nil {
		return
	}
	status := AuditStatusSuccess
	if job.Status == JobStatusFailed || job.Status == JobStatusCancelled || job.Status == JobStatusInterrupted || job.Status == JobStatusPartial {
		status = AuditStatusFailed
	}
	text := summary
	if text == "" {
		text = "任务 " + job.ID + " 终态 " + job.Status
	}
	_ = st.Record(AuditEvent{
		ID:            auditNewID(),
		TimestampUnix: time.Now().Unix(),
		Category:      AuditCategoryOperations,
		Action:        "job_final_" + job.Type,
		Target:        job.ID,
		Status:        status,
		Summary:       text,
		Actor:         job.CreatedBy,
		AuthMethod:    "system",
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

// Shutdown 执行关停序列：拒绝新任务 → 取消调度器与节点上下文 → join worker →
// 落盘 interrupted → 由调用方（Server.Close）继续关闭审计/AI 等子系统。
func (m *JobManager) Shutdown() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	cancels := make([]context.CancelFunc, 0, len(m.runs))
	for _, run := range m.runs {
		cancels = append(cancels, run.cancel)
	}
	m.mu.Unlock()
	m.cancel()
	for _, cancel := range cancels {
		cancel()
	}
	m.wg.Wait()
	// 兜底：任何残留非终态任务（竞态窗口）标 interrupted 并落盘。
	m.store.MarkInterruptedActive("Master 关停，执行结果未知")
	// 关停落盘的 interrupted 任务补记终态审计（先于审计存储摘除）。
	for _, job := range m.store.List() {
		if job.Status == JobStatusInterrupted {
			m.auditJobFinal(job, "Master 关停，任务中断（执行结果未知）")
		}
	}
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
