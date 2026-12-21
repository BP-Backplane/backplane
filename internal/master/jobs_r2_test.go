package master

// jobs_r2_test.go — Round-2 Audit S3 回归测试（P1-09/P1-10/P1-12/P1-13/P1-16）。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
)

// ---------------- P1-10：归一化服务锁排他 + 键控锁取消/清理 ----------------

// TestJobServiceLockNormalizedExclusion 验证 P1-10：单元名按 Agent 同规则
// 归一化后互斥——"nginx" 与 "nginx.service" 指向同一实际服务，同节点串行。
func TestJobServiceLockNormalizedExclusion(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "svc"}})
	mkJob := func(id, unit string) BatchJob {
		j := BatchJob{ID: id, Type: JobServiceControl, Group: "svc", Status: JobStatusQueued,
			CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
			Params:  JobParams{Unit: unit, Operation: "restart"},
			Results: []JobNodeResult{{NodeID: "n1", Status: JobNodePending}}}
		recomputeJobProgress(&j)
		return j
	}
	if err := srv.jobManager.Submit(mkJob("lock_a", "nginx"), jobAuthMeta{Actor: "admin"}); err != nil {
		t.Fatal(err)
	}
	// 等 job_a 进入执行（持有单元锁）。
	deadline := time.Now().Add(5 * time.Second)
	for exec.countAll.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if err := srv.jobManager.Submit(mkJob("lock_b", "nginx.service"), jobAuthMeta{Actor: "admin"}); err != nil {
		t.Fatal(err)
	}
	// job_b 必须等待归一化后的同一把锁：绝不同时进入 ExecuteCommand。
	time.Sleep(100 * time.Millisecond)
	if got := exec.countAll.Load(); got != 1 {
		t.Fatalf("normalized units must serialize, concurrent executions: %d", got)
	}
	close(exec.block)
	waitForJobTerminal(t, srv, "lock_a")
	waitForJobTerminal(t, srv, "lock_b")
	if got := exec.maxConcurrency(); got > 1 {
		t.Fatalf("max concurrency %d > 1", got)
	}
}

// TestJobsKeyedMutexCancelAwareAndCleanup 验证 P1-10：键控锁取消感知 +
// 无等待者时表项清理（有界保留）。
func TestJobsKeyedMutexCancelAwareAndCleanup(t *testing.T) {
	k := newJobsKeyedMutex()
	// 取消感知：ctx 已取消时 acquire 立即返回错误且不残留表项。
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := k.acquire("k1", cctx); err == nil {
		t.Fatal("canceled ctx must fail acquire")
	}
	if len(k.locks) != 0 {
		t.Fatalf("lock table not cleaned: %+v", k.locks)
	}
	// 正常获取/释放后表项清理。
	rel, err := k.acquire("k2", context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rel()
	if len(k.locks) != 0 {
		t.Fatalf("lock entry retained after release: %+v", k.locks)
	}
	// 等待者取消：持有者释放后不残留。
	rel1, err := k.acquire("k3", context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wctx, wcancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := k.acquire("k3", wctx)
		errCh <- err
	}()
	time.Sleep(50 * time.Millisecond)
	wcancel()
	if err := <-errCh; err == nil {
		t.Fatal("waiting acquirer must observe cancellation")
	}
	rel1()
	if len(k.locks) != 0 {
		t.Fatalf("lock table not cleaned after waiter cancel: %+v", k.locks)
	}
}

// TestJobQueueReservationCountsInFlight 验证 P1-10：队列容量在生命周期锁内
// 先于持久化预留——并发提交恰好填满容量，超出的拒绝。
func TestJobQueueReservationCountsInFlight(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	capacity := jobsMaxActiveJobs + jobsQueueCapacity
	var nodes []NodeRecord
	for i := 0; i <= capacity; i++ {
		nodes = append(nodes, NodeRecord{ID: "q" + itoa(i), Status: graph.StatusOnline, Meta: NodeMeta{Group: "cap"}})
	}
	srv := jobTestServerWithNodes(t, exec, nodes...)
	var wg sync.WaitGroup
	errs := make(chan error, capacity+1)
	for i := 0; i <= capacity; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			j := BatchJob{ID: "qjob" + itoa(i), Type: JobHardwareSnapshot, Group: "cap", Status: JobStatusQueued,
				CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
				Results: []JobNodeResult{{NodeID: "q" + itoa(i), Status: JobNodePending}}}
			recomputeJobProgress(&j)
			errs <- srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin"})
		}(i)
	}
	wg.Wait()
	close(errs)
	var accepted, rejected int
	for err := range errs {
		if err == nil {
			accepted++
		} else {
			rejected++
		}
	}
	if accepted != capacity || rejected != 1 {
		t.Fatalf("expected %d accepted + 1 rejected, got %d/%d", capacity, accepted, rejected)
	}
	close(exec.block)
}

