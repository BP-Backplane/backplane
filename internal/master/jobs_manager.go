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
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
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
	m.wg.Add(1)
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
		saveErr := m.saveRunLocked(run, saved, run.rev, auth, "")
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
	saveErr := m.saveRunLocked(run, saved, run.rev, auth, "任务排队中取消，节点未启动")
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
func (m *JobManager) saveRunLocked(run *jobRunState, job BatchJob, rev int64, auth jobAuthMeta, finalAudit string) error {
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
	return m.saveRunLocked(run, saved, run.rev, auth, "") == nil
}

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
	_ = m.saveRunLocked(run, running, runningRev, auth, "")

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
	saveErr := m.saveRunLocked(run, final, finalRev, auth, "")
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
	nodeRec, nodeOK, tok, nodeRev, authRev, err := m.jobsAuthCoherentDecision(auth, running.Type, job, target, m.authGateMain)
	if err != nil {
		code := "credential_revoked"
		if errors.Is(err, errJobsAuthSnapshotUnstable) {
			code = "target_ineligible"
		}
		return m.failNodeWorker(run, auth, running, idx, JobNodeFailed, err.Error(), code)
	}
	// 主派发路径：分组/作用域复核先行（离线分类由下方 offline 判定保持既有
	// 错误码）；在线资格强制在 revalidate 回调与准入复核路径（requireOnline）。
	if err := m.server.jobsRevalidateTarget(auth, job, target, nodeRec, nodeOK, tok, false); err != nil {
		return m.failNodeWorker(run, auth, running, idx, JobNodeFailed, err.Error(), "target_ineligible")
	}
	if ctx.Err() != nil {
		return m.idleNodeWorker(run, auth, running, idx)
	}
	// P1-09/P0-02/R10：最终变更边界复查——admission 持久化/快照获取/节点会话
	// 查找/终界复核期间其他 worker 可能已挂起准入；服务变更在真正进入执行器
	// 前最后一次复查。等 m.mu 期间节点/授权修订变化时释放锁重跑一致授权决策。
	if running.Type == JobServiceControl {
		nodeRec, nodeOK, tok, _, _, err = m.serviceControlAdmissionRecheck(auth, running.Type, job, target, nodeRec, nodeOK, tok, nodeRev, authRev, m.authGateMain)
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
		if err := m.server.jobsRevalidateTarget(auth, job, target, nodeRec, nodeOK, tok, false); err != nil {
			return m.failNodeWorker(run, auth, running, idx, JobNodeFailed, err.Error(), "target_ineligible")
		}
	}
	if !nodeOK || nodeRec.Status != graph.StatusOnline || !sessionOK {
		return m.failNodeWorker(run, auth, running, idx, JobNodeOffline, "Agent not connected", "offline")
	}
	// P0-02/R9：类型专属准备（AI 采集）完成后的 revalidate 回调重跑同一完整
	// 一致终界授权决策（凭据 + 目标 + admission），Agent 执行器调用前生效。
	revalidate := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec, ok, tok, nRev, aRev, err := m.jobsAuthCoherentDecision(auth, running.Type, job, target, m.authGateRevalidate)
		if err != nil {
			return fmt.Errorf("%w: %v", errJobsDispatchRevalidate, err)
		}
		// R11-P1-01：AI 采集回调强制在线资格（采集期间节点可能已离线）。
		if err := m.server.jobsRevalidateTarget(auth, job, target, rec, ok, tok, true); err != nil {
			return fmt.Errorf("%w: %v", errJobsDispatchRevalidate, err)
		}
		// P0-02/R11：AI 采集阻塞准备完成后复核 PAT 自然过期期限（采集期间
		// 期限可能已跨越；修订线性化覆盖不到墙钟期限）。
		if jobsTokenExpired(tok) {
			return fmt.Errorf("%w: %v", errJobsDispatchRevalidate, errJobsCredentialExpired)
		}
		if running.Type == JobServiceControl {
			rec, ok, tok, _, _, err = m.serviceControlAdmissionRecheck(auth, running.Type, job, target, rec, ok, tok, nRev, aRev, m.authGateRevalidate)
			if err != nil {
				return fmt.Errorf("%w: %v", errJobsDispatchRevalidate, err)
			}
			if err := m.server.jobsRevalidateTarget(auth, job, target, rec, ok, tok, true); err != nil {
				return fmt.Errorf("%w: %v", errJobsDispatchRevalidate, err)
			}
		}
		return nil
	}
	res := m.runNode(ctx, job, target, nodeRec, sessionOK, revalidate)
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
func (m *JobManager) jobsAuthCoherentDecision(auth jobAuthMeta, jobType string, job BatchJob, target JobNodeResult, gate *jobsAuthGate) (NodeRecord, bool, *apiToken, uint64, uint64, error) {
	for attempt := 0; attempt < jobsAuthCoherentAttempts; attempt++ {
		before, nodeRev1, beforeOK := m.server.store.GetNodeWithRev(target.NodeID)
		authRev1 := m.server.jobsAuthRev()
		if gate != nil {
			gate.wait()
		}
		tok, err := m.server.jobsRevalidateCredential(auth, jobType)
		if err != nil {
			return NodeRecord{}, false, nil, nodeRev1, authRev1, err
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
				return NodeRecord{}, false, nil, nodeRev1, authRev1, errJobsCredentialExpired
			}
			var rec NodeRecord
			if beforeOK {
				rec = *before
			}
			return rec, beforeOK, tok, nodeRev1, authRev1, nil
		}
		// 凭据复核窗口内节点修订或授权修订已变化（含 ABA 转换）：重跑完整决策。
	}
	return NodeRecord{}, false, nil, 0, 0, errJobsAuthSnapshotUnstable
}

