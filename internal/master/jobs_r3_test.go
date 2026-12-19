package master

// jobs_r3_test.go — Round-3 Audit S3 回归测试（P0-01/02/03、P1-09/10/11/12/13/14/15/16、R3-P1-03）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// setRecoveryInterval 在生命周期锁内设置恢复队列周期并立即唤醒恢复循环（测试注入）。
func setRecoveryInterval(m *JobManager, d time.Duration) {
	m.mu.Lock()
	m.recoveryInterval = d
	m.mu.Unlock()
	select {
	case m.recoveryWake <- struct{}{}:
	default:
	}
}

// ---------------- P0-01：受限管理员 PAT owner-only + 无限制令牌监督 ----------------

// TestJobOwnershipMatrixRestrictedAdmin 验证 P0-01：受限令牌（含 admin 角色）
// 一律 owner-only；Cookie 会话与无限制令牌保留管理员监督；viewer 仅本人任务。
func TestJobOwnershipMatrixRestrictedAdmin(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv, ts, admin := jobHTTPTestServer(t, exec)
	_ = srv
	policy := `{"permissions":["inspections.run","nodes.read","topology.read","metrics.read"],"groups":["prod"],"node_ids":["j1"]}`
	secretA := patCreateToken(t, ts, admin, `{"name":"ra","role":"admin","ttl_days":1,"policy":`+policy+`}`)
	secretB := patCreateToken(t, ts, admin, `{"name":"rb","role":"admin","ttl_days":1,"policy":`+policy+`}`)
	resp, raw := patDoJSONBody(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, nil, secretA)
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var created struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(raw), &created); err != nil {
		t.Fatal(err)
	}
	jobID := created.Job.ID
	waitForNodeStart(t, exec, 1)
	// 同创建者的另一受限 admin 凭据：不可见、不可取消。
	listResp, listRaw := patDoJSONBody(t, ts, http.MethodGet, "/api/v1/jobs", "", nil, secretB)
	patRequireCode(t, listResp.StatusCode, http.StatusOK)
	if strings.Contains(listRaw, jobID) {
		t.Fatalf("restricted admin PAT sees other credential's job: %s", listRaw)
	}
	patRequireCode(t, jobStatusBearer(t, ts, http.MethodGet, "/api/v1/jobs/"+jobID, "", secretB), http.StatusForbidden)
	patRequireCode(t, jobStatusBearer(t, ts, http.MethodPost, "/api/v1/jobs/"+jobID+"/cancel", "", secretB), http.StatusForbidden)
	// 本人凭据可见可取消。
	patRequireCode(t, jobStatusBearer(t, ts, http.MethodGet, "/api/v1/jobs/"+jobID, "", secretA), http.StatusOK)
	patRequireCode(t, jobStatusBearer(t, ts, http.MethodPost, "/api/v1/jobs/"+jobID+"/cancel", "", secretA), http.StatusAccepted)
	// 无限制 admin 令牌：监督可见他人（Cookie 创建）任务。
	resp, raw = patDoJSONBody(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, admin)
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	if err := json.Unmarshal([]byte(raw), &created); err != nil {
		t.Fatal(err)
	}
	cookieJobID := created.Job.ID
	secretFree := patCreateToken(t, ts, admin, `{"name":"rf","role":"admin","ttl_days":1}`)
	freeResp, freeRaw := patDoJSONBody(t, ts, http.MethodGet, "/api/v1/jobs", "", nil, secretFree)
	patRequireCode(t, freeResp.StatusCode, http.StatusOK)
	if !strings.Contains(freeRaw, cookieJobID) {
		t.Fatalf("unrestricted admin PAT must oversee cookie job: %s", freeRaw)
	}
	patRequireCode(t, jobStatusBearer(t, ts, http.MethodGet, "/api/v1/jobs/"+cookieJobID, "", secretFree), http.StatusOK)
	// viewer：列表可见自己的（无），他人任务全部 403。
	viewer := patCreateUser(t, ts, admin, "jobviewerr3", "viewer", "job-viewer-password-3")
	viewResp, viewRaw := patDoJSONBody(t, ts, http.MethodGet, "/api/v1/jobs", "", viewer)
	patRequireCode(t, viewResp.StatusCode, http.StatusOK)
	if strings.Contains(viewRaw, jobID) || strings.Contains(viewRaw, cookieJobID) {
		t.Fatalf("viewer sees others' jobs: %s", viewRaw)
	}
	patRequireCode(t, jobStatus(t, ts, http.MethodGet, "/api/v1/jobs/"+jobID, "", viewer), http.StatusForbidden)
	close(exec.block)
}

