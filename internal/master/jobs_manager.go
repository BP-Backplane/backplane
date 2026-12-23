package master

// jobs_manager.go — 任务调度器：服务器私有根上下文 + 有界活动任务调度（最多
// jobsMaxActiveJobs 个任务同时执行，其余 FIFO 排队，队列容量 jobsQueueCapacity）
// + 双层并发帽（全局 32 个活动节点操作 / 每任务 concurrency 固定 worker 池）
// + (nodeID, 归一化 unit) 冲突操作排他（取消感知、有界保留）。
// 任务存活于发起 HTTP 请求之外；每节点独立超时上下文；单节点失败/panic/超时
// 不.cancel兄弟；取消后 pending 节点绝不启动。
//
// 持久化（规格 3.6，P1-09）：每次状态迁移在 run.mu 下递增修订号，快照与修订号
// 在锁内原子捕获（R3-P1-03），先落盘后发布；存储拒绝旧修订覆盖新修订；节点
// 变更派发前持久化 admission，持久化失败的节点不再派发变更；落盘失败的迁移
// 进入待恢复队列（recoveryLoop 有界重试），全部排空后才恢复服务变更准入；
// 终态落盘失败的任务保留在运行表供恢复，终态审计延后到落盘成功；落盘带
// jobsSaveRetries 次有界重试。
//
// 准入与冲突（P1-10）：队列槽位在生命周期锁内先于持久化预留（并发提交计入
// 容量）；每任务固定 worker 池执行节点（worker 数 = concurrency，绝不逐目标
// goroutine）；服务锁键按共享契约 protocol.NormalizeServiceUnit 归一化；
// 键控锁取消感知且无等待者时清理表项。派发终界授权复核（P0-02）置于单元锁
// 等待与 admission 持久化之后、执行之前。
//
// 生命周期锁（规格 3.7）：closed 检查与 wg.Add 在同一临界区完成；关闭时先拒绝
// 新任务、取消根上下文与全部节点上下文、排空队列、join worker、落盘 interrupted、
// 补记审计、关存储，最后关完成屏障。Shutdown 以单一完成屏障收敛（并发调用全部
// 等待同一结果）。关停驱动的节点取消一律记 interrupted，绝不当作普通取消。

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