// serviceControlAdmissionRecheck 是服务变更在 m.mu 准入锁上的最终复核
// （P0-02/R10）：一致终界授权决策之后、进入执行器之前获取 m.mu 复查
// admissionHeld；等锁期间节点修订或授权修订变化时释放 m.mu 并重跑一致授权
// 决策（有界重试），admission 挂起时返回 errJobsAdmissionHeld。
func (m *JobManager) serviceControlAdmissionRecheck(auth jobAuthMeta, jobType string, job BatchJob, target JobNodeResult, nodeRec NodeRecord, nodeOK bool, tok *apiToken, nodeRev, authRev uint64, gate *jobsAuthGate) (NodeRecord, bool, *apiToken, uint64, uint64, error) {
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
			return nodeRec, nodeOK, tok, nodeRev, authRev, errJobsAdmissionHeld
		}
		_, curNodeRev, _ := m.server.store.GetNodeWithRev(target.NodeID)
		curAuthRev := m.server.jobsAuthRev()
		if curNodeRev == nodeRev && curAuthRev == authRev {
			// P0-02/R11：等准入锁可能跨过 PAT 自然过期期限；修订相等时
			// 接受快照前复核凭据期限。
			if jobsTokenExpired(tok) {
				return nodeRec, nodeOK, tok, nodeRev, authRev, errJobsCredentialExpired
			}
			return nodeRec, nodeOK, tok, nodeRev, authRev, nil
		}
		// 等 m.mu 期间节点/授权状态已变化：重跑一致授权决策后再复查。
		nodeRec, nodeOK, tok, nodeRev, authRev, err = m.jobsAuthCoherentDecision(auth, jobType, job, target, gate)
		if err != nil {
			return nodeRec, nodeOK, tok, nodeRev, authRev, err
		}
	}
	return nodeRec, nodeOK, tok, nodeRev, authRev, errJobsAuthSnapshotUnstable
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
	saveErr := m.saveRunLocked(run, saved, finalRev, auth, "任务派发复核失败："+err.Error())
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

// nodeOnline 判断节点当前在线且会话存活（派发前即时复核）。
func nodeOnline(s *Server, nodeID string) bool {
	rec, ok := s.store.GetNode(nodeID)
	if !ok || rec.Status != graph.StatusOnline {
		return false
	}
	return s.executor == nil || s.executor.HasSession(nodeID)
}