// ---------------- P1-09：持久化失败传播/保留/准入挂起 ----------------

// TestJobPersistFailureRetainsRunAndHoldsAdmission 验证 P1-09：终态落盘失败
// 的任务保留在运行表供恢复，服务变更准入挂起，取消返回错误。
func TestJobPersistFailureRetainsRunAndHoldsAdmission(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "pf1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "pf"}})
	// 第 3 次起 Save 全部失败：running 落盘（1）与 admission 落盘（2）成功，
	// 节点进入执行（阻塞）；取消的 cancelling 落盘（3）与终态落盘失败。
	var saves int64
	srv.jobManager.store.saveErrFn = func(job BatchJob, rev int64) error {
		if atomic.AddInt64(&saves, 1) >= 3 {
			return errors.New("disk full")
		}
		return nil
	}
	j := BatchJob{ID: "job_pf", Type: JobServiceControl, Group: "pf", Status: JobStatusQueued,
		CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "pf1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin"}); err != nil {
		t.Fatal(err)
	}
	waitForNodeStart(t, exec, 1)
	// 节点执行中取消：cancelling 落盘失败必须返回错误。
	if _, err := srv.jobManager.Cancel("job_pf"); err == nil {
		t.Fatal("cancel must report uncommitted save failure")
	}
	close(exec.block)
	deadline := time.Now().Add(5 * time.Second)
	for {
		srv.jobManager.mu.Lock()
		held := srv.jobManager.admissionHeld
		_, retained := srv.jobManager.runs["job_pf"]
		srv.jobManager.mu.Unlock()
		if held && retained {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("persist failure never retained run / held admission")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---------------- P1-13：恢复落盘失败发布 / 终态保留 / 审计对账 ----------------

// TestJobStoreRecoveryPersistFailurePublishes 验证 P1-13（R4）：恢复状态落盘
// 失败（含重试）时内存照常发布 interrupted 恢复态（有效文档绝不因瞬时落盘
// 故障被隔离），后续 Save/关停落盘收敛磁盘状态。
func TestJobStoreRecoveryPersistFailurePublishes(t *testing.T) {
	dir := t.TempDir()
	st, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	running := BatchJob{ID: "job_rec", Type: JobHardwareSnapshot, Group: "g", Status: JobStatusRunning,
		CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodeRunning}}}
	recomputeJobProgress(&running)
	if err := st.Create(&jobStoreDoc{Version: jobsDocVersion, Job: running, Auth: jobAuthMeta{Actor: "admin"}}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	// 重建存储并注入恢复落盘故障：文档必须发布 interrupted 恢复态，绝不隔离。
	st2 := &JobStore{
		dir:          filepath.Join(dir, "jobs"),
		logger:       log.New(io.Discard, "", 0),
		jobs:         make(map[string]*jobStoreDoc),
		revs:         make(map[string]int64),
		nowFn:        time.Now,
		persistErrFn: func(doc *jobStoreDoc) error { return errors.New("read-only fs") },
	}
	if err := st2.loadExisting(); err != nil {
		t.Fatal(err)
	}
	job, ok := st2.Get("job_rec")
	if !ok || job.Status != JobStatusInterrupted {
		t.Fatalf("interrupted recovery state must be published: ok=%v status=%q", ok, job.Status)
	}
	if _, err := os.Stat(filepath.Join(dir, "jobs", "corrupt", "job_job_rec.json")); err == nil {
		t.Fatal("recovered doc must not be quarantined on transient persist failure")
	}
	// P1-13（R5）：落盘失败登记为显式重试义务；存储恢复后重试排空，新开的
	// 存储从磁盘收敛到已发布的 interrupted 恢复态（绝不长期停留在旧修订）。
	if st2.PendingRecoveryCount() != 1 {
		t.Fatalf("failed recovery persist must register a retry obligation, got %d", st2.PendingRecoveryCount())
	}
	st2.persistErrFn = nil
	if n := st2.RetryPendingRecovery(); n != 1 {
		t.Fatalf("recovery retry must converge disk state, retried %d", n)
	}
	// Section 7（R7）：重开存储之前检查原始已提交文档（rev 1 + interrupted）。
	rawDoc, err := os.ReadFile(filepath.Join(dir, "jobs", "job_job_rec.json"))
	if err != nil {
		t.Fatal(err)
	}
	var committed jobStoreDoc
	if err := json.Unmarshal(rawDoc, &committed); err != nil {
		t.Fatal(err)
	}
	if committed.Revision != 1 || committed.Job.Status != JobStatusInterrupted {
		t.Fatalf("raw committed doc must carry interrupted recovery state at rev 1: %+v", committed)
	}
	st3, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st3.Close() }()
	job3, ok := st3.Get("job_rec")
	if !ok || job3.Status != JobStatusInterrupted {
		t.Fatalf("disk must converge to interrupted recovery state: ok=%v status=%q", ok, job3.Status)
	}
}

