package master

// jobs_store.go — 任务持久化：每任务一个版本化 JSON 文档（jobs/job_<id>.json），
// writeFileAtomic 原子写、目录 0700 / 文件 0600、启动恢复与保留清理。
//
// 恢复语义（规格 3.6）：
//   - 终态任务原样恢复；
//   - 曾运行/曾排队/未完成的只读采集 → 标 interrupted，执行结果未知，需显式重提；
//   - 损坏文件隔离（移入 jobs/corrupt/），不影响其他任务。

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

type JobStore struct {
	mu     sync.Mutex
	dir    string
	logger *log.Logger
	jobs   map[string]*jobStoreDoc
	nowFn  func() time.Time
	closed bool
}

func newJobStore(dir string, logger *log.Logger) (*JobStore, error) {
	if logger == nil {
		logger = log.Default()
	}
	st := &JobStore{
		dir:    filepath.Join(dir, "jobs"),
		logger: logger,
		jobs:   make(map[string]*jobStoreDoc),
		nowFn:  time.Now,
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
		if entry.IsDir() || !strings.HasPrefix(name, "job_") || !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(st.dir, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			st.quarantineCorrupt(name)
			continue
		}
		var doc jobStoreDoc
		if err := json.Unmarshal(raw, &doc); err != nil || doc.Version != jobsDocVersion || doc.Job.ID == "" {
			st.logger.Printf("warning: 任务文档损坏，已隔离: %s", name)
			st.quarantineCorrupt(name)
			continue
		}
		if !isJobTerminalStatus(doc.Job.Status) {
			markJobInterrupted(&doc.Job, "Master 重启，执行结果未知")
		}
		st.jobs[doc.Job.ID] = &doc
	}
	return nil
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
	for i := range job.Results {
		if !isJobNodeTerminalStatus(job.Results[i].Status) {
			job.Results[i].Status = JobNodeInterrupted
			job.Results[i].Error = reason
		}
	}
	job.Status = JobStatusInterrupted
	if job.FinishedAtUnix == 0 {
		job.FinishedAtUnix = time.Now().Unix()
	}
	recomputeJobProgress(job)
}

func (st *JobStore) pathFor(id string) string {
	return filepath.Join(st.dir, "job_"+id+".json")
}

func (st *JobStore) persistDoc(doc *jobStoreDoc) error {
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(st.pathFor(doc.Job.ID), raw)
}

// Create 持久化新任务（创建先于 HTTP 202 返回）。
func (st *JobStore) Create(doc *jobStoreDoc) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return errors.New("任务存储已关闭")
	}
	if _, exists := st.jobs[doc.Job.ID]; exists {
		return fmt.Errorf("任务 %s 已存在", doc.Job.ID)
	}
	if err := st.persistDoc(doc); err != nil {
		return err
	}
	st.jobs[doc.Job.ID] = doc
	return nil
}

// Save 持久化任务当前状态（终态节点结果/进度/状态变更均须落盘后才发布）。
func (st *JobStore) Save(job BatchJob) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return errors.New("任务存储已关闭")
	}
	doc, ok := st.jobs[job.ID]
	if !ok {
		return fmt.Errorf("任务 %s 不存在", job.ID)
	}
	doc.Job = job
	return st.persistDoc(doc)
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
func (st *JobStore) MarkInterruptedActive(reason string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, doc := range st.jobs {
		if isJobTerminalStatus(doc.Job.Status) {
			continue
		}
		markJobInterrupted(&doc.Job, reason)
		_ = st.persistDoc(doc)
	}
}

// enforceRetention 清理终态任务：超过 30 天或超出 500 条的最旧终态任务；
// 绝不删除活动任务。
func (st *JobStore) enforceRetention() {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.nowFn()
	cutoff := now.Add(-time.Duration(jobsRetentionDays) * 24 * time.Hour).Unix()
	type terminalDoc struct {
		id   string
		when int64
	}
	var terminals []terminalDoc
	for id, doc := range st.jobs {
		if !isJobTerminalStatus(doc.Job.Status) {
			continue
		}
		when := doc.Job.FinishedAtUnix
		if when == 0 {
			when = doc.Job.CreatedAtUnix
		}
		terminals = append(terminals, terminalDoc{id: id, when: when})
	}
	drop := func(id string) {
		delete(st.jobs, id)
		_ = os.Remove(st.pathFor(id))
	}
	for _, term := range terminals {
		if term.when < cutoff {
			drop(term.id)
		}
	}
	// 重新收集（过期删除后）并按时间升序裁剪到上限。
	terminals = terminals[:0]
	for id, doc := range st.jobs {
		if !isJobTerminalStatus(doc.Job.Status) {
			continue
		}
		when := doc.Job.FinishedAtUnix
		if when == 0 {
			when = doc.Job.CreatedAtUnix
		}
		terminals = append(terminals, terminalDoc{id: id, when: when})
	}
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
	st.mu.Unlock()
	st.enforceRetention()
	return nil
}

func cloneBatchJob(job BatchJob) BatchJob {
	out := job
	if job.Results != nil {
		out.Results = append([]JobNodeResult(nil), job.Results...)
	}
	return out
}
