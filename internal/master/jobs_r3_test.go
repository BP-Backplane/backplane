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

// TestJobPreUpgradeAccountIDMigration 验证 P0-01（R5/R6）：升级前存量账号没有
// AccountID——NewConsoleAuth 启动迁移必须分配稳定身份并落盘；历史任务文档
// （无 account_id）从磁盘独立加载：非管理员绝不按用户名回退取得归属
// （fail-closed），仅管理员监督适用；执行复核按同一契约 fail-closed；任务有
// AccountID 而账号记录缺失时同样 fail-closed。
func TestJobPreUpgradeAccountIDMigration(t *testing.T) {
	dir := t.TempDir()
	// 首次启动创建 admin + operator 账号。
	ca0, _, err := NewConsoleAuth(dir, "initial-password-123")
	if err != nil {
		t.Fatal(err)
	}
	if err := ca0.saveUser("ops4s3", roleOperator, "ops4s3-password-1", true); err != nil {
		t.Fatal(err)
	}
	// 升级前历史任务文档（无 account_id）独立持久化到磁盘。
	st0, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	legacyJob := BatchJob{ID: "job_legacy_r6", Type: JobHardwareSnapshot, Group: "prod", Status: JobStatusSucceeded,
		CreatedBy: "ops4s3", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodeSucceeded}}}
	recomputeJobProgress(&legacyJob)
	if err := st0.Create(&jobStoreDoc{Version: jobsDocVersion, Revision: 1, Job: legacyJob,
		Auth: jobAuthMeta{Actor: "ops4s3", AuthMethod: "cookie", Role: "operator"}}); err != nil {
		t.Fatal(err)
	}
	st0.Close()
	// 伪造升级前状态：抹掉全部 account_id（独立重读-改写-重开）。
	usersPath := filepath.Join(dir, "console-users.json")
	raw, err := os.ReadFile(usersPath)
	if err != nil {
		t.Fatal(err)
	}
	var accounts map[string]map[string]any
	if err := json.Unmarshal(raw, &accounts); err != nil {
		t.Fatal(err)
	}
	for _, acc := range accounts {
		delete(acc, "account_id")
	}
	rewritten, err := json.MarshalIndent(accounts, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(usersPath, rewritten, 0o600); err != nil {
		t.Fatal(err)
	}
	// 重开触发迁移：admin/operator 都获得稳定身份且立即落盘。
	ca, _, err := NewConsoleAuth(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"admin", "ops4s3"} {
		id, ok := ca.userAccountID(name)
		if !ok || !strings.HasPrefix(id, "acc_") {
			t.Fatalf("account %s missing migrated id: ok=%v id=%q", name, ok, id)
		}
	}
	rawAfter, err := os.ReadFile(usersPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawAfter), `"account_id"`) {
		t.Fatal("migrated account ids must be persisted")
	}
	// 从磁盘独立加载升级前任务文档（无 account_id）。
	st, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	auth, ok := st.GetAuth("job_legacy_r6")
	if !ok || auth.AccountID != "" || auth.AuthMethod != "cookie" {
		t.Fatalf("legacy job doc must load without account id: ok=%v %+v", ok, auth)
	}
	// 非管理员同名账号：账号连续性无法建立，fail-closed（绝不用户名回退）。
	opsUser := consoleUser{Username: "ops4s3", Role: roleOperator, AccountID: mustAccountID(t, ca, "ops4s3")}
	if got := jobsResolveAccess(auth, opsUser, nil); got != jobsAccessNone {
		t.Fatalf("legacy job without account id must fail closed for non-admin: %v", got)
	}
	// 管理员监督适用。
	adminUser := consoleUser{Username: "admin", Role: roleAdmin, AccountID: mustAccountID(t, ca, "admin")}
	if got := jobsResolveAccess(auth, adminUser, nil); got != jobsAccessAdmin {
		t.Fatalf("admin oversight must apply to legacy job: %v", got)
	}
	// 执行复核同一契约：历史 Cookie 任务缺账号生成身份 → fail-closed。
	srv := &Server{cfg: Config{ConsoleAuth: ca}}
	if _, err := srv.jobsRevalidateCredential(auth, JobHardwareSnapshot); err == nil {
		t.Fatal("legacy cookie job without account continuity must fail execution revalidation")
	}
	// 任务有 AccountID 而账号记录缺失（损坏）：fail-closed，绝不回退用户名。
	brokenAuth := jobAuthMeta{Actor: "ops4s3", AuthMethod: "cookie", AccountID: "acc_deadbeef"}
	brokenUser := consoleUser{Username: "ops4s3", Role: roleOperator}
	if got := jobsResolveAccess(brokenAuth, brokenUser, nil); got != jobsAccessNone {
		t.Fatalf("missing account record must fail closed: %v", got)
	}
}

