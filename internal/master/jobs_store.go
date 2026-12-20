package master

// jobs_store.go — 任务持久化：每任务一个版本化 JSON 文档（jobs/job_<id>.json），
// writeFileAtomic 原子写、目录 0700 / 文件 0600、启动恢复与保留清理。
//
// 恢复语义（规格 3.6）：
//   - 终态任务原样恢复；
//   - 曾运行/曾排队/未完成的只读采集 → 标 interrupted，执行结果未知，需显式重提；
//     恢复后的文档立即落盘（P1-13：先持久化再暴露存储）；
//   - 确认损坏文件隔离（移入 jobs/corrupt/），不影响其他任务；瞬时读取失败
//     （I/O/权限）绝不隔离：登记 unreadable，文档原地保留（R13-P1-02）。
//
// 修订语义（P1-09）：每次 Save 携带单调修订号；先落盘成功后才替换内存文档；
// 旧修订（并发 worker 的陈旧快照）被拒绝，绝不覆盖新修订。

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// errJobStaleRevision 标记被更新修订取代的陈旧待恢复迁移（P1-09）：存储已持有
// 更新修订时拒绝旧快照，恢复队列据此干净丢弃（绝非存储 I/O 失败，绝不无限重试）。
var errJobStaleRevision = errors.New("修订号已被更新修订取代")

// errJobNotFound 标记存储中已不存在的任务（R8-P1-01）：任务已被保留清理退役
// 或被更新修订取代后删除，对应待恢复迁移干净退役（绝非存储 I/O 失败）。
var errJobNotFound = errors.New("任务不存在")

type JobStore struct {
	mu     sync.Mutex
	dir    string
	logger *log.Logger
	jobs   map[string]*jobStoreDoc
	revs   map[string]int64 // 每任务当前修订号
	nowFn  func() time.Time
	closed bool
	// pendingRecovery 登记启动恢复状态落盘失败的文档（P1-13：显式重试义务）：
	// 内存已发布 interrupted 恢复态但磁盘仍是旧修订，恢复循环周期重试直到
	// 落盘成功（JobManager.recoverPending 调用 RetryPendingRecovery 排空）。
	pendingRecovery map[string]*jobStoreDoc
	// unreadable 登记启动读取失败（瞬时 I/O/权限，非确认损坏）的任务文档 ID
	// （R13-P1-02）：文档绝不隔离（保留在 jobs/ 原地），幂等对账保留引用这些
	// ID 的映射，重放对不确定 ID fail-closed，直到重启后重新读取。
	unreadable map[string]struct{}
	// saveErrFn / persistErrFn / preCreateFn 是测试注入的故障/延迟钩子
	// （P1-09/P1-11/P1-13 回归用）。
	saveErrFn    func(job BatchJob, rev int64) error
	persistErrFn func(doc *jobStoreDoc) error
	preCreateFn  func(doc *jobStoreDoc)
}

func newJobStore(dir string, logger *log.Logger) (*JobStore, error) {
	if logger == nil {
		logger = log.Default()
	}
	st := &JobStore{
		dir:             filepath.Join(dir, "jobs"),
		logger:          logger,
		jobs:            make(map[string]*jobStoreDoc),
		revs:            make(map[string]int64),
		pendingRecovery: make(map[string]*jobStoreDoc),
		unreadable:      make(map[string]struct{}),
		nowFn:           time.Now,
	}
	if err := os.MkdirAll(st.dir, 0o700); err != nil {
		return nil, err
	}
	if err := st.loadExisting(); err != nil {
		return nil, err
	}
	return st, nil
}