type jobRunState struct {
	mu      sync.Mutex
	job     BatchJob
	rev     int64 // 单调修订号（P1-09：存储拒绝旧修订）
	started bool  // 已被调度器启动（m.mu 保护读写）
	// persisted 表示 store.Create 已完成（m.mu 保护）：调度器只启动已持久化
	// 的任务，杜绝「持久化进行中的提交被提前派发」。
	persisted bool
	// persistFailed 表示终态落盘失败（runJob 单 goroutine 读写）：run 保留在
	// m.runs 中供恢复路径接管。
	persistFailed bool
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
// 冲突操作串行执行（P1-10）。acquire 取消感知；无等待者时删除表项（有界保留，
// 绝不无限累积）。
type jobsKeyedMutex struct {
	mu      sync.Mutex
	locks   map[string]chan struct{}
	waiters map[string]int
}

func newJobsKeyedMutex() *jobsKeyedMutex {
	return &jobsKeyedMutex{locks: map[string]chan struct{}{}, waiters: map[string]int{}}
}

// acquire 获取 key 锁，ctx 取消时立即返回错误；成功返回释放函数（幂等）。
func (k *jobsKeyedMutex) acquire(key string, ctx context.Context) (func(), error) {
	// 取消优先：ctx 已取消时绝不占用锁（select 随机性不可依赖）。
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	k.mu.Lock()
	ch, ok := k.locks[key]
	if !ok {
		ch = make(chan struct{}, 1)
		ch <- struct{}{}
		k.locks[key] = ch
	}
	k.waiters[key]++
	k.mu.Unlock()
	select {
	case <-ch:
		var once sync.Once
		return func() {
			once.Do(func() {
				k.mu.Lock()
				k.waiters[key]--
				if k.waiters[key] <= 0 {
					delete(k.locks, key)
					delete(k.waiters, key)
				} else {
					ch <- struct{}{}
				}
				k.mu.Unlock()
			})
		}, nil
	case <-ctx.Done():
		k.mu.Lock()
		k.waiters[key]--
		if k.waiters[key] <= 0 {
			delete(k.locks, key)
			delete(k.waiters, key)
		}
		k.mu.Unlock()
		return nil, ctx.Err()
	}
}

// jobsNormalizeUnit 按共享契约归一化单元名（P1-10）：去首尾空白、小写化、
// 去掉 .service 后缀，使锁键与目标平台实际服务一致（"Nginx"、"nginx.service"
// 与 "nginx" 互斥；Windows SCM 大小写不敏感身份同样命中）。
func jobsNormalizeUnit(unit string) string {
	return protocol.NormalizeServiceUnit(unit)
}

type JobManager struct {
	mu      sync.Mutex
	closed  bool
	done    chan struct{}   // 关停完成屏障（P1-12：并发 Shutdown 等待同一收尾）
	audited map[string]bool // 已补记终态审计的任务（关停恢复审计幂等，P1-13）
	// admissionHeld 表示状态持久化降级：挂起服务变更准入（P1-09）。
	admissionHeld bool
	// pendingSaves 是落盘失败的待恢复迁移队列（P1-09）：recoveryLoop 有界重试，
	// 成功后清空并恢复服务变更准入；finalAudit 非空时重试成功后补记终态审计。
	// P1-09：重试耗尽绝不丢弃条目——保留到持久化/恢复/被更新修订取代为止。
	pendingSaves  map[string]jobPendingSave
	pendingAudits map[string]AuditEvent // 落盘失败的逐目标变更审计（P1-16，有界）
	// recoveringSaves 是 recoverPending 分离（detach）后正在重试的待恢复迁移
	// （R9-P1-01）：分离义务在处理完成前对准入决策可见——retireSupersededPendingSave
	// 与 recoverPending 收尾只有在队列为空且无分离在途义务时才归还准入；重登记回
	// pendingSaves 后准入保持挂起。
	recoveringSaves map[string]jobPendingSave
	// authGateMain / authGateRevalidate 是测试钩子（P0-02/R9）：派发终界一致
	// 授权决策在节点快照预读与凭据复核之间阻塞，供确定性注入节点分组/凭据变更。
	// 生产为 nil。
	authGateMain       *jobsAuthGate
	authGateRevalidate *jobsAuthGate
	// admissionGate / admissionRelease 是测试钩子（P0-02/R10）：服务变更在
	// m.mu 准入复核点（serviceControlAdmissionRecheck）阻塞，供确定性注入
	// 等锁期间的节点/授权变更。生产为 nil。
	admissionGate    chan struct{}
	admissionRelease chan struct{}
	rootCtx          context.Context
	cancel           context.CancelFunc
	wg               sync.WaitGroup
	// loopWg 跟踪调度/保留/恢复循环 goroutine（P1-12：Shutdown join 后才关闭
	// 依赖存储，杜绝关停后循环触碰已关闭存储）。
	loopWg sync.WaitGroup
	store  *JobStore
	server *Server
	runs   map[string]*jobRunState
	queue  []string // FIFO 等待活动槽位的任务 ID（含持久化中的预留）
	active int      // 已启动未结束的任务数（上限 jobsMaxActiveJobs）
	wake   chan struct{}
	idle   chan struct{} // 全局节点操作信号量（容量 jobsGlobalConcurrency）
	units  *jobsKeyedMutex
	// retentionInterval 是保留清理周期（P1-13；测试可缩短）。
	retentionInterval time.Duration
	// retentionWake 通知 retentionLoop 立即以最新周期重建计时器（P1-13 测试注入）。
	retentionWake chan struct{}
	// recoveryInterval 是待恢复迁移队列的重试周期（P1-09；测试可缩短）。
	recoveryInterval time.Duration
	// recoveryWake 通知 recoveryLoop 立即以最新周期重建计时器并重试（P1-09）。
	recoveryWake chan struct{}
	// shutdownScan 是测试钩子（R8-P2-03）：首个 Shutdown 调用者在释放 m.mu
	// 之后、逐 run.mu 扫描之前关闭，供测试确定性观测关停已进入与取消/失败
	// 落盘重登记交错的临界点。生产为 nil。
	shutdownScan chan struct{}
	// retentionRuns 统计周期性保留清理执行次数（P1-13 测试观测用）。
	retentionRuns atomic.Int64
}

// jobPendingSave 是一条待恢复的状态迁移（P1-09）：落盘失败的任务快照与修订号，
// 恢复队列有界重试；finalAudit 非空表示重试成功后需补记的终态审计摘要。
type jobPendingSave struct {
	job        BatchJob
	rev        int64
	auth       jobAuthMeta
	finalAudit string
	attempts   int
}

func newJobManager(s *Server, store *JobStore) *JobManager {
	ctx, cancel := context.WithCancel(context.Background())
	m := &JobManager{
		rootCtx:           ctx,
		cancel:            cancel,
		done:              make(chan struct{}),
		store:             store,
		server:            s,
		runs:              make(map[string]*jobRunState),
		audited:           make(map[string]bool),
		pendingSaves:      make(map[string]jobPendingSave),
		recoveringSaves:   make(map[string]jobPendingSave),
		pendingAudits:     make(map[string]AuditEvent),
		wake:              make(chan struct{}, 1),
		idle:              make(chan struct{}, jobsGlobalConcurrency),
		units:             newJobsKeyedMutex(),
		retentionInterval: time.Hour,
		recoveryInterval:  jobsRecoveryInterval,
		recoveryWake:      make(chan struct{}, 1),
		retentionWake:     make(chan struct{}, 1),
	}
	m.loopWg.Add(3)
	go func() { defer m.loopWg.Done(); m.dispatchLoop() }()
	go func() { defer m.loopWg.Done(); m.retentionLoop() }()
	go func() { defer m.loopWg.Done(); m.recoveryLoop() }()
	return m
}

// retentionLoop 周期性执行保留清理，持续到关停（P1-13：绝不只在首个 tick 后退出）。
func (m *JobManager) retentionLoop() {
	for {
		m.mu.Lock()
		interval := m.retentionInterval
		m.mu.Unlock()
		if interval <= 0 {
			interval = time.Hour
		}
		t := time.NewTicker(interval)
		select {
		case <-m.rootCtx.Done():
			t.Stop()
			return
		case <-m.retentionWake:
			// 周期被测试注入变更：立即以最新周期重建计时器。
			t.Stop()
			continue
		case <-t.C:
			t.Stop()
			m.retentionRuns.Add(1)
			m.store.EnforceRetention()
		}
	}
}

// recoveryLoop 周期重试待恢复的状态迁移与变更审计（P1-09/P1-16），持续到关停。
// recoveryWake 触发时立即以最新 recoveryInterval 重建计时器并重试一次。
func (m *JobManager) recoveryLoop() {
	for {
		m.mu.Lock()
		interval := m.recoveryInterval
		m.mu.Unlock()
		if interval <= 0 {
			interval = jobsRecoveryInterval
		}
		t := time.NewTicker(interval)
		select {
		case <-m.rootCtx.Done():
			t.Stop()
			return
		case <-m.recoveryWake:
			t.Stop()
			m.recoverPending()
			m.reconcileFinalAudits()
			continue
		case <-t.C:
			t.Stop()
			m.recoverPending()
			m.reconcileFinalAudits()
		}
	}
}

// recoverPending 重试全部待恢复迁移；成功排空后恢复服务变更准入。
// P1-09：重试耗尽绝不丢弃条目（保留到持久化/恢复为止）；被更新修订取代的
// 陈旧迁移（errJobStaleRevision）干净丢弃，绝不当作存储 I/O 失败无限重试；
// 成功恢复的终态任务从运行表摘除。
// R9-P1-01：分离（detach）到 recoveringSaves 的在途义务对准入决策可见——
// retireSupersededPendingSave 与收尾判定只有在 pendingSaves 排空且无分离在途
// 义务时才归还准入；重试失败重登记回 pendingSaves 时准入保持挂起。
func (m *JobManager) recoverPending() {
	m.mu.Lock()
	pending := m.pendingSaves
	m.pendingSaves = make(map[string]jobPendingSave)
	for id, p := range pending {
		m.recoveringSaves[id] = p
	}
	audits := m.pendingAudits
	m.pendingAudits = make(map[string]AuditEvent)
	m.mu.Unlock()
	for id, p := range pending {
		if err := m.store.Save(p.job, p.rev); err != nil {
			p.attempts++
			if errors.Is(err, errJobStaleRevision) {
				// 存储已持有更新修订：陈旧快照被取代，干净丢弃。
				m.server.logger.Printf("info: 任务 %s 待恢复迁移 rev %d 已被更新修订取代，丢弃", id, p.rev)
				m.mu.Lock()
				delete(m.recoveringSaves, id)
				m.mu.Unlock()
				continue
			}
			if errors.Is(err, errJobNotFound) {
				// R8-P1-01：任务文档已被保留清理退役（或取代后删除），存储
				// 中已无此任务——待恢复迁移绝不可能再落盘成功，干净退役，
				// 绝不当作存储 I/O 失败无限重试挂起准入。
				m.server.logger.Printf("info: 任务 %s 已被保留清理退役，待恢复迁移 rev %d 干净丢弃", id, p.rev)
				m.mu.Lock()
				delete(m.recoveringSaves, id)
				m.mu.Unlock()
				continue
			}
			m.mu.Lock()
			delete(m.recoveringSaves, id)
			m.requeuePendingSave(id, p)
			// R9-P1-01：队列仍有待恢复迁移时准入保持挂起。
			if len(m.pendingSaves) > 0 {
				m.admissionHeld = true
			}
			m.mu.Unlock()
			m.server.logger.Printf("warning: 任务 %s 待恢复迁移重试 %d 失败（rev %d）: %v", id, p.attempts, p.rev, err)
			continue
		}
		// P1-09/P1-13：成功恢复的终态任务从运行表摘除（运行表只保留未结束
		// 或落盘失败待接管的运行态）。
		m.mu.Lock()
		delete(m.recoveringSaves, id)
		if isJobTerminalStatus(p.job.Status) {
			delete(m.runs, id)
		}
		m.mu.Unlock()
		if p.finalAudit != "" {
			m.auditJobFinal(p.auth, p.job, p.finalAudit)
		}
	}
	for id, ev := range audits {
		st := m.server.readAuditStore()
		if st == nil {
			continue
		}
		if err := st.Record(ev); err != nil {
			m.mu.Lock()
			if _, ok := m.pendingAudits[id]; !ok && len(m.pendingAudits) < jobsAuditedMapLimit {
				m.pendingAudits[id] = ev
			}
			m.mu.Unlock()
		}
	}
	m.mu.Lock()
	// P1-09：仅在待恢复队列经成功保存真实排空后才恢复服务变更准入；重试耗尽
	// 留下的条目仍在队列中，准入保持挂起。R9-P1-01：分离在途的恢复义务也必须
	// 全部处理完毕（recoveringSaves 为空）才归还准入。
	if len(m.pendingSaves) == 0 && len(m.recoveringSaves) == 0 && m.admissionHeld {
		m.admissionHeld = false
	}
	m.mu.Unlock()
	// P1-13：启动恢复状态落盘失败的显式重试义务——存储恢复后磁盘收敛到
	// 已发布的 interrupted 恢复态。
	m.store.RetryPendingRecovery()
}

// requeuePendingSaveLocked 重新登记待恢复迁移（不覆盖更新的修订；调用方持有 m.mu
// 或在其临界区外调用后自行加锁）。
func (m *JobManager) requeuePendingSaveLocked(id string, p jobPendingSave) {
	m.mu.Lock()
	m.requeuePendingSave(id, p)
	// R9-P1-01：队列仍有待恢复迁移时准入保持挂起。
	if len(m.pendingSaves) > 0 {
		m.admissionHeld = true
	}
	m.mu.Unlock()
}

// requeuePendingSave 是无锁核心的待恢复迁移登记（调用方持有 m.mu）：不覆盖
// 更新的修订。
func (m *JobManager) requeuePendingSave(id string, p jobPendingSave) {
	if cur, ok := m.pendingSaves[id]; ok && cur.rev > p.rev {
		return
	}
	m.pendingSaves[id] = p
}

// retireSupersededPendingSave 在更新修订成功提交存储后退役同一任务的陈旧待
// 恢复迁移（R8-P1-01）：队列排空且无分离在途恢复义务（R9-P1-01）时恢复服务
// 变更准入。可在 run.mu 下调用（锁序 run.mu → m.mu 与既有失败登记路径一致）。
func (m *JobManager) retireSupersededPendingSave(id string, rev int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.pendingSaves[id]; ok && cur.rev <= rev {
		delete(m.pendingSaves, id)
		if len(m.pendingSaves) == 0 && len(m.recoveringSaves) == 0 {
			m.admissionHeld = false
		}
	}
}

// dispatchLoop 是有界活动任务调度器：活动任务数未达上限时按 FIFO 启动排队任务。
// 队列头未持久化（Submit 正在落盘）时等待，绝不提前派发（P1-10）。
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
			run, ok := m.runs[id]
			if !ok {
				m.queue = m.queue[1:]
				continue
			}
			if !run.persisted {
				break
			}
			m.queue = m.queue[1:]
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

// isShutdown 报告调度器是否已进入关停（P1-12：区分关停取消与操作者取消）。
func (m *JobManager) isShutdown() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

// Submit 准入并持久化新任务；任务进入 FIFO 队列等待活动槽位。创建先于 HTTP 202 返回。
// 队列槽位在生命周期锁内先于持久化预留：并发提交全部计入容量（P1-10）。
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
	// Track both the in-flight Submit call (so Shutdown's wg.Wait waits for
	// store.Create before MarkInterruptedActive/store.Close) and the queued run.
	m.wg.Add(2)
	defer m.wg.Done()
	jobCtx, cancel := context.WithCancel(m.rootCtx)
	stored := cloneBatchJob(job)
	run := &jobRunState{job: cloneBatchJob(job), ctx: jobCtx, cancel: cancel, rev: 1}
	m.runs[job.ID] = run
	m.queue = append(m.queue, job.ID)
	m.mu.Unlock()

	doc := &jobStoreDoc{Version: jobsDocVersion, Revision: 1, Job: stored, Auth: auth}
	if err := m.store.Create(doc); err != nil {
		m.mu.Lock()
		delete(m.runs, job.ID)
		m.dequeueLocked(job.ID)
		m.mu.Unlock()
		cancel()
		m.releaseWg(run)
		return err
	}
	m.mu.Lock()
	if m.closed {
		// Shutdown 恰在 Create 期间完成：队列已排空，本任务无人执行，立即回收。
		// P1-12：run 表删除与 closed 检查在同一临界区，杜绝无同步 map 访问。
		delete(m.runs, job.ID)
		m.dequeueLocked(job.ID)
		m.mu.Unlock()
		cancel()
		m.releaseWg(run)
		return errors.New("服务器正在关闭，拒绝新任务")
	}
	run.persisted = true
	m.mu.Unlock()
	m.signalWake()
	return nil
}