// TestJobStoreRecoveryRetryRevisionAware 验证 P1-13（R6）：恢复文档登记后若
// 已提交更新修订（如 MarkFinalAudited 克隆-交换 N → N+1），陈旧恢复文档绝不
// 覆盖新修订——RetryPendingRecovery 干净退役义务（不落盘、不计入收敛），
// 磁盘保持新修订状态。
func TestJobStoreRecoveryRetryRevisionAware(t *testing.T) {
	dir := t.TempDir()
	st, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	running := BatchJob{ID: "job_rrev", Type: JobHardwareSnapshot, Group: "g", Status: JobStatusRunning,
		CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodeRunning}}}
	recomputeJobProgress(&running)
	if err := st.Create(&jobStoreDoc{Version: jobsDocVersion, Job: running, Auth: jobAuthMeta{Actor: "admin"}}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	// 恢复落盘失败：陈旧 interrupted 文档（rev 1）登记为待恢复义务。
	st2 := &JobStore{
		dir:          filepath.Join(dir, "jobs"),
		logger:       log.New(io.Discard, "", 0),
		jobs:         make(map[string]*jobStoreDoc),
		revs:         make(map[string]int64),
		nowFn:        time.Now,
		persistErrFn: func(doc *jobStoreDoc) error { return errors.New("read-only fs") },
	}
	if err := st2.loadExisting(); err != nil {
		t.Fatal(err)
	}
	if st2.PendingRecoveryCount() != 1 {
		t.Fatalf("failed recovery persist must register a retry obligation, got %d", st2.PendingRecoveryCount())
	}
	// 存储恢复后提交更新修订（rev 2，真实 MarkFinalAudited 克隆-交换）。
	st2.persistErrFn = nil
	if err := st2.MarkFinalAudited("job_rrev"); err != nil {
		t.Fatal(err)
	}
	// R7-P2-01：更新修订提交即显式退役陈旧恢复义务（无需等待 Retry）。
	if st2.PendingRecoveryCount() != 0 {
		t.Fatalf("newer commit must retire stale recovery obligation, got %d", st2.PendingRecoveryCount())
	}
	if n := st2.RetryPendingRecovery(); n != 0 {
		t.Fatalf("retired recovery obligation must not retry, retried %d", n)
	}
	// Section 7（R7）：重开存储之前检查原始已提交文档（rev 2 + final_audited）。
	rawDoc, err := os.ReadFile(filepath.Join(dir, "jobs", "job_job_rrev.json"))
	if err != nil {
		t.Fatal(err)
	}
	var committed jobStoreDoc
	if err := json.Unmarshal(rawDoc, &committed); err != nil {
		t.Fatal(err)
	}
	if committed.Revision != 2 || !committed.FinalAudited || committed.Job.Status != JobStatusInterrupted {
		t.Fatalf("raw committed doc must carry rev 2 final-audited interrupted state: %+v", committed)
	}
	// 磁盘保持 rev 2 状态：新开存储读到 interrupted，绝不被陈旧 rev 1 覆盖。
	st3, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st3.Close() }()
	job3, ok := st3.Get("job_rrev")
	if !ok || job3.Status != JobStatusInterrupted {
		t.Fatalf("newer revision must survive stale recovery retire: ok=%v status=%q", ok, job3.Status)
	}
}

