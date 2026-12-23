// jobs_r3_store_test.go — 任务存储/持久化回归（nodeMetaRev、锁键归一、幂等预留、保留清理、升级迁移、截断/CSV/修订竞态）。
// 自 jobs_r3_test.go 纯结构拆分，测试与断言未改动。

package master

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestStoreNodeMetaRevOnlineStateTransitions 验证 R11-P1-01（存储层）：
// UpdateHeartbeat 的 offline → online 恢复与 MarkOfflineIfExpired 的
// online → offline 过期都递增 nodeMetaRev；无实际状态转换时不递增。
func TestStoreNodeMetaRevOnlineStateTransitions(t *testing.T) {
	dir := t.TempDir()
	st, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.SaveNode(&NodeRecord{ID: "hb1", Status: graph.StatusOffline, Meta: NodeMeta{Group: "prod"}}); err != nil {
		t.Fatal(err)
	}
	_, rev0, ok := st.GetNodeWithRev("hb1")
	if !ok {
		t.Fatal("hb1 missing")
	}
	// offline → online 心跳恢复：递增。
	if err := st.UpdateHeartbeat("hb1", protocol.HeartbeatPayload{}); err != nil {
		t.Fatal(err)
	}
	_, rev1, _ := st.GetNodeWithRev("hb1")
	if rev1 != rev0+1 {
		t.Fatalf("heartbeat offline→online recovery must increment nodeMetaRev: %d -> %d", rev0, rev1)
	}
	// 已在线重复心跳：不递增。
	if err := st.UpdateHeartbeat("hb1", protocol.HeartbeatPayload{}); err != nil {
		t.Fatal(err)
	}
	_, rev2, _ := st.GetNodeWithRev("hb1")
	if rev2 != rev1 {
		t.Fatalf("repeated heartbeat on online node must not increment nodeMetaRev: %d -> %d", rev1, rev2)
	}
	// online → offline 过期：递增。
	if ids := st.MarkOfflineIfExpired(time.Now()); len(ids) != 1 || ids[0] != "hb1" {
		t.Fatalf("MarkOfflineIfExpired must expire hb1, got %v", ids)
	}
	_, rev3, _ := st.GetNodeWithRev("hb1")
	if rev3 != rev2+1 {
		t.Fatalf("MarkOfflineIfExpired transition must increment nodeMetaRev: %d -> %d", rev2, rev3)
	}
	// 已离线重复收割：不递增。
	st.MarkOfflineIfExpired(time.Now())
	_, rev4, _ := st.GetNodeWithRev("hb1")
	if rev4 != rev3 {
		t.Fatalf("repeated expiry on offline node must not increment nodeMetaRev: %d -> %d", rev3, rev4)
	}
}

// ---------------- P1-10：大小写/点号变体锁键归一 ----------------