func mustAccountID(t *testing.T, ca *ConsoleAuth, username string) string {
	t.Helper()
	id, ok := ca.userAccountID(username)
	if !ok || id == "" {
		t.Fatalf("account %s has no migrated id", username)
	}
	return id
}

// mustAccountIDOf 返回测试服务器控制台账号的稳定生成身份（Cookie 任务落盘
// 授权元数据用，P0-01）。无控制台认证的测试服务器（ConsoleAuth 为 nil）不做
// 执行复核，返回占位身份即可。
func mustAccountIDOf(t *testing.T, srv *Server, username string) string {
	t.Helper()
	if srv.cfg.ConsoleAuth == nil {
		return "acc_noauth"
	}
	return mustAccountID(t, srv.cfg.ConsoleAuth, username)
}

// gatedSessionExec 在 preparation 阶段的会话查找上设门：worker 阻塞在
// HasSession（admission 持久化之后、派发终界复核之前），供确定性注入授权变更。
type gatedSessionExec struct {
	CommandExecutor
	entered chan struct{}
	gate    chan struct{}
}

func (g *gatedSessionExec) HasSession(nodeID string) bool {
	g.entered <- struct{}{}
	<-g.gate
	return g.CommandExecutor.HasSession(nodeID)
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
	lockAcct := mustAccountIDOf(t, srv, "joblockop")
	mkJob := func(id string) BatchJob {
		j := BatchJob{ID: id, Type: JobServiceControl, Group: "prod", Status: JobStatusQueued,
			CreatedBy: "joblockop", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
			Params:  JobParams{Unit: "nginx.service", Operation: "restart"},
			Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}, {NodeID: "j2", Status: JobNodePending}}}
		recomputeJobProgress(&j)
		return j
	}
	if err := srv.jobManager.Submit(mkJob("lockwait_a"), jobAuthMeta{Actor: "joblockop", AuthMethod: "cookie", AccountID: lockAcct}); err != nil {
		t.Fatal(err)
	}
	waitForNodeStart(t, exec, 1)
	if err := srv.jobManager.Submit(mkJob("lockwait_b"), jobAuthMeta{Actor: "joblockop", AuthMethod: "cookie", AccountID: lockAcct}); err != nil {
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
// 持久化之后的准备阶段争用（会话查找门控）期间的授权变更在派发终界复核生效。
// 确定性同步：两个 worker 都阻塞在 admission 持久化完成后的 HasSession 查找
// 门上，此时降级创建者角色，再放行——终界复核必须看到已降级的角色。
func TestJobDispatchRevalidateDuringAdmissionPersistWait(t *testing.T) {
	exec := newJobTestExecutor()
	gate := &gatedSessionExec{CommandExecutor: exec, entered: make(chan struct{}, 2), gate: make(chan struct{})}
	srv, ts, admin := jobHTTPTestServer(t, gate)
	patCreateUser(t, ts, admin, "jobadmpersist", "operator", "job-adm-password-1")
	admitAcct := mustAccountIDOf(t, srv, "jobadmpersist")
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
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "jobadmpersist", AuthMethod: "cookie", AccountID: admitAcct}); err != nil {
		t.Fatal(err)
	}
	// 两个 worker 都进入 admission 持久化之后的准备阶段会话查找门。
	for i := 0; i < 2; i++ {
		select {
		case <-gate.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("workers never reached session-lookup gate")
		}
	}
	// admission 持久化已在终界复核之前完成（两节点 running）。
	mid, _ := srv.jobManager.store.Get("job_admwait")
	for _, r := range mid.Results {
		if r.Status != JobNodeRunning {
			t.Fatalf("admission must persist before dispatch boundary: %+v", mid.Results)
		}
	}
	// 准备争用窗口内（admission 之后、终界复核之前）降级角色。
	upResp, _ := patDoJSONBody(t, ts, http.MethodPut, "/api/v1/auth/users/jobadmpersist", `{"role":"viewer"}`, admin)
	patRequireCode(t, upResp.StatusCode, http.StatusOK)
	close(gate.gate)
	final := waitForJobTerminal(t, srv, "job_admwait")
	// 两个 worker 都必须在终界复核失败（含准备争用后恢复的 worker）。
	if len(final.Results) != 2 {
		t.Fatalf("expected 2 results, got %+v", final.Results)
	}
	for _, r := range final.Results {
		if r.Status != JobNodeFailed || r.ErrorCode != "credential_revoked" {
			t.Fatalf("admission/preparation-wait revalidation must fail dispatch: %+v", r)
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
	// R5-P2-03：failUntil 被异步落盘回调读取、被测试 goroutine 修改，必须原子。
	var failUntil atomic.Int64
	failUntil.Store(12)
	// saveRunLocked 每次落盘带 3 次内部重试：running(1-3)/admission(4-6)/
	// markNode(7-9)/final(10-12) 全部失败，admission 与 final 进入待恢复队列。
	srv.jobManager.store.saveErrFn = func(job BatchJob, rev int64) error {
		if atomic.AddInt64(&saves, 1) <= failUntil.Load() {
			return errors.New("disk full")
		}
		return nil
	}
	j := BatchJob{ID: "job_psr", Type: JobServiceControl, Group: "psr", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "psr1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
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
	failUntil.Store(atomic.LoadInt64(&saves) + 100000)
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
	failUntil.Store(atomic.LoadInt64(&saves))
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
// Shutdown 的 m.mu → run.mu 扫描交错），锁反转绝不死锁。R5 强化：被取消的
// job_qcsq 真正处于排队状态（活动槽位全部被阻塞执行器占满），取消返回的
// 是 cancelled 终态（落盘失败也返回已构造的终态快照）。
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
	// 取消先行（其落盘失败路径含 50ms 慢写）：确保 Cancel 在 Shutdown 排空
	// 队列前已摘出 job_qcsq，取消路径与 Shutdown 扫描真实交错。
	type cancelResult struct {
		job BatchJob
		err error
	}
	cancelDone := make(chan cancelResult, 1)
	go func() {
		job, err := srv.jobManager.Cancel("job_qcsq")
		cancelDone <- cancelResult{job: job, err: err}
	}()
	time.Sleep(100 * time.Millisecond)
	// 并发：Shutdown 释放 m.mu 后逐个扫描 run.mu；取消路径与 worker 终态路径
	// 正在 run.mu 下做失败落盘并重登记（run.mu → m.mu）。旧锁序（Shutdown 持
	// m.mu 锁 run.mu）在此必然死锁。
	shutdownDone := make(chan struct{})
	go func() {
		srv.jobManager.Shutdown()
		close(shutdownDone)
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
	case cr := <-cancelDone:
		// 排队取消：落盘失败也返回 cancelled 终态快照（P1-09：公开响应只
		// 返回已提交修订——排队取消无已提交终态，返回构造的终态快照）。
		if cr.job.Status != JobStatusCancelled {
			t.Fatalf("queued cancel must return cancelled terminal state, got %+v", cr.job)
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
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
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
// 队列，恢复重试成功后恰好记录一次（确定性 ID 去重）。R6 强化：n2 门控使
// 任务保持 running（终态审计绝不发生），n1 的变更审计内联重试全部失败进入
// 恢复队列——直接读审计文件证明是恢复队列（而非内联重试/终态审计写入）
// 交付了事件。
func TestJobMutationAuditPendingQueue(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"state": "active"}}
	gate := &mpqGateExec{jobTestExecutor: exec, n2: make(chan struct{})}
	srv := jobTestServerWithNodes(t, gate,
		NodeRecord{ID: "n1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "mpq"}},
		NodeRecord{ID: "n2", Status: graph.StatusOnline, Meta: NodeMeta{Group: "mpq"}})
	setRecoveryInterval(srv.jobManager, 20*time.Millisecond)
	st := srv.readAuditStore()
	var calls int64
	auditPath := filepath.Join(srv.cfg.DataDir, "audit_log.json")
	st.persistEventsFn = func(events []AuditEvent) error {
		// 前 3 次失败 = n1 变更审计的全部内联重试（jobsSaveRetries）。
		if atomic.AddInt64(&calls, 1) <= 3 {
			return errors.New("audit disk full")
		}
		// 成功后真实落盘：恢复队列重试与磁盘文件可直接验证。
		raw, err := json.MarshalIndent(events, "", "  ")
		if err != nil {
			return err
		}
		return writeFileAtomic(auditPath, raw)
	}
	j := BatchJob{ID: "job_mpq", Type: JobServiceControl, Group: "mpq", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 2, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodePending}, {NodeID: "n2", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
		t.Fatal(err)
	}
	// n1 完成且变更审计内联重试全部失败（进入恢复队列）；n2 门控阻塞（任务
	// 保持 running，终态审计绝不发生）。恢复队列重试成功后 n1 变更事件落盘。
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(auditPath)
		if err == nil {
			text := string(raw)
			if strings.Contains(text, "jsm_job_mpq_n1") && !strings.Contains(text, "jfa_") {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	raw, err := os.ReadFile(auditPath)
	if err != nil || !strings.Contains(string(raw), "jsm_job_mpq_n1") || strings.Contains(string(raw), "jfa_") {
		t.Fatalf("recovery queue must persist mutation audit before any final audit: err=%v raw=%s", err, string(raw))
	}
	// 放开 n2：任务终态，终态审计独立补记（恰好一次）；n2 变更审计内联成功。
	close(gate.n2)
	waitForJobTerminal(t, srv, "job_mpq")
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		raw, err = os.ReadFile(auditPath)
		if err == nil && strings.Contains(string(raw), "jfa_job_mpq") {
			var persisted []AuditEvent
			if json.Unmarshal(raw, &persisted) == nil {
				n1, n2, finals := 0, 0, 0
				for _, ev := range persisted {
					switch ev.ID {
					case "jsm_job_mpq_n1":
						n1++
					case "jsm_job_mpq_n2":
						n2++
					case "jfa_job_mpq":
						finals++
					}
				}
				if n1 == 1 && n2 == 1 && finals == 1 {
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("mutation/final audit never converged exactly once on disk")
}

// mpqGateExec 仅门控 n2 节点执行（n1 立即完成），供 TestJobMutationAuditPendingQueue
// 制造「n1 变更审计已入恢复队列、任务尚未终态」的确定性窗口。
type mpqGateExec struct {
	*jobTestExecutor
	n2 chan struct{}
}

func (g *mpqGateExec) ExecuteCommand(ctx context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	if nodeID == "n2" {
		select {
		case <-g.n2:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return g.jobTestExecutor.ExecuteCommand(ctx, nodeID, req)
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
	job := BatchJob{ID: "job_csm", Type: JobServiceControl, TimeoutSec: 10, Params: JobParams{Unit: "x.service", Operation: "start"}}
	resBad := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "start-bad"})
	if resBad.Data == nil || resBad.Data.Service == nil || resBad.Data.Service.Confirmed {
		t.Fatalf("start returning inactive must not confirm: %+v", resBad.Data)
	}
	if resBad.Data.Service.Outcome != "contradictory" || resBad.Status != JobNodeFailed || resBad.ErrorCode != "outcome_contradictory" {
		t.Fatalf("contradictory outcome must fail the node: %+v", resBad)
	}
	job.Params.Operation = "stop"
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "stop-ok"})
	if res.Data == nil || res.Data.Service == nil || !res.Data.Service.Confirmed || res.Data.Service.Outcome != "confirmed" || res.Status != JobNodeSucceeded {
		t.Fatalf("stop returning inactive must confirm and succeed: %+v %+v", res.Data, res.Status)
	}
	job.Params.Operation = "start"
	resUnknown := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "start-unknown"})
	if resUnknown.Data == nil || resUnknown.Data.Service == nil || resUnknown.Data.Service.Outcome != "unknown" || resUnknown.Status != JobNodeFailed || resUnknown.ErrorCode != "outcome_unknown" {
		t.Fatalf("unrecognized state must be unknown and fail the node: %+v %+v", resUnknown.Data, resUnknown.Status)
	}
	// 审计分类与状态：contradictory/unknown → failed；confirmed → success。
	auth := jobAuthMeta{Actor: "admin", AuthMethod: "cookie"}
	srv.jobManager.auditJobNodeMutation(auth, job, resBad)
	srv.jobManager.auditJobNodeMutation(auth, job, res)
	srv.jobManager.auditJobNodeMutation(auth, job, resUnknown)
	st := srv.readAuditStore()
	q := st.Query(AuditQueryFilter{Q: "x.service", Limit: 50})
	byNode := map[string]AuditEvent{}
	for _, ev := range q.Events {
		if ev.Action == "job_service_mutation" {
			byNode[ev.NodeID] = ev
		}
	}
	if ev, ok := byNode["start-bad"]; !ok || ev.Status != AuditStatusFailed || !strings.Contains(ev.Detail["outcome"], "contradictory") {
		t.Fatalf("contradictory mutation audit must be failed: %+v", byNode["start-bad"])
	}
	if ev, ok := byNode["stop-ok"]; !ok || ev.Status != AuditStatusSuccess {
		t.Fatalf("confirmed mutation audit must be success: %+v", byNode["stop-ok"])
	}
	if ev, ok := byNode["start-unknown"]; !ok || ev.Status != AuditStatusFailed || !strings.Contains(ev.Detail["outcome"], "unknown") {
		t.Fatalf("unknown mutation audit must be failed: %+v", byNode["start-unknown"])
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