// dequeueLocked 从队列摘除指定任务（调用方持有 m.mu）。
func (m *JobManager) dequeueLocked(id string) {
	for i, qid := range m.queue {
		if qid == id {
			m.queue = append(m.queue[:i:i], m.queue[i+1:]...)
			return
		}
	}
}

// Cancel 请求取消任务：排队中的任务直接标 cancelled（绝不启动）并补记终态审计；
// 已启动的任务先传播取消（run.cancel）再落盘 cancelling（P1-12：取消传播先于
// 持久化）。落盘失败返回错误（P1-09：绝不返回未提交修订），失败迁移进入待恢复
// 队列（P1-09：排队取消的终态审计随恢复重试补记）。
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
		auth, _ := m.store.GetAuth(jobID)
		run.mu.Lock()
		if isJobTerminalStatus(run.job.Status) {
			// P1-09：终态可能尚未落盘成功（待恢复队列中），公开响应只返回
			// 存储已提交的修订，绝不暴露未提交状态。
			if committed, ok := m.store.Get(jobID); ok {
				run.mu.Unlock()
				return committed, nil
			}
			saved := cloneBatchJob(run.job)
			run.mu.Unlock()
			return saved, nil
		}
		run.job.Status = JobStatusCancelling
		run.rev++
		saved := cloneBatchJob(run.job)
		run.cancel()
		saveErr := m.saveRunLocked(saved, run.rev, auth, "")
		run.mu.Unlock()
		if saveErr != nil {
			return saved, saveErr
		}
		return saved, nil
	}
	// 排队未启动：摘出队列、标 cancelled、释放 wg 名额。
	m.dequeueLocked(jobID)
	delete(m.runs, jobID)
	m.mu.Unlock()
	auth, _ := m.store.GetAuth(jobID)
	run.mu.Lock()
	// R8-P2-02：排队取消为任务与每个新终态节点赋同一真实完成时间戳，历史
	// 重建绝不回退到对账时刻。
	now := time.Now().Unix()
	run.job.Status = JobStatusCancelled
	run.job.FinishedAtUnix = now
	for i := range run.job.Results {
		if !isJobNodeTerminalStatus(run.job.Results[i].Status) {
			run.job.Results[i].Status = JobNodeCancelled
			run.job.Results[i].Error = "任务取消，节点未启动"
			// R8-P2-02：排队取消的节点带明确派发前错误码，历史重建归类
			// pre_dispatch_failed（变更未执行），绝不当作 unknown/cancelled。
			run.job.Results[i].ErrorCode = "not_dispatched"
			run.job.Results[i].FinishedAtUnix = now
		}
	}
	recomputeJobProgress(&run.job)
	run.rev++
	saved := cloneBatchJob(run.job)
	saveErr := m.saveRunLocked(saved, run.rev, auth, "任务排队中取消，节点未启动")
	run.mu.Unlock()
	// P1-12：生命周期计量在每条取消出口都收敛（落盘失败也归还 wg 名额，
	// Shutdown 绝不无限等待）；终态审计随落盘成功补记，失败时由恢复队列补记。
	if saveErr == nil {
		// P1-16：排队取消同样走终态审计路径（归因取任务落盘发起身份）。
		m.auditJobFinal(auth, saved, "任务排队中取消，节点未启动")
	}
	m.releaseWg(run)
	return saved, saveErr
}