// TestJobCookieOwnershipAccountRecreation 验证 P0-01（R4）：账号删除后同名
// 重建绝不继承历史 Cookie 任务归属（列表/详情/取消全部拒绝），旧会话随账号
// 删除立即失效；归属绑定稳定账号生成身份（AccountID）而非用户名。
func TestJobCookieOwnershipAccountRecreation(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv, ts, admin := jobHTTPTestServer(t, exec)
	_ = srv
	alice := patCreateUser(t, ts, admin, "alice4s3", "operator", "alice-password-4s3")
	resp, raw := patDoJSONBody(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, alice)
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var created struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(raw), &created); err != nil {
		t.Fatal(err)
	}
	waitForNodeStart(t, exec, 1)
	// 删除账号（其会话随账号变更立即失效）。
	delResp, _ := patDoJSONBody(t, ts, http.MethodDelete, "/api/v1/auth/users/alice4s3", "", admin)
	patRequireCode(t, delResp.StatusCode, http.StatusNoContent)
	patRequireCode(t, jobStatus(t, ts, http.MethodGet, "/api/v1/jobs", "", alice), http.StatusUnauthorized)
	// 同名重建（不同人，新 AccountID）：历史任务全部不可见/不可取消。
	alice2 := patCreateUser(t, ts, admin, "alice4s3", "operator", "alice2-password-4s3")
	listResp, listRaw := patDoJSONBody(t, ts, http.MethodGet, "/api/v1/jobs", "", alice2)
	patRequireCode(t, listResp.StatusCode, http.StatusOK)
	if strings.Contains(listRaw, created.Job.ID) {
		t.Fatalf("recreated account inherits historical job: %s", listRaw)
	}
	patRequireCode(t, jobStatus(t, ts, http.MethodGet, "/api/v1/jobs/"+created.Job.ID, "", alice2), http.StatusForbidden)
	patRequireCode(t, jobStatus(t, ts, http.MethodPost, "/api/v1/jobs/"+created.Job.ID+"/cancel", "", alice2), http.StatusForbidden)
	close(exec.block)
}

// ---------------- P0-02：派发终界复核覆盖锁等待与持久化等待 ----------------