// TestJobServiceLockCaseAndDotVariants 验证 P1-10：共享规范化契约使大小写与
// .service 后缀变体命中同一把锁（Windows SCM 大小写不敏感身份同样覆盖）。
func TestJobServiceLockCaseAndDotVariants(t *testing.T) {
	if jobsNormalizeUnit("Nginx.Service") != jobsNormalizeUnit("nginx") ||
		jobsNormalizeUnit("nginx.service") != jobsNormalizeUnit("NGINX") {
		t.Fatal("case/suffix variants must normalize identically")
	}
	if jobsNormalizeUnit("my.app") != jobsNormalizeUnit("MY.APP.Service") {
		t.Fatal("dotted name variants must normalize identically")
	}
	// P1-10（R4）：Windows SCM 大小写不敏感身份——"Acme.Service" 与
	// "Acme.Service.service" 必须命中同一把锁（Agent 侧共享同一规范化）。
	if jobsNormalizeUnit("Acme.Service") != jobsNormalizeUnit("Acme.Service.service") {
		t.Fatalf("scm identity variants diverge: %q vs %q", jobsNormalizeUnit("Acme.Service"), jobsNormalizeUnit("Acme.Service.service"))
	}
	if jobsNormalizeUnit("Acme.Service") != "acme" {
		t.Fatalf("expected acme, got %q", jobsNormalizeUnit("Acme.Service"))
	}
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "cv1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "cv"}})
	mkJob := func(id, unit string) BatchJob {
		j := BatchJob{ID: id, Type: JobServiceControl, Group: "cv", Status: JobStatusQueued,
			CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
			Params:  JobParams{Unit: unit, Operation: "restart"},
			Results: []JobNodeResult{{NodeID: "cv1", Status: JobNodePending}}}
		recomputeJobProgress(&j)
		return j
	}
	if err := srv.jobManager.Submit(mkJob("cv_a", "Nginx.Service"), jobAuthMeta{Actor: "admin"}); err != nil {
		t.Fatal(err)
	}
	waitForNodeStart(t, exec, 1)
	if err := srv.jobManager.Submit(mkJob("cv_b", "nginx"), jobAuthMeta{Actor: "admin"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if got := exec.countAll.Load(); got != 1 {
		t.Fatalf("case variants must serialize, concurrent executions: %d", got)
	}
	close(exec.block)
	waitForJobTerminal(t, srv, "cv_a")
	waitForJobTerminal(t, srv, "cv_b")
}

// ---------------- P1-11：预留持久化失败回滚 ----------------

// TestJobIdempotencyReservationRollbackOnPersistFailure 验证 P1-11：预留持久化
// 失败回滚内存占位（同键可立即重试），成功后磁盘映射携带 JobID。
func TestJobIdempotencyReservationRollbackOnPersistFailure(t *testing.T) {
	srv, ts, admin := jobHTTPTestServer(t, newJobTestExecutor())
	// 让 idempotency.json 不可写：jobs 目录替换为同名普通文件。
	jobsDir := filepath.Join(srv.cfg.DataDir, "jobs")
	if err := os.Rename(jobsDir, jobsDir+"_bak"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jobsDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// P0-01：Cookie 主体的幂等键绑定账号生成身份（acc:<AccountID>）。
	acctID, ok := srv.cfg.ConsoleAuth.userAccountID("admin")
	if !ok || acctID == "" {
		t.Fatal("admin account id missing")
	}
	idemKey := "acc:" + acctID + "|rb-1"
	resp, _ := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, admin, "Idempotency-Key", "rb-1")
	patRequireCode(t, resp.StatusCode, http.StatusServiceUnavailable)
	srv.jobsIdemMu.Lock()
	_, occupied := srv.jobsIdempotency[idemKey]
	srv.jobsIdemMu.Unlock()
	if occupied {
		t.Fatal("failed reservation must be rolled back from memory")
	}
	// 恢复目录后同键重试成功，磁盘映射携带 JobID。
	_ = os.Remove(jobsDir)
	if err := os.Rename(jobsDir+"_bak", jobsDir); err != nil {
		t.Fatal(err)
	}
	resp, raw := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, admin, "Idempotency-Key", "rb-1")
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var out struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	rawMap, err := os.ReadFile(srv.jobsIdemPath())
	if err != nil {
		t.Fatal(err)
	}
	var entries map[string]jobsIdempotencyEntry
	if err := json.Unmarshal(rawMap, &entries); err != nil {
		t.Fatal(err)
	}
	e, ok := entries[idemKey]
	if !ok || e.JobID != out.Job.ID {
		t.Fatalf("persisted reservation must carry job id: %+v", entries)
	}
}

// ---------------- P1-12：排队取消落盘失败不阻塞关停 + 取消分类 ----------------

// TestJobQueuedCancelPersistFailureShutdown 验证 P1-12：排队取消终态落盘失败
// 时 wg 名额照常归还，Shutdown 绝不无限等待。R4 强化：并发关停 + 运行中
// worker 正在 run.mu 下重登记落盘失败的终态迁移（run.mu → m.mu 路径与
// Shutdown 的 m.mu → run.mu 扫描交错），锁反转绝不死锁。R5 强化：被取消的
// job_qcsq 真正处于排队状态（活动槽位全部被阻塞执行器占满），取消返回的
// 是 cancelled 终态（落盘失败也返回已构造的终态快照）。R8-P2-03 强化：
// 取消落盘阻塞、Shutdown 进入 run.mu 扫描交错点均由通道钩子确定性观测，
// 绝无计时依赖。
func TestJobQueuedCancelPersistFailureShutdown(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	// 落盘失败门控：填充阶段保存成功（执行器阻塞占槽），随后翻转使取消/
	// 终态落盘全部失败。失败路径阻塞在 releaseSaves 上并在首次阻塞时发出
	// saveBlocked 信号（R8-P2-03：确定性交错观测点）。
	var failSaves atomic.Bool
	saveBlocked := make(chan struct{})
	releaseSaves := make(chan struct{})
	var signalOnce sync.Once
	var releaseOnce sync.Once
	releaseSavesOnce := func() { releaseOnce.Do(func() { close(releaseSaves) }) }
	var execBlockOnce sync.Once
	releaseExec := func() { execBlockOnce.Do(func() { close(exec.block) }) }
	srv := jobTestServerWithNodes(t, exec,
		NodeRecord{ID: "qcs1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "qcs"}})
	// R8-P2-03：幂等清理在门构造后、服务器构造之后注册（t.Cleanup LIFO：
	// srv.Close 之前先释放执行器门与持久化门），断言失败路径绝不挂在阻塞的
	// 持久化钩子上。
	t.Cleanup(releaseSavesOnce)
	t.Cleanup(releaseExec)
	srv.jobManager.store.saveErrFn = func(job BatchJob, rev int64) error {
		if failSaves.Load() {
			signalOnce.Do(func() { close(saveBlocked) })
			<-releaseSaves
			return errors.New("disk full")
		}
		return nil
	}
	mkJob := func(id string) BatchJob {
		j := BatchJob{ID: id, Type: JobHardwareSnapshot, Group: "qcs", Status: JobStatusQueued,
			CreatedBy: "carol", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
			Results: []JobNodeResult{{NodeID: "qcs1", Status: JobNodePending}}}
		recomputeJobProgress(&j)
		return j
	}
	// 占满全部活动槽位（执行器阻塞，绝不释放）。
	for i := 0; i < jobsMaxActiveJobs; i++ {
		if err := srv.jobManager.Submit(mkJob("fillcs"+itoa(i)), jobAuthMeta{Actor: "admin"}); err != nil {
			t.Fatal(err)
		}
	}
	waitForNodeStart(t, exec, jobsMaxActiveJobs)
	failSaves.Store(true)
	// job_qcsq 进入队列（活动槽位已满，绝不启动）。
	if err := srv.jobManager.Submit(mkJob("job_qcsq"), jobAuthMeta{Actor: "carol", AuthMethod: "cookie"}); err != nil {
		t.Fatal(err)
	}
	// 取消先行：其落盘失败路径阻塞在 saveErrFn（run.mu 持有中）。
	type cancelResult struct {
		job BatchJob
		err error
	}
	cancelDone := make(chan cancelResult, 1)
	go func() {
		job, err := srv.jobManager.Cancel("job_qcsq")
		cancelDone <- cancelResult{job: job, err: err}
	}()
	// 确定性等待：取消的终态落盘真实阻塞在持久化钩子上（排队取消已在
	// m.mu 内摘出运行表/队列）。
	select {
	case <-saveBlocked:
	case <-time.After(5 * time.Second):
		t.Fatal("cancel persist never blocked in storage hook")
	}
	// 并发：Shutdown 释放 m.mu 后逐个扫描 run.mu；取消路径与 worker 终态路径
	// 正在 run.mu 下做失败落盘并重登记（run.mu → m.mu）。旧锁序（Shutdown 持
	// m.mu 锁 run.mu）在此必然死锁。
	srv.jobManager.shutdownScan = make(chan struct{})
	shutdownDone := make(chan struct{})
	go func() {
		srv.jobManager.Shutdown()
		close(shutdownDone)
	}()
	// 确定性等待：Shutdown 已越过 m.mu 进入 run.mu 扫描交错点，且取消的
	// 持久化仍被阻塞（releaseSaves 未关闭）。
	select {
	case <-srv.jobManager.shutdownScan:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown never reached run.mu scan interleave while persist blocked")
	}
	// 放开执行器阻塞：worker 走到终态落盘（失败 → run.mu 下重登记）。
	releaseExec()
	// 放开被阻塞的持久化：全部失败并重登记。
	releaseSavesOnce()
	select {
	case <-shutdownDone:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown deadlocked with concurrent failed-save requeue")
	}
	select {
	case cr := <-cancelDone:
		// 排队取消：落盘失败也返回 cancelled 终态快照（P1-09：公开响应只
		// 返回已提交修订——排队取消无已提交终态，返回构造的终态快照）。
		if cr.job.Status != JobStatusCancelled {
			t.Fatalf("queued cancel must return cancelled terminal state, got %+v", cr.job)
		}
		// 落盘失败必须显式报告（绝不静默成功）。
		if cr.err == nil {
			t.Fatal("queued cancel with failed persist must report error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancel never returned")
	}
}

// TestJobCancelledTransportErrorClassifiedCancelled 验证 P1-12：节点上下文已
// 取消时，传输层普通断连错误归类 cancelled，绝不当作失败。
func TestJobCancelledTransportErrorClassifiedCancelled(t *testing.T) {
	exec := newJobTestExecutor()
	exec.err["n1"] = errors.New("节点指令连接意外中断")
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "ctc"}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	job := BatchJob{Type: JobHardwareSnapshot, TimeoutSec: 10}
	res := srv.runJobNode(ctx, job, JobNodeResult{NodeID: "n1"})
	if res.Status != JobNodeCancelled || res.ErrorCode != "cancelled" {
		t.Fatalf("cancelled node context must classify transport error as cancelled: %+v", res)
	}
}

// ---------------- P1-13：周期保留持续运行 + 审计 ID 去重 ----------------

// TestJobRetentionLoopRepeats 验证 P1-13：保留清理周期任务持续到关停，绝不
// 只在首个 tick 后退出。R4 强化：用受控时钟让任务在创建时未过期（Create 的
// 即时清理绝不删除），推进时钟后由周期定时器清理，并观测至少 2 次实际周期
// tick（retentionRuns 计数），杜绝「创建即淘汰」的假通过。
func TestJobRetentionLoopRepeats(t *testing.T) {
	srv := jobTestServerWithNodes(t, newJobTestExecutor())
	setRetentionInterval := func(d time.Duration) {
		srv.jobManager.mu.Lock()
		srv.jobManager.retentionInterval = d
		srv.jobManager.mu.Unlock()
		select {
		case srv.jobManager.retentionWake <- struct{}{}:
		default:
		}
	}
	setRetentionInterval(10 * time.Millisecond)
	var nowUnix atomic.Int64
	nowUnix.Store(time.Now().Add(-time.Hour).Unix())
	srv.jobManager.store.mu.Lock()
	srv.jobManager.store.nowFn = func() time.Time { return time.Unix(nowUnix.Load(), 0) }
	srv.jobManager.store.mu.Unlock()
	old := BatchJob{ID: "job_retloop", Type: JobPackageCheck, Group: "g", Status: JobStatusSucceeded,
		CreatedAtUnix: nowUnix.Load(), FinishedAtUnix: nowUnix.Load(),
		Concurrency: 1, TimeoutSec: 10}
	recomputeJobProgress(&old)
	// FinalAudited=true：审计对账完成的终态任务才参与保留清理（P1-13）。
	if err := srv.jobManager.store.Create(&jobStoreDoc{Version: jobsDocVersion, Job: old, Auth: jobAuthMeta{Actor: "admin"}, FinalAudited: true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := srv.jobManager.store.Get("job_retloop"); !ok {
		t.Fatal("job must survive creation-time retention (not yet expired)")
	}
	// 推进时钟 31 天（任务完成于创建时刻，即原现在前 1 小时）：任务过期，
	// 仅周期保留清理可删除。
	nowUnix.Store(time.Now().Add(31 * 24 * time.Hour).Unix())
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := srv.jobManager.store.Get("job_retloop"); !ok && srv.jobManager.retentionRuns.Load() >= 2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("periodic retention never ran two ticks (runs=%d)", srv.jobManager.retentionRuns.Load())
}

// TestJobStoreRetiredJobNotResurrectedByRecovery 验证 R7-P2-01：任务被保留
// 清理退役后，RetryPendingRecovery 绝不把已删除的文档复活到磁盘。
func TestJobStoreRetiredJobNotResurrectedByRecovery(t *testing.T) {
	dir := t.TempDir()
	st, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	running := BatchJob{ID: "job_resurrect", Type: JobHardwareSnapshot, Group: "g", Status: JobStatusRunning,
		CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodeRunning}}}
	recomputeJobProgress(&running)
	if err := st.Create(&jobStoreDoc{Version: jobsDocVersion, Job: running, Auth: jobAuthMeta{Actor: "admin"}}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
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
	st2.persistErrFn = nil
	// 模拟保留清理退役：内存文档与磁盘文件移除（pendingRecovery 仍在）。
	st2.mu.Lock()
	delete(st2.jobs, "job_resurrect")
	delete(st2.revs, "job_resurrect")
	st2.mu.Unlock()
	if err := os.Remove(filepath.Join(dir, "jobs", "job_job_resurrect.json")); err != nil {
		t.Fatal(err)
	}
	if n := st2.RetryPendingRecovery(); n != 1 {
		t.Fatalf("retired obligation must retire cleanly, retried %d", n)
	}
	if _, err := os.Stat(filepath.Join(dir, "jobs", "job_job_resurrect.json")); !os.IsNotExist(err) {
		t.Fatal("retired job must not be resurrected on disk")
	}
	if st2.PendingRecoveryCount() != 0 {
		t.Fatal("retired obligation must be removed")
	}
}

// TestJobStoreUpgradeMigrationMutationAudited 验证 P1-16（R8/R9）：v1 历史
// 文档升级时只升版本号，mutation_audited 保持持久化原值——e897098 排队取消
// 路径写入的 FinalAudited=true 且 MutationAudited=false 是真实未完成义务，
// 绝不盲目提升为已完成；v2 文档的 MutationAudited=false 同样保留。三类义务
// 全部进入 PendingMutationAudit 由周期对账重建一次（AuditStore 按确定性
// jsm_<job>_<node> ID 去重，已交付事件不重复）。
func TestJobStoreUpgradeMigrationMutationAudited(t *testing.T) {
	dir := t.TempDir()
	st, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	// v1 历史文档：FinalAudited=true、无 mutation_audited（e897098 排队取消
	// 落盘的真实未完成义务）→ 升级时保留为未完成义务，绝不静默提升。
	audited := BatchJob{ID: "job_legacy_a", Type: JobServiceControl, Group: "g", Status: JobStatusCancelled,
		CreatedAtUnix: time.Now().Unix(), FinishedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodeCancelled, ErrorCode: "not_dispatched"}}}
	recomputeJobProgress(&audited)
	if err := st.Create(&jobStoreDoc{Version: 1, Job: audited, Auth: jobAuthMeta{Actor: "admin"}, FinalAudited: true}); err != nil {
		t.Fatal(err)
	}
	// v1 历史文档：FinalAudited=false → 仍重建变更审计。
	pending := BatchJob{ID: "job_legacy_b", Type: JobServiceControl, Group: "g", Status: JobStatusSucceeded,
		CreatedAtUnix: time.Now().Unix(), FinishedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "y.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodeSucceeded}}}
	recomputeJobProgress(&pending)
	if err := st.Create(&jobStoreDoc{Version: 1, Job: pending, Auth: jobAuthMeta{Actor: "admin"}}); err != nil {
		t.Fatal(err)
	}
	// v2 当前文档：FinalAudited=true、MutationAudited=false（排队取消/审计未
	// 交付留下的真实未完成义务）→ 加载时绝不提升为已完成。
	current := BatchJob{ID: "job_v2_pending", Type: JobServiceControl, Group: "g", Status: JobStatusCancelled,
		CreatedAtUnix: time.Now().Unix(), FinishedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "z.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodeCancelled, ErrorCode: "not_dispatched"}}}
	recomputeJobProgress(&current)
	if err := st.Create(&jobStoreDoc{Version: jobsDocVersion, Job: current, Auth: jobAuthMeta{Actor: "admin"}, FinalAudited: true}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	// 重开触发升级迁移。
	st2, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	st2.mu.Lock()
	migrated := st2.jobs["job_legacy_a"].MutationAudited
	v1Version := st2.jobs["job_legacy_a"].Version
	v2Version := st2.jobs["job_v2_pending"].Version
	st2.mu.Unlock()
	if migrated {
		t.Fatal("v1 final-audited service obligation must be preserved across upgrade, not silently promoted")
	}
	if v1Version != jobsDocVersion || v2Version != jobsDocVersion {
		t.Fatalf("doc versions must migrate to v2: v1=%d v2=%d", v1Version, v2Version)
	}
	var pendingIDs []string
	for _, job := range st2.PendingMutationAudit() {
		pendingIDs = append(pendingIDs, job.ID)
	}
	sort.Strings(pendingIDs)
	if len(pendingIDs) != 3 || pendingIDs[0] != "job_legacy_a" || pendingIDs[1] != "job_legacy_b" || pendingIDs[2] != "job_v2_pending" {
		t.Fatalf("v1 outstanding obligations must be preserved for reconciliation: %v", pendingIDs)
	}
	// 对账收敛：重建变更审计（确定性 ID 去重）后完成标记落盘，义务出队。
	if err := st2.MarkMutationAudited("job_legacy_a"); err != nil {
		t.Fatal(err)
	}
	st2.mu.Lock()
	after := st2.jobs["job_legacy_a"].MutationAudited
	st2.mu.Unlock()
	if !after {
		t.Fatal("reconciled obligation must be marked complete")
	}
}

// TestJobMutationAuditSurvivesRestartWhenPending 验证 P1-16（R8）：当前版本
// （Version>=2）写入的终态服务任务带 FinalAudited=true、MutationAudited=false
// 时，重启后绝不丢失未完成变更审计义务——PendingMutationAudit 仍返回它，
// 周期对账把变更审计重建交付到重开的审计存储，并收敛完成标记。
func TestJobMutationAuditSurvivesRestartWhenPending(t *testing.T) {
	dir := t.TempDir()
	// 第一任实例：写入终态服务任务（FinalAudited=true、MutationAudited=false）。
	st, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	job := BatchJob{ID: "job_restart_pend", Type: JobServiceControl, Group: "g", Status: JobStatusCancelled,
		CreatedAtUnix: now, FinishedAtUnix: now, Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodeCancelled, ErrorCode: "not_dispatched", FinishedAtUnix: now}}}
	recomputeJobProgress(&job)
	if err := st.Create(&jobStoreDoc{Version: jobsDocVersion, Job: job, Auth: jobAuthMeta{Actor: "admin"}, FinalAudited: true}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	// 原始磁盘 JSON：version>=2、final_audited=true、mutation_audited 缺席。
	raw, err := os.ReadFile(filepath.Join(dir, "jobs", "job_job_restart_pend.json"))
	if err != nil {
		t.Fatal(err)
	}
	var onDisk jobStoreDoc
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatal(err)
	}
	if onDisk.Version < 2 || !onDisk.FinalAudited || onDisk.MutationAudited {
		t.Fatalf("on-disk doc must carry outstanding mutation obligation: %+v", onDisk)
	}
	if !strings.Contains(string(raw), `"final_audited": true`) || strings.Contains(string(raw), `"mutation_audited"`) {
		t.Fatalf("raw JSON must persist final_audited and omit mutation_audited: %s", raw)
	}
	// 第二任实例 A：全新 JobStore 重启（无自动对账）——PendingMutationAudit
	// 仍返回该任务（绝未被启动迁移吞掉），完成标记仍缺席。
	stR, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	pending := stR.PendingMutationAudit()
	var found bool
	for _, p := range pending {
		if p.ID == "job_restart_pend" {
			found = true
		}
	}
	_ = stR.Close()
	if !found {
		t.Fatalf("outstanding mutation obligation lost across restart: %+v", pending)
	}
	// 第二任实例 B：全新 Server + JobManager（同目录）重启，自动对账重建。
	store2, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	hub2 := NewHub(store2, log.New(io.Discard, "", 0))
	t.Cleanup(hub2.CloseAll)
	srv2 := NewServer(Config{DataDir: dir}, store2, hub2, log.New(io.Discard, "", 0))
	t.Cleanup(func() { _ = srv2.Close() })
	// 对账把变更审计重建交付到重开的审计存储（恰好一次）。
	srv2.jobManager.reconcileFinalAudits()
	st2 := srv2.readAuditStore()
	if st2 == nil {
		t.Fatal("audit store unavailable")
	}
	q := st2.Query(AuditQueryFilter{Q: "job_restart_pend", Limit: 10})
	var jsm int
	for _, ev := range q.Events {
		if ev.ID == "jsm_job_restart_pend_n1" {
			jsm++
		}
	}
	if jsm != 1 {
		t.Fatalf("mutation audit must be rebuilt exactly once across restart, got %d", jsm)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw2, err := os.ReadFile(filepath.Join(dir, "jobs", "job_job_restart_pend.json"))
		if err == nil {
			var doc2 jobStoreDoc
			if json.Unmarshal(raw2, &doc2) == nil && doc2.MutationAudited {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("mutation completion mark never converged after restart reconciliation")
}

// TestJobAuditLoadFailureNoFalseAck 验证 P1-16（R5）：审计历史无法安全加载
// （读取失败）时 Record 返回持久化错误，绝不产生虚假的已交付确认；事件保留
// 在内存中等待真实落盘。
func TestJobAuditLoadFailureNoFalseAck(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permissions")
	}
	dir := t.TempDir()
	auditPath := filepath.Join(dir, "audit_log.json")
	if err := os.WriteFile(auditPath, []byte(`[{"id":"old","category":"operations","status":"success"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(auditPath, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(auditPath, 0o600) })
	st, err := newAuditStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ev := AuditEvent{ID: "job_la_1", TimestampUnix: 100, Category: AuditCategoryOperations,
		Action: "job_final_x", Target: "job_la", Status: AuditStatusSuccess, Summary: "load-fail ack"}
	if err := st.Record(ev); err == nil {
		t.Fatal("record after audit load failure must return persistence error")
	}
	// 事件仍在内存（best-effort），但从未被标记为已持久化。
	st.mu.RLock()
	_, acked := st.persistedIDs[ev.ID]
	st.mu.RUnlock()
	if acked {
		t.Fatal("unpersisted event must not be acknowledged as durable")
	}
}

// ---------------- P1-14：输出上限含标记 + 操作专属确认 ----------------

// TestJobTruncateFitsLimitWithMarker 验证 P1-14：截断后的最终文本（含省略号）
// 严格不超过字节上限。
func TestJobTruncateFitsLimitWithMarker(t *testing.T) {
	out, cut := truncateJobText(strings.Repeat("x", jobsMaxNodeOutput+1000), jobsMaxNodeOutput)
	if !cut || len(out) > jobsMaxNodeOutput {
		t.Fatalf("truncated output must fit limit including marker: len=%d cut=%v", len(out), cut)
	}
	// 多字节同样满足。
	out, cut = truncateJobText(strings.Repeat("漢", jobsMaxNodeOutput/3+10), jobsMaxNodeOutput)
	if !cut || len(out) > jobsMaxNodeOutput {
		t.Fatalf("multibyte truncated output must fit limit: len=%d cut=%v", len(out), cut)
	}
}

// TestJobServiceConfirmStateMismatch 验证 P1-14：返回状态与操作语义不符不记
// 确认，且 outcome 分类一致传导到节点状态、审计状态与审计分类：
//   - start 返回 inactive：contradictory，节点 failed（视同失败），审计 failed；
//   - stop 返回 inactive：confirmed，节点 succeeded，审计 success；
//   - start 返回无法识别状态：unknown，节点 failed（结果未知），审计 failed。
//
// Section 7（R7）强化：每个操作使用与结果匹配的任务参数（绝不把 stop 结果
// 挂到 start 参数上审计），审计 Detail["operation"] 显式断言；missing/null/
// empty 服务观测与真实异步响应（activating）走端到端任务并断言任务摘要。
func TestJobServiceConfirmStateMismatch(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["start-bad"] = &protocol.CommandResponse{OK: true, Data: map[string]any{
		"service": map[string]any{"active_state": "inactive", "sub_state": "dead"},
	}}
	exec.resp["stop-ok"] = &protocol.CommandResponse{OK: true, Data: map[string]any{
		"service": map[string]any{"active_state": "inactive", "sub_state": "dead"},
	}}
	exec.resp["start-unknown"] = &protocol.CommandResponse{OK: true, Data: map[string]any{
		"service": map[string]any{"active_state": "quantum-foam", "sub_state": "flux"},
	}}
	srv := jobTestServerWithNodes(t, exec,
		NodeRecord{ID: "start-bad", Status: graph.StatusOnline, Meta: NodeMeta{Group: "scf"}},
		NodeRecord{ID: "stop-ok", Status: graph.StatusOnline, Meta: NodeMeta{Group: "scf"}},
		NodeRecord{ID: "start-unknown", Status: graph.StatusOnline, Meta: NodeMeta{Group: "scf"}})
	jobStart := BatchJob{ID: "job_csm_s", Type: JobServiceControl, TimeoutSec: 10, Params: JobParams{Unit: "x.service", Operation: "start"}}
	jobStop := BatchJob{ID: "job_csm_p", Type: JobServiceControl, TimeoutSec: 10, Params: JobParams{Unit: "x.service", Operation: "stop"}}
	resBad := srv.runJobNode(context.Background(), jobStart, JobNodeResult{NodeID: "start-bad"})
	if resBad.Data == nil || resBad.Data.Service == nil || resBad.Data.Service.Confirmed {
		t.Fatalf("start returning inactive must not confirm: %+v", resBad.Data)
	}
	if resBad.Data.Service.Outcome != "contradictory" || resBad.Status != JobNodeFailed || resBad.ErrorCode != "outcome_contradictory" {
		t.Fatalf("contradictory outcome must fail the node: %+v", resBad)
	}
	res := srv.runJobNode(context.Background(), jobStop, JobNodeResult{NodeID: "stop-ok"})
	if res.Data == nil || res.Data.Service == nil || !res.Data.Service.Confirmed || res.Data.Service.Outcome != "confirmed" || res.Status != JobNodeSucceeded {
		t.Fatalf("stop returning inactive must confirm and succeed: %+v %+v", res.Data, res.Status)
	}
	resUnknown := srv.runJobNode(context.Background(), jobStart, JobNodeResult{NodeID: "start-unknown"})
	if resUnknown.Data == nil || resUnknown.Data.Service == nil || resUnknown.Data.Service.Outcome != "unknown" || resUnknown.Status != JobNodeFailed || resUnknown.ErrorCode != "outcome_unknown" {
		t.Fatalf("unrecognized state must be unknown and fail the node: %+v %+v", resUnknown.Data, resUnknown.Status)
	}
	// 审计分类与状态：contradictory/unknown → failed；confirmed → success。
	// 操作与结果匹配审计（stop 结果用 stop 任务审计），Detail["operation"] 断言。
	auth := jobAuthMeta{Actor: "admin", AuthMethod: "cookie"}
	srv.jobManager.auditJobNodeMutation(auth, jobStart, resBad)
	srv.jobManager.auditJobNodeMutation(auth, jobStop, res)
	srv.jobManager.auditJobNodeMutation(auth, jobStart, resUnknown)
	st := srv.readAuditStore()
	q := st.Query(AuditQueryFilter{Q: "x.service", Limit: 50})
	byNode := map[string]AuditEvent{}
	for _, ev := range q.Events {
		if ev.Action == "job_service_mutation" {
			byNode[ev.NodeID] = ev
		}
	}
	if ev, ok := byNode["start-bad"]; !ok || ev.Status != AuditStatusFailed || !strings.Contains(ev.Detail["outcome"], "contradictory") || ev.Detail["operation"] != "start" {
		t.Fatalf("contradictory mutation audit must be failed with start operation: %+v", byNode["start-bad"])
	}
	if ev, ok := byNode["stop-ok"]; !ok || ev.Status != AuditStatusSuccess || ev.Detail["operation"] != "stop" {
		t.Fatalf("confirmed mutation audit must be success with stop operation: %+v", byNode["stop-ok"])
	}
	if ev, ok := byNode["start-unknown"]; !ok || ev.Status != AuditStatusFailed || !strings.Contains(ev.Detail["outcome"], "unknown") || ev.Detail["operation"] != "start" {
		t.Fatalf("unknown mutation audit must be failed with start operation: %+v", byNode["start-unknown"])
	}
	// 端到端：missing/null/empty 服务观测 → unknown 失败；真实异步响应
	// （activating，Agent --no-block 重启的实际返回形态）→ succeeded。
	exec2 := newJobTestExecutor()
	exec2.resp["e2e-missing"] = &protocol.CommandResponse{OK: true}
	exec2.resp["e2e-null"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"service": nil}}
	exec2.resp["e2e-empty"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"service": map[string]any{}}}
	exec2.resp["e2e-async"] = &protocol.CommandResponse{OK: true, Output: "已触发 e2e-async 重启，连接将在数秒内恢复",
		Data: map[string]any{"state": "activating"}}
	srv2 := jobTestServerWithNodes(t, exec2,
		NodeRecord{ID: "e2e-missing", Status: graph.StatusOnline, Meta: NodeMeta{Group: "e2e"}},
		NodeRecord{ID: "e2e-null", Status: graph.StatusOnline, Meta: NodeMeta{Group: "e2e"}},
		NodeRecord{ID: "e2e-empty", Status: graph.StatusOnline, Meta: NodeMeta{Group: "e2e"}},
		NodeRecord{ID: "e2e-async", Status: graph.StatusOnline, Meta: NodeMeta{Group: "e2e"}})
	job := BatchJob{ID: "job_csm_e2e", Type: JobServiceControl, Group: "e2e", Status: JobStatusQueued,
		CreatedAtUnix: time.Now().Unix(), Concurrency: 4, TimeoutSec: 10,
		Params: JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{
			{NodeID: "e2e-missing", Status: JobNodePending},
			{NodeID: "e2e-null", Status: JobNodePending},
			{NodeID: "e2e-empty", Status: JobNodePending},
			{NodeID: "e2e-async", Status: JobNodePending}}}
	recomputeJobProgress(&job)
	if err := srv2.jobManager.Submit(job, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv2, "admin")}); err != nil {
		t.Fatal(err)
	}
	final := waitForJobTerminal(t, srv2, "job_csm_e2e")
	if final.Status != JobStatusPartial {
		t.Fatalf("expected partial (async accepted, observations missing), got %s", final.Status)
	}
	byNodeResult := map[string]JobNodeResult{}
	for _, r := range final.Results {
		byNodeResult[r.NodeID] = r
	}
	for _, id := range []string{"e2e-missing", "e2e-null", "e2e-empty"} {
		r := byNodeResult[id]
		if r.Status != JobNodeFailed || r.ErrorCode != "outcome_unknown" {
			t.Fatalf("%s observation must be unknown failure: %+v", id, r)
		}
	}
	if r := byNodeResult["e2e-async"]; r.Status != JobNodeSucceeded || r.Data == nil || r.Data.Service == nil || r.Data.Service.Outcome != "async" || r.Data.Service.Confirmed {
		t.Fatalf("real async acceptance must succeed as async: %+v", byNodeResult["e2e-async"])
	}
	// 端到端变更审计：async_accepted 成功、unknown 失败，操作=restart。
	st2 := srv2.readAuditStore()
	q2 := st2.Query(AuditQueryFilter{Q: "x.service", Limit: 50})
	e2eByNode := map[string]AuditEvent{}
	for _, ev := range q2.Events {
		if ev.Action == "job_service_mutation" {
			e2eByNode[ev.NodeID] = ev
		}
	}
	if ev, ok := e2eByNode["e2e-async"]; !ok || ev.Status != AuditStatusSuccess || !strings.Contains(ev.Detail["outcome"], "async_accepted") || ev.Detail["operation"] != "restart" {
		t.Fatalf("async mutation audit must be success async_accepted: %+v", e2eByNode["e2e-async"])
	}
	for _, id := range []string{"e2e-missing", "e2e-null", "e2e-empty"} {
		ev, ok := e2eByNode[id]
		if !ok || ev.Status != AuditStatusFailed || !strings.Contains(ev.Detail["outcome"], "unknown") {
			t.Fatalf("%s mutation audit must be failed unknown: %+v", id, e2eByNode[id])
		}
	}
}

// ---------------- P1-15：CSV 包计数语义 ----------------

// TestJobCSVExportPackageCountSemantics 验证 P1-15：CSV 导出区分计数下界与
// 列表截断。
func TestJobCSVExportPackageCountSemantics(t *testing.T) {
	job := BatchJob{ID: "job_pkgcsv", Type: JobPackageCheck, Group: "g", Status: JobStatusSucceeded,
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodeSucceeded, Data: &JobNodeData{Package: &protocol.PackageUpdateCheck{
			Manager: "dnf", Supported: true, AvailableCount: 250, Truncated: true, ListTruncated: true,
		}}}}}
	raw, err := exportJobCSV(job)
	if err != nil {
		t.Fatal(err)
	}
	out := string(raw)
	if !strings.Contains(out, "至少可升级 250 个包") || !strings.Contains(out, "列表已截断") {
		t.Fatalf("csv package semantics missing: %s", out)
	}
}

// ---------------- R3-P1-03：running 落盘与取消的修订号竞态 ----------------

// TestJobRunningSaveCancelRace 验证 R3-P1-03：running 状态迁移的快照与修订号
// 原子捕获，与并发取消无竞态（go test -race 下运行），取消后任务终态一致。
func TestJobRunningSaveCancelRace(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv := jobTestServerWithNodes(t, exec,
		NodeRecord{ID: "r1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "rcr"}},
		NodeRecord{ID: "r2", Status: graph.StatusOnline, Meta: NodeMeta{Group: "rcr"}})
	var wg sync.WaitGroup
	for i := range 8 {
		id := fmt.Sprintf("race_%d", i)
		j := BatchJob{ID: id, Type: JobServiceControl, Group: "rcr", Status: JobStatusQueued,
			CreatedAtUnix: time.Now().Unix(), Concurrency: 2, TimeoutSec: 10,
			Params:  JobParams{Unit: "x.service", Operation: "restart"},
			Results: []JobNodeResult{{NodeID: "r1", Status: JobNodePending}, {NodeID: "r2", Status: JobNodePending}}}
		recomputeJobProgress(&j)
		if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin"}); err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(i%3) * time.Millisecond)
			_, _ = srv.jobManager.Cancel(id)
		}()
	}
	close(exec.block)
	wg.Wait()
	for i := range 8 {
		id := fmt.Sprintf("race_%d", i)
		waitForJobTerminal(t, srv, id)
	}
}