// loadExisting 读取全部任务文档并执行启动恢复；损坏文件隔离。
func (st *JobStore) loadExisting() error {
	entries, err := os.ReadDir(st.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "job_") || !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(name, "job_"), ".json")
		if entry.IsDir() {
			// R13-P1-02 反例 D：目录占据任务文档路径，读取必然失败（EISDIR，
			// 与权限无关，特权 runner 同样成立）：按不可读登记（原地保留、
			// 幂等映射保留、重放 fail-closed），绝不隔离。
			if id != "" {
				st.unreadable[id] = struct{}{}
			}
			st.logger.Printf("warning: 任务文档路径为目录（登记 unreadable，原地保留）: %s", name)
			continue
		}
		path := filepath.Join(st.dir, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			// R13-P1-02：区分确认缺失与瞬时读取失败（I/O/权限）。瞬时失败绝不
			// 隔离：登记为不可读（按文件名提取任务 ID），文档原地保留，幂等
			// 对账保留引用该 ID 的映射。
			if os.IsNotExist(err) {
				continue
			}
			if id != "" {
				st.unreadable[id] = struct{}{}
			}
			st.logger.Printf("warning: 任务文档暂时读取失败（不隔离，原地保留）: %s: %v", name, err)
			continue
		}
		var doc jobStoreDoc
		if err := json.Unmarshal(raw, &doc); err != nil || doc.Version < 1 || doc.Version > jobsDocVersion || doc.Job.ID == "" {
			st.logger.Printf("warning: 任务文档损坏，已隔离: %s", name)
			st.quarantineCorrupt(name)
			continue
		}
		if doc.Revision <= 0 {
			doc.Revision = 1
		}
		// P1-16（R8/R9）：v1 历史文档只升版本号，mutation_audited 保持持久化
		// 原值（通常为 false）。e897098 的排队取消路径写入的正是 FinalAudited=
		// true 且 MutationAudited=false 的真实未完成义务——升级时绝不盲目提升
		// 为 true（否则真实未完成义务被静默当作完成，PendingMutationAudit 永久
		// 排除）。义务按持久化值保留，由周期对账（PendingMutationAudit →
		// reconcileFinalAudits）重建一次：AuditStore 按确定性 jsm_<job>_<node>
		// ID 去重，已交付事件绝不重复，对账完成后 MarkMutationAudited 标记 true。
		// v2 及以后文档的 MutationAudited=false 同样是真实未完成义务，加载时
		// 绝不提升为 true。
		if doc.Version < jobsDocVersion {
			doc.Version = jobsDocVersion
		}
		if !isJobTerminalStatus(doc.Job.Status) {
			markJobInterrupted(&doc.Job, "Master 重启，执行结果未知")
			// P1-13：恢复状态先尝试落盘；瞬时落盘失败（含一次重试）绝不隔离
			// 有效文档——内存发布 interrupted 恢复态，文档登记为显式重试义务
			// （pendingRecovery），由恢复循环周期重试直到磁盘收敛。
			if err := st.persistDoc(&doc); err != nil {
				if err2 := st.persistDoc(&doc); err2 != nil {
					if st.pendingRecovery == nil {
						st.pendingRecovery = make(map[string]*jobStoreDoc)
					}
					st.pendingRecovery[doc.Job.ID] = &doc
					st.logger.Printf("warning: 任务 %s 恢复状态落盘失败（登记重试义务，不隔离）: %v", doc.Job.ID, err2)
				}
			}
		}
		st.jobs[doc.Job.ID] = &doc
		st.revs[doc.Job.ID] = doc.Revision
	}
	return nil
}

// RetryPendingRecovery 重试启动恢复状态落盘失败的文档（P1-13：显式重试义务），
// 成功落盘后移出队列；返回本次成功排空的条数。存储恢复后由恢复循环周期调用，
// 保证磁盘最终收敛到已发布的 interrupted 恢复态。
// P1-13：修订号感知——恢复文档登记后若已提交更新修订（如 MarkFinalAudited
// 克隆-交换 N → N+1），陈旧恢复文档绝不覆盖新修订，义务干净退役。
func (st *JobStore) RetryPendingRecovery() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	n := 0
	for id, doc := range st.pendingRecovery {
		cur, live := st.jobs[id]
		if !live {
			// R7-P2-01：任务已被保留清理/更新修订取代退役——绝不把已删除
			// 的任务文档复活到磁盘（下次重启幽灵重现）。
			delete(st.pendingRecovery, id)
			n++
			continue
		}
		if cur.Revision > doc.Revision {
			// 更新修订已提交：陈旧恢复义务被取代，干净退役。
			delete(st.pendingRecovery, id)
			n++
			continue
		}
		if err := st.persistDoc(doc); err != nil {
			continue
		}
		delete(st.pendingRecovery, id)
		n++
	}
	return n
}