// TestJobDispatchRevalidateDuringServiceLockWait 验证 P0-02：等待服务单元锁
// 期间的授权变更（角色降级）在锁获取后的终界复核生效。
func TestJobDispatchRevalidateDuringServiceLockWait(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv, ts, admin := jobHTTPTestServer(t, exec)
	_ = srv
	patCreateUser(t, ts, admin, "joblockop", "operator", "job-lock-password-1")
	mkJob := func(id string) BatchJob {
		j := BatchJob{ID: id, Type: JobServiceControl, Group: "prod", Status: JobStatusQueued,
			CreatedBy: "joblockop", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
			Params:  JobParams{Unit: "nginx.service", Operation: "restart"},
			Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}, {NodeID: "j2", Status: JobNodePending}}}
		recomputeJobProgress(&j)
		return j
	}
	if err := srv.jobManager.Submit(mkJob("lockwait_a"), jobAuthMeta{Actor: "joblockop", AuthMethod: "cookie"}); err != nil {
		t.Fatal(err)
	}
	waitForNodeStart(t, exec, 1)
	if err := srv.jobManager.Submit(mkJob("lockwait_b"), jobAuthMeta{Actor: "joblockop", AuthMethod: "cookie"}); err != nil {
		t.Fatal(err)
	}
	// job_b 等待 j1 单元锁；锁等待期间降级创建者角色。
	time.Sleep(100 * time.Millisecond)
	upResp, _ := patDoJSONBody(t, ts, http.MethodPut, "/api/v1/auth/users/joblockop", `{"role":"viewer"}`, admin)
	patRequireCode(t, upResp.StatusCode, http.StatusOK)
	close(exec.block)
	waitForJobTerminal(t, srv, "lockwait_a")
	finalB := waitForJobTerminal(t, srv, "lockwait_b")
	for _, r := range finalB.Results {
		if r.Status != JobNodeFailed || r.ErrorCode != "credential_revoked" {
			t.Fatalf("lock-wait revalidation must fail dispatch: %+v", finalB.Results)
		}
	}
}

// TestJobDispatchRevalidateDuringAdmissionPersistWait 验证 P0-02：admission
// 持久化等待期间的授权变更同样在派发终界复核生效。R4 强化：多目标 + 并发 2，
// 一个 worker 在 run.mu 下的慢速 admission 持久化期间，另一个 worker 阻塞在
// snapshot/状态获取上；授权变更必须对其同样生效（终界复核覆盖快照锁争用）。
func TestJobDispatchRevalidateDuringAdmissionPersistWait(t *testing.T) {
	exec := newJobTestExecutor()
	srv, ts, admin := jobHTTPTestServer(t, exec)
	// admission 落盘（rev 3/4）注入 400ms 延迟，制造持久化等待窗口。
	var admStarted int64
	srv.jobManager.store.saveErrFn = func(job BatchJob, rev int64) error {
		if rev == 3 || rev == 4 {
			atomic.StoreInt64(&admStarted, 1)
			time.Sleep(400 * time.Millisecond)
		}
		return nil
	}
	patCreateUser(t, ts, admin, "jobadmpersist", "operator", "job-adm-password-1")
	// j2 置为在线：两节点都走到终界授权复核（离线节点会在复核前记 offline）。
	if n, ok := srv.store.GetNode("j2"); ok {
		n.Status = graph.StatusOnline
		if err := srv.store.SaveNode(n); err != nil {
			t.Fatal(err)
		}
	}
	j := BatchJob{ID: "job_admwait", Type: JobServiceControl, Group: "prod", Status: JobStatusQueued,
		CreatedBy: "jobadmpersist", CreatedAtUnix: time.Now().Unix(), Concurrency: 2, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}, {NodeID: "j2", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "jobadmpersist", AuthMethod: "cookie"}); err != nil {
		t.Fatal(err)
	}
	// 等待进入 admission 持久化（rev 3 落盘含 400ms 延迟，经原子标志观测，
	// 避免轮询 store.mu 被落盘期间的持锁睡眠阻塞）后降级角色。
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt64(&admStarted) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if atomic.LoadInt64(&admStarted) == 0 {
		t.Fatal("admission persist never started")
	}
	time.Sleep(200 * time.Millisecond)
	upResp, _ := patDoJSONBody(t, ts, http.MethodPut, "/api/v1/auth/users/jobadmpersist", `{"role":"viewer"}`, admin)
	patRequireCode(t, upResp.StatusCode, http.StatusOK)
	final := waitForJobTerminal(t, srv, "job_admwait")
	// 两个 worker 都必须在终界复核失败（含快照锁争用后恢复的 worker）。
	if len(final.Results) != 2 {
		t.Fatalf("expected 2 results, got %+v", final.Results)
	}
	for _, r := range final.Results {
		if r.Status != JobNodeFailed || r.ErrorCode != "credential_revoked" {
			t.Fatalf("admission/snapshot-wait revalidation must fail dispatch: %+v", r)
		}
	}
}