// saveRunLocked 在持有 run.mu 时持久化任务状态（修订号由调用方在锁内与快照
// 一同捕获，R3-P1-03：绝不跨临界区读取 run.rev）。失败带 jobsSaveRetries 次
// 有界重试；全部失败时登记待恢复迁移（P1-09）并返回最后错误（绝不静默吞掉）。
// P1-09：持久化降级集中化——任何状态落盘失败都在此挂起服务变更准入
// （admissionHeld），调用方无需（也不应）自行置位。
// P1-09(B)：被更新修订取代的陈旧快照（errJobStaleRevision）干净返回——更新
// 修订已提交，绝不重试、绝不入待恢复队列、绝不挂起准入。
func (m *JobManager) saveRunLocked(job BatchJob, rev int64, auth jobAuthMeta, finalAudit string) error {
	var err error
	for attempt := 0; attempt < jobsSaveRetries; attempt++ {
		if err = m.store.Save(job, rev); err == nil {
			// R8-P1-01：更新修订提交成功后，同一任务的陈旧待恢复迁移条目
			// 已被取代，干净退役；队列排空即恢复服务变更准入。
			m.retireSupersededPendingSave(job.ID, rev)
			return nil
		}
		if errors.Is(err, errJobStaleRevision) {
			// 存储已持有更新修订：本快照被取代，干净返回。
			return nil
		}
	}
	// P1-09（R7）：登记待恢复迁移与挂起准入在同一 m.mu 临界区内完成——
	// 分离临界区时，并发 worker 可在登记后、置位前通过最终准入复查。
	m.mu.Lock()
	m.requeuePendingSave(job.ID, jobPendingSave{job: cloneBatchJob(job), rev: rev, auth: auth, finalAudit: finalAudit})
	m.admissionHeld = true
	m.mu.Unlock()
	m.server.logger.Printf("warning: 任务 %s 状态落盘失败（rev %d，重试 %d 次）: %v", job.ID, rev, jobsSaveRetries, err)
	return err
}