// PendingRecoveryCount 返回待重试的启动恢复落盘失败条数（测试观测用）。
func (st *JobStore) PendingRecoveryCount() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.pendingRecovery)
}

// quarantineCorrupt 把损坏文档移入 jobs/corrupt/（隔离而非删除，保留取证）。
func (st *JobStore) quarantineCorrupt(name string) {
	src := filepath.Join(st.dir, name)
	dstDir := filepath.Join(st.dir, "corrupt")
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return
	}
	_ = os.Rename(src, filepath.Join(dstDir, name))
}

// markJobInterrupted 把非终态任务标记为 interrupted：未结束节点标 interrupted。
func markJobInterrupted(job *BatchJob, reason string) {
	now := time.Now().Unix()
	for i := range job.Results {
		if !isJobNodeTerminalStatus(job.Results[i].Status) {
			job.Results[i].Status = JobNodeInterrupted
			job.Results[i].Error = reason
			// R8-P2-02：重启中断的节点结果携带真实完成时间戳，历史重建绝不
			// 回退到对账时刻。
			if job.Results[i].FinishedAtUnix == 0 {
				job.Results[i].FinishedAtUnix = now
			}
		}
	}
	job.Status = JobStatusInterrupted
	if job.FinishedAtUnix == 0 {
		job.FinishedAtUnix = now
	}
	recomputeJobProgress(job)
}

func (st *JobStore) pathFor(id string) string {
	return filepath.Join(st.dir, "job_"+id+".json")
}

func (st *JobStore) persistDoc(doc *jobStoreDoc) error {
	if st.persistErrFn != nil {
		if err := st.persistErrFn(doc); err != nil {
			return err
		}
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(st.pathFor(doc.Job.ID), raw)
}

// Create 持久化新任务（创建先于 HTTP 202 返回），并执行保留清理（P1-13：
// 保留策略在正常运行期间持续生效，不只有关闭时一次）。
func (st *JobStore) Create(doc *jobStoreDoc) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return errors.New("任务存储已关闭")
	}
	if _, exists := st.jobs[doc.Job.ID]; exists {
		return fmt.Errorf("任务 %s 已存在", doc.Job.ID)
	}
	if doc.Revision <= 0 {
		doc.Revision = 1
	}
	// preCreateFn 是测试注入的持久化前钩子（P1-11 并发同键回归用）。
	if st.preCreateFn != nil {
		st.preCreateFn(doc)
	}
	if err := st.persistDoc(doc); err != nil {
		return err
	}
	st.jobs[doc.Job.ID] = doc
	st.revs[doc.Job.ID] = doc.Revision
	st.enforceRetentionLocked()
	return nil
}

// Save 以单调修订号持久化任务状态：先原子落盘，成功后才替换已发布的内存文档；
// 修订号不高于当前值的陈旧快照被拒绝（P1-09）。任务进入终态时同步执行保留
// 清理（P1-13：终态迁移即触发保留，不等创建/关闭）。
func (st *JobStore) Save(job BatchJob, rev int64) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return errors.New("任务存储已关闭")
	}
	doc, ok := st.jobs[job.ID]
	if !ok {
		return fmt.Errorf("任务 %s 不存在: %w", job.ID, errJobNotFound)
	}
	if rev <= st.revs[job.ID] {
		return fmt.Errorf("任务 %s 修订号过期（%d ≤ %d）: %w", job.ID, rev, st.revs[job.ID], errJobStaleRevision)
	}
	if st.saveErrFn != nil {
		if err := st.saveErrFn(job, rev); err != nil {
			return err
		}
	}
	next := cloneBatchJob(job)
	nextDoc := &jobStoreDoc{Version: jobsDocVersion, Revision: rev, Job: next, Auth: doc.Auth, FinalAudited: doc.FinalAudited, MutationAudited: doc.MutationAudited}
	if err := st.persistDoc(nextDoc); err != nil {
		return err
	}
	st.jobs[job.ID] = nextDoc
	st.revs[job.ID] = rev
	// R7-P2-01：更新修订已提交，陈旧启动恢复义务干净退役。
	delete(st.pendingRecovery, job.ID)
	if isJobTerminalStatus(job.Status) {
		st.enforceRetentionLocked()
	}
	return nil
}