// TestJobRetentionOnTerminalTransition 验证 P1-13：任务进入终态即触发保留
// 清理（绝不只在创建/关闭时）。
func TestJobRetentionOnTerminalTransition(t *testing.T) {
	dir := t.TempDir()
	st, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	now := time.Now()
	st.mu.Lock()
	st.nowFn = func() time.Time { return now }
	st.mu.Unlock()
	old := BatchJob{ID: "job_oldterm", Type: JobPackageCheck, Group: "g", Status: JobStatusRunning,
		CreatedAtUnix: now.Add(-40 * 24 * time.Hour).Unix(), Concurrency: 1, TimeoutSec: 10}
	recomputeJobProgress(&old)
	// FinalAudited=true：审计对账完成的终态任务才参与保留清理（P1-13）。
	if err := st.Create(&jobStoreDoc{Version: jobsDocVersion, Job: old, Auth: jobAuthMeta{}, FinalAudited: true}); err != nil {
		t.Fatal(err)
	}
	// 迁移到终态（完成时间 40 天前）→ 保存即触发保留清理。
	old.Status = JobStatusSucceeded
	old.FinishedAtUnix = now.Add(-40 * 24 * time.Hour).Unix()
	if err := st.Save(old, 2); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Get("job_oldterm"); ok {
		t.Fatal("terminal transition must enforce retention")
	}
}