// mutateRun 在 run.mu 下应用状态变更、递增修订号、重算进度并落盘；
// 返回落盘是否成功（调用方据此决定是否阻断变更派发，P1-09）。
func (m *JobManager) mutateRun(run *jobRunState, auth jobAuthMeta, fn func(job *BatchJob)) bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	fn(&run.job)
	run.rev++
	recomputeJobProgress(&run.job)
	saved := cloneBatchJob(run.job)
	return m.saveRunLocked(saved, run.rev, auth, "") == nil
}

// Shutdown 执行关停序列：拒绝新任务 → 取消调度器与节点上下文 → 排空队列 →
// join worker → join 调度/保留/恢复循环 → 最终排空待恢复迁移 → 落盘
// interrupted → 补记审计 → 关存储 → 关完成屏障。并发调用经单一完成屏障收敛
// （P1-12）：后到者等待首完成者收尾（含存储清理）。
// P1-12 锁序：单一锁序 m.mu → run.mu，且本函数在逐 run 获取 run.mu 前完全
// 释放 m.mu（worker 路径 run.mu → m.mu 绝不与之交错）。
func (m *JobManager) Shutdown() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		<-m.done
		return
	}
	m.closed = true
	runs := make([]*jobRunState, 0, len(m.runs))
	for _, run := range m.runs {
		runs = append(runs, run)
	}
	cancels := make([]context.CancelFunc, 0, len(runs))
	for _, run := range runs {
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
	// R8-P2-03：测试钩子——关停已越过 m.mu，进入逐 run.mu 扫描/worker join
	// 阶段（与取消/失败落盘重登记的 run.mu → m.mu 路径交错）。
	if m.shutdownScan != nil {
		close(m.shutdownScan)
	}
	// 关停时仍非终态的任务 ID（interrupted 审计只归因本次关停中断的任务，
	// 历史中断任务绝不重复补记，P1-13）。m.mu 已释放，逐个获取 run.mu。
	pendingAudit := make(map[string]bool, len(runs))
	for _, run := range runs {
		run.mu.Lock()
		if !isJobTerminalStatus(run.job.Status) {
			pendingAudit[run.job.ID] = true
		}
		run.mu.Unlock()
	}
	m.cancel()
	for _, cancel := range cancels {
		cancel()
	}
	m.wg.Wait()
	// P1-12：join 调度/保留/恢复循环，之后才做最终排空并关闭依赖存储。
	m.loopWg.Wait()
	// P1-12/P1-09：关闭存储前最终排空待恢复迁移与变更审计（失败条目保留在
	// 队列中由日志显式记录，绝不静默）。
	m.recoverPending()
	// 兜底：任何残留非终态任务（竞态窗口）标 interrupted 并落盘。
	if err := m.store.MarkInterruptedActive("Master 关停，执行结果未知"); err != nil {
		m.server.logger.Printf("warning: 关停 interrupted 状态落盘失败: %v", err)
	}
	// 关停落盘的 interrupted 任务补记终态审计（先于审计存储摘除；幂等）。
	for _, job := range m.store.List() {
		if pendingAudit[job.ID] && job.Status == JobStatusInterrupted {
			auth, _ := m.store.GetAuth(job.ID)
			m.auditJobFinal(auth, job, "Master 关停，任务中断（执行结果未知）")
		}
	}
	// P1-12：完成屏障在存储清理之后关闭——并发 Shutdown 调用者绝不早于
	// 存储收尾返回。
	_ = m.store.Close()
	close(m.done)
}