// JobUnreadable 报告任务文档是否在启动时读取失败（瞬时 I/O/权限，未隔离，
// R13-P1-02）：幂等重放对不确定任务 ID fail-closed。
func (st *JobStore) JobUnreadable(id string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	_, ok := st.unreadable[id]
	return ok
}

// Get 返回任务副本。
func (st *JobStore) Get(id string) (BatchJob, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	doc, ok := st.jobs[id]
	if !ok {
		return BatchJob{}, false
	}
	return cloneBatchJob(doc.Job), true
}

// GetAuth 返回任务私有授权元数据。
func (st *JobStore) GetAuth(id string) (jobAuthMeta, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	doc, ok := st.jobs[id]
	if !ok {
		return jobAuthMeta{}, false
	}
	return doc.Auth, true
}

// List 按创建时间倒序返回全部任务。
func (st *JobStore) List() []BatchJob {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]BatchJob, 0, len(st.jobs))
	for _, doc := range st.jobs {
		out = append(out, cloneBatchJob(doc.Job))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAtUnix != out[j].CreatedAtUnix {
			return out[i].CreatedAtUnix > out[j].CreatedAtUnix
		}
		return out[i].ID > out[j].ID
	})
	return out
}

// ActiveCount 返回非终态任务数。
func (st *JobStore) ActiveCount() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	n := 0
	for _, doc := range st.jobs {
		if !isJobTerminalStatus(doc.Job.Status) {
			n++
		}
	}
	return n
}

// MarkInterruptedActive 把全部非终态任务标为 interrupted 并落盘（关停/恢复共用）。
// 先克隆文档标记并落盘，成功后才替换已发布内存文档（P1-12：绝不就地改动已
// 发布文档）；返回首个落盘失败。
func (st *JobStore) MarkInterruptedActive(reason string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	var firstErr error
	for _, doc := range st.jobs {
		if isJobTerminalStatus(doc.Job.Status) {
			continue
		}
		next := cloneBatchJob(doc.Job)
		markJobInterrupted(&next, reason)
		nextDoc := &jobStoreDoc{Version: jobsDocVersion, Revision: doc.Revision + 1, Job: next, Auth: doc.Auth, FinalAudited: doc.FinalAudited, MutationAudited: doc.MutationAudited}
		if err := st.persistDoc(nextDoc); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		st.jobs[doc.Job.ID] = nextDoc
		st.revs[doc.Job.ID] = nextDoc.Revision
		// R7-P2-01：更新修订已提交，陈旧启动恢复义务干净退役。
		delete(st.pendingRecovery, doc.Job.ID)
	}
	return firstErr
}

// MarkFinalAudited 持久化终态审计补记标记（P1-13/P1-16：重启后幂等，不重复补记）。
// 克隆-交换：先持久化新文档，成功后才替换已发布内存文档（绝不就地改动）。
func (st *JobStore) MarkFinalAudited(id string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	doc, ok := st.jobs[id]
	if !ok || doc.FinalAudited {
		return nil
	}
	next := jobStoreDoc{Version: doc.Version, Revision: doc.Revision + 1, Job: cloneBatchJob(doc.Job), Auth: doc.Auth, FinalAudited: true, MutationAudited: doc.MutationAudited}
	if err := st.persistDoc(&next); err != nil {
		return err
	}
	st.jobs[id] = &next
	st.revs[id] = next.Revision
	delete(st.pendingRecovery, id)
	return nil
}

// PendingFinalAudit 返回尚未补记终态审计的终态任务（启动对账用，P1-13）。
func (st *JobStore) PendingFinalAudit() []BatchJob {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []BatchJob
	for _, doc := range st.jobs {
		if doc.FinalAudited || !isJobTerminalStatus(doc.Job.Status) {
			continue
		}
		out = append(out, cloneBatchJob(doc.Job))
	}
	return out
}