// TestJobFinalAuditReconciliation 验证 P1-13/P1-16：启动对账为未补记的终态
// 任务持久化幂等补记审计（重复对账不重复记录）。
func TestJobFinalAuditReconciliation(t *testing.T) {
	exec := newJobTestExecutor()
	srv, _ := alertTestServer(t)
	srv.executor = exec
	job := BatchJob{ID: "job_rec_audit", Type: JobHardwareSnapshot, Group: "g", Status: JobStatusInterrupted,
		CreatedBy: "alice", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodeInterrupted}}}
	recomputeJobProgress(&job)
	if err := srv.jobManager.store.Create(&jobStoreDoc{Version: jobsDocVersion, Job: job, Auth: jobAuthMeta{Actor: "alice", AuthMethod: "cookie"}}); err != nil {
		t.Fatal(err)
	}
	srv.jobManager.reconcileFinalAudits()
	st := srv.readAuditStore()
	if st == nil {
		t.Fatal("audit store nil")
	}
	q := st.Query(AuditQueryFilter{Actor: "alice", Limit: 50})
	var found int
	for _, ev := range q.Events {
		if ev.Target == "job_rec_audit" && ev.Action == "job_final_hardware_snapshot" {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("expected exactly 1 reconciled audit event, got %d (%+v)", found, q.Events)
	}
	// 再次对账：持久化标记幂等，绝不重复。
	srv.jobManager.reconcileFinalAudits()
	q = st.Query(AuditQueryFilter{Actor: "alice", Limit: 50})
	found = 0
	for _, ev := range q.Events {
		if ev.Target == "job_rec_audit" {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("reconciliation not idempotent: %d events", found)
	}
}

// ---------------- P1-16：审计归因 ----------------

// TestJobAuthFailureAuditAttribution 验证 P1-16：授权失败终态审计保留发起
// 身份（actor/认证方式/凭据 ID），绝不为空元数据。
func TestJobAuthFailureAuditAttribution(t *testing.T) {
	exec := newJobTestExecutor()
	srv, _, _ := patScopeTestServer(t, exec)
	if err := srv.store.SaveNode(&NodeRecord{ID: "aa1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "aa"}}); err != nil {
		t.Fatal(err)
	}
	j := BatchJob{ID: "job_atauth", Type: JobHardwareSnapshot, Group: "aa", Status: JobStatusQueued,
		CreatedBy: "patuser", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "aa1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	meta := jobAuthMeta{Actor: "patuser", AuthMethod: "pat", CredentialID: "tok-gone", Restricted: true}
	if err := srv.jobManager.Submit(j, meta); err != nil {
		t.Fatal(err)
	}
	final := waitForJobTerminal(t, srv, "job_atauth")
	if final.Status != JobStatusFailed {
		t.Fatalf("expected failed (credential gone), got %s", final.Status)
	}
	st := srv.readAuditStore()
	q := st.Query(AuditQueryFilter{Q: "job_atauth", Limit: 10})
	var ev *AuditEvent
	for i := range q.Events {
		if q.Events[i].Action == "job_final_hardware_snapshot" {
			ev = &q.Events[i]
		}
	}
	if ev == nil {
		t.Fatal("missing final audit event")
	}
	if ev.Actor != "patuser" || ev.AuthMethod != "pat" || ev.CredentialID != "tok-gone" {
		t.Fatalf("audit attribution lost: %+v", *ev)
	}
}

// TestJobQueuedCancelAudit 验证 P1-16：排队取消同样走终态审计路径并保留
// 发起归因。
func TestJobQueuedCancelAudit(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv := jobTestServerWithNodes(t, exec,
		NodeRecord{ID: "qc1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "qc"}})
	mkJob := func(id string) BatchJob {
		j := BatchJob{ID: id, Type: JobHardwareSnapshot, Group: "qc", Status: JobStatusQueued,
			CreatedBy: "carol", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
			Results: []JobNodeResult{{NodeID: "qc1", Status: JobNodePending}}}
		recomputeJobProgress(&j)
		return j
	}
	// 占满活动槽位使 job_qc2 排队。
	deadline := time.Now().Add(5 * time.Second)
	for i := 0; i < jobsMaxActiveJobs; i++ {
		if err := srv.jobManager.Submit(mkJob("fill"+itoa(i)), jobAuthMeta{Actor: "admin"}); err != nil {
			t.Fatal(err)
		}
	}
	activeCount := func() int {
		srv.jobManager.mu.Lock()
		defer srv.jobManager.mu.Unlock()
		return srv.jobManager.active
	}
	for activeCount() < jobsMaxActiveJobs && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if err := srv.jobManager.Submit(mkJob("job_qc2"), jobAuthMeta{Actor: "carol", AuthMethod: "cookie"}); err != nil {
		t.Fatal(err)
	}
	// 等 job_qc2 入队。
	for {
		srv.jobManager.mu.Lock()
		queued := false
		for _, id := range srv.jobManager.queue {
			if id == "job_qc2" {
				queued = true
			}
		}
		srv.jobManager.mu.Unlock()
		if queued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job never queued")
		}
		time.Sleep(5 * time.Millisecond)
	}
	saved, err := srv.jobManager.Cancel("job_qc2")
	if err != nil {
		t.Fatal(err)
	}
	if saved.Status != JobStatusCancelled {
		t.Fatalf("bad cancel status: %s", saved.Status)
	}
	st := srv.readAuditStore()
	q := st.Query(AuditQueryFilter{Q: "job_qc2", Actor: "carol", Limit: 10})
	var found bool
	for _, ev := range q.Events {
		if ev.Action == "job_final_hardware_snapshot" {
			found = true
		}
	}
	if !found {
		t.Fatalf("queued cancel must produce final audit: %+v", q.Events)
	}
	close(exec.block)
}

// TestJobServiceMutationAmbiguousAudit 验证 P1-16：派发后断连/传输失败记为
// 歧义变更结果（绝非确定失败）。
func TestJobServiceMutationAmbiguousAudit(t *testing.T) {
	exec := newJobTestExecutor()
	exec.err["n-amb"] = errors.New("节点指令连接意外中断")
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n-amb", Status: graph.StatusOnline, Meta: NodeMeta{Group: "amb"}})
	j := BatchJob{ID: "job_amb", Type: JobServiceControl, Group: "amb", Status: JobStatusQueued,
		CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "n-amb", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie"}); err != nil {
		t.Fatal(err)
	}
	final := waitForJobTerminal(t, srv, "job_amb")
	if final.Results[0].ErrorCode != "mutation_outcome_unknown" {
		t.Fatalf("bad error code: %+v", final.Results[0])
	}
	st := srv.readAuditStore()
	q := st.Query(AuditQueryFilter{Q: "x.service", Limit: 10})
	var outcome string
	for _, ev := range q.Events {
		if ev.Action == "job_service_mutation" {
			outcome = ev.Detail["outcome"]
		}
	}
	if !strings.Contains(outcome, "ambiguous") {
		t.Fatalf("mutation outcome must be ambiguous: %q", outcome)
	}
}

// TestJobShutdownClassifiesRunningTargets 验证 P1-12：关停驱动的正在执行
// 节点记 interrupted（执行结果未知），绝非普通取消。
func TestJobShutdownClassifiesRunningTargets(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv := jobTestServerWithNodes(t, exec,
		NodeRecord{ID: "sh1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "shc"}})
	j := BatchJob{ID: "job_shc", Type: JobHardwareSnapshot, Group: "shc", Status: JobStatusQueued,
		CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "sh1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for exec.countAll.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if exec.countAll.Load() == 0 {
		t.Fatal("node never started")
	}
	srv.jobManager.Shutdown()
	job, ok := srv.jobManager.store.Get("job_shc")
	if !ok {
		t.Fatal("job lost after shutdown")
	}
	if job.Status != JobStatusInterrupted {
		t.Fatalf("shutdown job must be interrupted, got %s", job.Status)
	}
	if job.Results[0].Status != JobNodeInterrupted || job.Results[0].ErrorCode != "shutdown" {
		t.Fatalf("running target must be shutdown-interrupted: %+v", job.Results[0])
	}
}