// ---------------- P0-03：重放/详情使用落盘授权元数据 + 当前作用域 ----------------

// TestJobReplayScopeChangeProjected 验证 P0-03：幂等重放与详情加载落盘授权
// 元数据并按当前（已变更的）令牌作用域过滤。
func TestJobReplayScopeChangeProjected(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv, ts, admin := jobHTTPTestServer(t, exec)
	_ = srv
	secret := patCreateToken(t, ts, admin, `{"name":"pscope","role":"operator","ttl_days":1,"policy":{"permissions":["inspections.run","nodes.read","topology.read","metrics.read"],"groups":["prod"],"node_ids":["j1","j2"]}}`)
	body := `{"type":"hardware_snapshot","group":"prod"}`
	resp, raw := patDoJSONBodyBearerHeader(t, ts, http.MethodPost, "/api/v1/jobs", body, secret, "Idempotency-Key", "scope-change")
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var created struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(raw), &created); err != nil {
		t.Fatal(err)
	}
	if created.Job.Progress.Total != 2 {
		t.Fatalf("expected 2 scoped targets, got %+v", created.Job.Progress)
	}
	waitForNodeStart(t, exec, 1)
	// 实时收窄令牌作用域：仅 j1。
	tokListRaw := func() string {
		_, raw := patDoJSONBody(t, ts, http.MethodGet, "/api/v1/auth/tokens", "", admin)
		return raw
	}()
	var tokenList struct {
		Tokens []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal([]byte(tokListRaw), &tokenList); err != nil {
		t.Fatal(err)
	}
	var tokenID string
	for _, tok := range tokenList.Tokens {
		if tok.Name == "pscope" {
			tokenID = tok.ID
		}
	}
	if tokenID == "" {
		t.Fatal("token not listed")
	}
	srv.cfg.ConsoleAuth.mu.Lock()
	for _, tok := range srv.cfg.ConsoleAuth.tokens {
		if tok.ID == tokenID {
			tok.Policy.NodeIDs = []string{"j1"}
			tok.Policy.Groups = nil
		}
	}
	srv.cfg.ConsoleAuth.mu.Unlock()
	// 重放：按当前作用域过滤（仅 j1）。
	replayResp, replayRaw := patDoJSONBodyBearerHeader(t, ts, http.MethodPost, "/api/v1/jobs", body, secret, "Idempotency-Key", "scope-change")
	patRequireCode(t, replayResp.StatusCode, http.StatusAccepted)
	var replayed struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(replayRaw), &replayed); err != nil {
		t.Fatal(err)
	}
	if replayed.Job.ID != created.Job.ID || replayed.Job.Progress.Total != 1 || strings.Contains(replayRaw, `"j2"`) {
		t.Fatalf("replay not projected with changed scope: %+v", replayed.Job)
	}
	// 详情同样过滤。
	detailResp, detailRaw := patDoJSONBody(t, ts, http.MethodGet, "/api/v1/jobs/"+created.Job.ID, "", nil, secret)
	patRequireCode(t, detailResp.StatusCode, http.StatusOK)
	if strings.Contains(detailRaw, `"j2"`) {
		t.Fatalf("detail not projected with changed scope: %s", detailRaw)
	}
	close(exec.block)
}

// ---------------- P1-09：待恢复迁移队列 + 准入恢复 + 审计延后 ----------------