// PendingMutationAudit 返回尚未完成逐目标变更审计对账的终态服务任务
// （P1-16：周期对账只重建未完成的变更审计义务，绝不重放全部保留任务）。
func (st *JobStore) PendingMutationAudit() []BatchJob {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []BatchJob
	for _, doc := range st.jobs {
		if doc.MutationAudited || doc.Job.Type != JobServiceControl || !isJobTerminalStatus(doc.Job.Status) {
			continue
		}
		out = append(out, cloneBatchJob(doc.Job))
	}
	return out
}

// MarkMutationAudited 持久化变更审计义务完成标记（P1-16：对账幂等，重启后
// 不重复重建）。克隆-交换：先持久化新文档，成功后才替换已发布内存文档。
func (st *JobStore) MarkMutationAudited(id string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	doc, ok := st.jobs[id]
	if !ok || doc.MutationAudited {
		return nil
	}
	next := jobStoreDoc{Version: doc.Version, Revision: doc.Revision + 1, Job: cloneBatchJob(doc.Job), Auth: doc.Auth, FinalAudited: doc.FinalAudited, MutationAudited: true}
	if err := st.persistDoc(&next); err != nil {
		return err
	}
	st.jobs[id] = &next
	st.revs[id] = next.Revision
	delete(st.pendingRecovery, id)
	return nil
}

// EnforceRetention 执行保留清理（周期任务入口，P1-13）。
func (st *JobStore) EnforceRetention() {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return
	}
	st.enforceRetentionLocked()
}

// IsClosedForTest 报告存储是否已关闭（P1-12 关停屏障断言用）。
func (st *JobStore) IsClosedForTest() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.closed
}

// enforceRetentionLocked 清理终态任务：超过 30 天或超出 500 条的最旧终态任务；
// 绝不删除活动任务。调用方持有 st.mu。
func (st *JobStore) enforceRetentionLocked() {
	now := st.nowFn()
	cutoff := now.Add(-time.Duration(jobsRetentionDays) * 24 * time.Hour).Unix()
	type terminalDoc struct {
		id   string
		when int64
	}
	drop := func(id string) {
		delete(st.jobs, id)
		delete(st.revs, id)
		delete(st.unreadable, id)
		// R7-P2-01：任务退役时同步摘除启动恢复义务——RetryPendingRecovery
		// 绝不把已删除的任务文档复活到磁盘。
		delete(st.pendingRecovery, id)
		_ = os.Remove(st.pathFor(id))
	}
	collect := func() []terminalDoc {
		var terminals []terminalDoc
		for id, doc := range st.jobs {
			if !isJobTerminalStatus(doc.Job.Status) {
				continue
			}
			// P1-13：终态审计对账未完成（FinalAudited=false，含待恢复队列中
			// 尚未落盘终态的任务）绝不删除——恢复义务独立于保留策略。
			if !doc.FinalAudited {
				continue
			}
			// P1-16（R7）：变更审计义务未完成的服务任务同样受保护——周期
			// 对账依赖该文档作为唯一重建来源。
			if doc.Job.Type == JobServiceControl && !doc.MutationAudited {
				continue
			}
			when := doc.Job.FinishedAtUnix
			if when == 0 {
				when = doc.Job.CreatedAtUnix
			}
			terminals = append(terminals, terminalDoc{id: id, when: when})
		}
		return terminals
	}
	for _, term := range collect() {
		if term.when < cutoff {
			drop(term.id)
		}
	}
	// 重新收集（过期删除后）并按时间升序裁剪到上限。
	terminals := collect()
	sort.Slice(terminals, func(i, j int) bool { return terminals[i].when < terminals[j].when })
	for len(terminals) > jobsRetentionTerminal {
		drop(terminals[0].id)
		terminals = terminals[1:]
	}
}

// Close 执行保留清理并关闭存储（幂等）。
func (st *JobStore) Close() error {
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return nil
	}
	st.closed = true
	st.enforceRetentionLocked()
	st.mu.Unlock()
	return nil
}

func cloneBatchJob(job BatchJob) BatchJob {
	out := job
	if job.Results != nil {
		out.Results = append([]JobNodeResult(nil), job.Results...)
	}
	return out
}