// TestJobPendingSaveRecoveryReleasesAdmission 验证 P1-09：落盘失败的状态迁移
// 进入待恢复队列并重试；排空后恢复服务变更准入；终态审计延后到落盘成功
// 且仅记一次。R4 强化：重试耗尽（超过 jobsSaveRecoveryMaxAttempts）绝不丢弃
// 条目；成功恢复的终态任务从运行表摘除。
func TestJobPendingSaveRecoveryReleasesAdmission(t *testing.T) {
	exec := newJobTestExecutor()
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "psr1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "psr"}})
	// 恢复周期放长：先观测延后语义，再等待恢复排空。
	setRecoveryInterval(srv.jobManager, 2*time.Second)
	var saves int64
	failUntil := int64(12)
	// saveRunLocked 每次落盘带 3 次内部重试：running(1-3)/admission(4-6)/
	// markNode(7-9)/final(10-12) 全部失败，admission 与 final 进入待恢复队列。
	srv.jobManager.store.saveErrFn = func(job BatchJob, rev int64) error {
		if atomic.AddInt64(&saves, 1) <= failUntil {
			return errors.New("disk full")
		}
		return nil
	}
	j := BatchJob{ID: "job_psr", Type: JobServiceControl, Group: "psr", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "psr1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		srv.jobManager.mu.Lock()
		held := srv.jobManager.admissionHeld
		pending := len(srv.jobManager.pendingSaves)
		srv.jobManager.mu.Unlock()
		if held && pending > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("persist failure never registered pending saves / held admission")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// 恢复前无终态审计（恢复周期 2s，尚未触发）。
	st := srv.readAuditStore()
	if q := st.Query(AuditQueryFilter{Q: "job_psr", Limit: 50}); len(q.Events) != 0 {
		t.Fatalf("final audit must be deferred until save succeeds: %+v", q.Events)
	}
	// R4：重试耗尽绝不丢弃——压缩阈值并持续制造失败，观测条目在超过阈值后
	// 仍保留在待恢复队列中（attempts 越过阈值且条目仍在）。
	origMax := jobsSaveRecoveryMaxAttempts
	jobsSaveRecoveryMaxAttempts = 2
	t.Cleanup(func() { jobsSaveRecoveryMaxAttempts = origMax })
	setRecoveryInterval(srv.jobManager, 50*time.Millisecond)
	failUntil = atomic.LoadInt64(&saves) + 100000
	deadline = time.Now().Add(10 * time.Second)
	exhausted := false
	for time.Now().Before(deadline) {
		srv.jobManager.mu.Lock()
		for _, p := range srv.jobManager.pendingSaves {
			if p.attempts > jobsSaveRecoveryMaxAttempts {
				exhausted = true
			}
		}
		count := len(srv.jobManager.pendingSaves)
		srv.jobManager.mu.Unlock()
		if exhausted && count > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !exhausted {
		t.Fatal("pending saves must be retained past retry exhaustion")
	}
	// 恢复队列重试成功后：准入恢复、终态落盘、审计仅一次、运行表摘除。
	failUntil = atomic.LoadInt64(&saves)
	deadline = time.Now().Add(10 * time.Second)
	for {
		srv.jobManager.mu.Lock()
		held := srv.jobManager.admissionHeld
		pending := len(srv.jobManager.pendingSaves)
		_, inRuns := srv.jobManager.runs["job_psr"]
		srv.jobManager.mu.Unlock()
		if !held && pending == 0 && !inRuns {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("recovery never drained pending saves / released admission / cleaned runs")
		}
		time.Sleep(10 * time.Millisecond)
	}
	final := waitForJobTerminal(t, srv, "job_psr")
	if final.Status != JobStatusFailed {
		t.Fatalf("expected failed job after recovery, got %s", final.Status)
	}
	q := st.Query(AuditQueryFilter{Q: "job_psr", Limit: 50})
	var finals int
	for _, ev := range q.Events {
		if ev.Action == "job_final_service_control" {
			finals++
		}
	}
	if finals != 1 {
		t.Fatalf("expected exactly 1 deferred final audit, got %d", finals)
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
// Shutdown 的 m.mu → run.mu 扫描交错），锁反转绝不死锁。
func TestJobQueuedCancelPersistFailureShutdown(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv := jobTestServerWithNodes(t, exec,
		NodeRecord{ID: "qcs1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "qcs"}})
	// 落盘失败门控：填充阶段保存成功（执行器阻塞占槽），随后翻转使取消/
	// 终态落盘全部失败（50ms 慢路径放大 run.mu 持有窗口）。
	var failSaves atomic.Bool
	srv.jobManager.store.saveErrFn = func(job BatchJob, rev int64) error {
		if failSaves.Load() {
			time.Sleep(50 * time.Millisecond)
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
	for i := 0; i < jobsMaxActiveJobs-1; i++ {
		if err := srv.jobManager.Submit(mkJob("fillcs"+itoa(i)), jobAuthMeta{Actor: "admin"}); err != nil {
			t.Fatal(err)
		}
	}
	waitForNodeStart(t, exec, jobsMaxActiveJobs-1)
	// job_qcsq 占据最后一个活动槽位并启动执行（阻塞在 exec.block）。
	if err := srv.jobManager.Submit(mkJob("job_qcsq"), jobAuthMeta{Actor: "carol", AuthMethod: "cookie"}); err != nil {
		t.Fatal(err)
	}
	waitForNodeStart(t, exec, jobsMaxActiveJobs)
	failSaves.Store(true)
	// 并发：Shutdown 释放 m.mu 后逐个扫描 run.mu；取消路径与 worker 终态路径
	// 正在 run.mu 下做失败落盘并重登记（run.mu → m.mu）。旧锁序（Shutdown 持
	// m.mu 锁 run.mu）在此必然死锁。
	shutdownDone := make(chan struct{})
	go func() {
		srv.jobManager.Shutdown()
		close(shutdownDone)
	}()
	cancelDone := make(chan struct{})
	go func() {
		_, _ = srv.jobManager.Cancel("job_qcsq")
		close(cancelDone)
	}()
	// 放开执行器阻塞：worker 走到终态落盘（失败 → run.mu 下重登记）。
	time.Sleep(100 * time.Millisecond)
	close(exec.block)
	select {
	case <-shutdownDone:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown deadlocked with concurrent failed-save requeue")
	}
	select {
	case <-cancelDone:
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

// TestJobAuditRecordDedupByID 验证 P1-13/P1-16：携带相同 ID 的重复 Record
// 幂等（重试/重启对账绝不重复追加）。
func TestJobAuditRecordDedupByID(t *testing.T) {
	srv, _ := alertTestServer(t)
	st := srv.readAuditStore()
	ev := AuditEvent{ID: "job_dedup_1", TimestampUnix: 100, Category: AuditCategoryOperations,
		Action: "job_final_x", Target: "job_dedup", Status: AuditStatusSuccess, Summary: "dedup"}
	if err := st.Record(ev); err != nil {
		t.Fatal(err)
	}
	if err := st.Record(ev); err != nil {
		t.Fatal(err)
	}
	q := st.Query(AuditQueryFilter{Q: "dedup", Limit: 10})
	if q.Total != 1 {
		t.Fatalf("duplicate ID must be deduped, got %d events", q.Total)
	}
}

// ---------------- P1-16：变更审计分类 + 待恢复审计队列 ----------------

// TestJobMutationAuditOutcomeRejected 验证 P1-16：Agent 明确拒绝记 rejected，
// 绝非歧义/确定失败混淆。
func TestJobMutationAuditOutcomeRejected(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: false, Error: "unit not found"}
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "mar"}})
	j := BatchJob{ID: "job_mar", Type: JobServiceControl, Group: "mar", Status: JobStatusQueued,
		CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie"}); err != nil {
		t.Fatal(err)
	}
	waitForJobTerminal(t, srv, "job_mar")
	st := srv.readAuditStore()
	q := st.Query(AuditQueryFilter{Q: "x.service", Limit: 10})
	var outcome string
	for _, ev := range q.Events {
		if ev.Action == "job_service_mutation" {
			outcome = ev.Detail["outcome"]
		}
	}
	if !strings.Contains(outcome, "rejected") {
		t.Fatalf("agent rejection must be classified rejected, got %q", outcome)
	}
}

// TestJobMutationAuditPendingQueue 验证 P1-16：变更审计落盘失败进入待恢复
// 队列，恢复重试成功后恰好记录一次（确定性 ID 去重）。
func TestJobMutationAuditPendingQueue(t *testing.T) {
	exec := newJobTestExecutor()
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "mpq"}})
	setRecoveryInterval(srv.jobManager, 20*time.Millisecond)
	st := srv.readAuditStore()
	var calls int64
	auditPath := filepath.Join(srv.cfg.DataDir, "audit_log.json")
	st.persistEventsFn = func(events []AuditEvent) error {
		if atomic.AddInt64(&calls, 1) <= 3 {
			return errors.New("audit disk full")
		}
		// 成功后真实落盘：重启对账（重新打开 AuditStore）可验证持久性。
		raw, err := json.MarshalIndent(events, "", "  ")
		if err != nil {
			return err
		}
		return writeFileAtomic(auditPath, raw)
	}
	j := BatchJob{ID: "job_mpq", Type: JobServiceControl, Group: "mpq", Status: JobStatusQueued,
		CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie"}); err != nil {
		t.Fatal(err)
	}
	waitForJobTerminal(t, srv, "job_mpq")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		q := st.Query(AuditQueryFilter{Q: "job_mpq", Limit: 50})
		var mutations int
		for _, ev := range q.Events {
			if ev.Action == "job_service_mutation" {
				mutations++
			}
		}
		if mutations == 1 {
			// P1-16：用重新打开的 AuditStore 验证事件确实持久化（内存查询
			// 会掩盖未落盘的虚假确认）。
			if err := st.Close(); err != nil {
				t.Fatalf("close audit store: %v", err)
			}
			st2, err := newAuditStore(srv.cfg.DataDir)
			if err != nil {
				t.Fatalf("reopen audit store: %v", err)
			}
			defer st2.Close()
			q2 := st2.Query(AuditQueryFilter{Q: "job_mpq", Limit: 50})
			var persisted int
			for _, ev := range q2.Events {
				if ev.Action == "job_service_mutation" {
					persisted++
				}
			}
			if persisted != 1 {
				t.Fatalf("mutation audit not durable after recovery, persisted=%d", persisted)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("mutation audit never recovered into audit store exactly once")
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
// 确认（异步接受独立保留）。
func TestJobServiceConfirmStateMismatch(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["start-bad"] = &protocol.CommandResponse{OK: true, Data: map[string]any{
		"service": map[string]any{"active_state": "inactive", "sub_state": "dead"},
	}}
	exec.resp["stop-ok"] = &protocol.CommandResponse{OK: true, Data: map[string]any{
		"service": map[string]any{"active_state": "inactive", "sub_state": "dead"},
	}}
	srv := jobTestServerWithNodes(t, exec,
		NodeRecord{ID: "start-bad", Status: graph.StatusOnline, Meta: NodeMeta{Group: "scf"}},
		NodeRecord{ID: "stop-ok", Status: graph.StatusOnline, Meta: NodeMeta{Group: "scf"}})
	job := BatchJob{Type: JobServiceControl, TimeoutSec: 10, Params: JobParams{Unit: "x.service", Operation: "start"}}
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "start-bad"})
	if res.Data == nil || res.Data.Service == nil || res.Data.Service.Confirmed {
		t.Fatalf("start returning inactive must not confirm: %+v", res.Data)
	}
	job.Params.Operation = "stop"
	res = srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "stop-ok"})
	if res.Data == nil || res.Data.Service == nil || !res.Data.Service.Confirmed {
		t.Fatalf("stop returning inactive must confirm: %+v", res.Data)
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
