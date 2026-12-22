package master

// jobs_r3_test.go — Round-3 Audit S3 回归测试（P0-01/02/03、P1-09/10/11/12/13/14/15/16、R3-P1-03）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// userAccountID 返回用户的稳定账号生成身份（P0-01：任务派发前复核账号未被
// 删除重建用；旧记录无 ID 时返回空串，调用方按用户名回退）。仅测试使用：
// 生产路径经 userRoleAndAccountID 单临界区取一致快照。
func (a *ConsoleAuth) userAccountID(username string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	account, ok := a.accounts[username]
	if !ok {
		return "", false
	}
	return account.AccountID, true
}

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
	_ = st0.Close()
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
	defer func() { _ = st.Close() }()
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
// release 幂等（sync.Once）：t.Cleanup 保证断言失败路径也释放门，worker 绝不
// 因测试清理而无限阻塞（R7-P2-02）。
type gatedSessionExec struct {
	CommandExecutor
	entered chan struct{}
	gate    chan struct{}
	once    sync.Once
}

func (g *gatedSessionExec) release() { g.once.Do(func() { close(g.gate) }) }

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
	// R7-P2-02：gate.release 必须在 jobHTTPTestServer 之后注册——t.Cleanup
	// LIFO 执行，确保 Shutdown（srv.Close）join worker 前 gate 已释放。
	srv, ts, admin := jobHTTPTestServer(t, gate)
	t.Cleanup(gate.release)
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
	gate.release()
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

// ---------------- P0-02（R7）：陈旧分组成员 / 类型专属准备 / 原子凭据快照 ----------------

// TestJobDispatchNodeGroupChangeDuringSessionWait 验证 P0-02（A）：阻塞会话
// 查找期间节点离开目标分组（prod → dev），派发终界复核必须看到当前成员资格
// 并拒绝派发（陈旧 nodeRec 绝不放行）。
func TestJobDispatchNodeGroupChangeDuringSessionWait(t *testing.T) {
	exec := newJobTestExecutor()
	gate := &gatedSessionExec{CommandExecutor: exec, entered: make(chan struct{}, 1), gate: make(chan struct{})}
	// R7-P2-02：gate.release 在 jobHTTPTestServer 之后注册（LIFO：Shutdown
	// join worker 前 gate 已释放）。
	srv, _, _ := jobHTTPTestServer(t, gate)
	t.Cleanup(gate.release)
	j := BatchJob{ID: "job_grpmove", Type: JobServiceControl, Group: "prod", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached session-lookup gate")
	}
	// 会话查找阻塞期间把 j1 移出 prod 分组。
	n, ok := srv.store.GetNode("j1")
	if !ok {
		t.Fatal("j1 missing")
	}
	n.Meta.Group = "dev"
	if err := srv.store.SaveNode(n); err != nil {
		t.Fatal(err)
	}
	gate.release()
	final := waitForJobTerminal(t, srv, "job_grpmove")
	if len(final.Results) != 1 || final.Results[0].ErrorCode != "target_ineligible" {
		t.Fatalf("group move during session wait must fail dispatch: %+v", final.Results)
	}
}

// TestJobDispatchHardwareCredentialRevokedDuringPrep 验证 P0-02（B）：硬件快照
// 的阻塞会话查找期间 Cookie 凭据被降级，派发终界复核必须拒绝派发。
func TestJobDispatchHardwareCredentialRevokedDuringPrep(t *testing.T) {
	exec := newJobTestExecutor()
	gate := &gatedSessionExec{CommandExecutor: exec, entered: make(chan struct{}, 1), gate: make(chan struct{})}
	// R7-P2-02：gate.release 在 jobHTTPTestServer 之后注册（LIFO：Shutdown
	// join worker 前 gate 已释放）。
	srv, ts, admin := jobHTTPTestServer(t, gate)
	t.Cleanup(gate.release)
	patCreateUser(t, ts, admin, "jhwprep", "operator", "jhw-prep-password-1")
	acct := mustAccountIDOf(t, srv, "jhwprep")
	j := BatchJob{ID: "job_hwprep", Type: JobHardwareSnapshot, Group: "prod", Status: JobStatusQueued,
		CreatedBy: "jhwprep", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "jhwprep", AuthMethod: "cookie", AccountID: acct}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached session-lookup gate")
	}
	upResp, _ := patDoJSONBody(t, ts, http.MethodPut, "/api/v1/auth/users/jhwprep", `{"role":"viewer"}`, admin)
	patRequireCode(t, upResp.StatusCode, http.StatusOK)
	gate.release()
	final := waitForJobTerminal(t, srv, "job_hwprep")
	if len(final.Results) != 1 || final.Results[0].ErrorCode != "credential_revoked" {
		t.Fatalf("credential revocation during hardware prep must fail dispatch: %+v", final.Results)
	}
}

// gatedAICollectExec 门控第二次 HasSession（AI 采集准备期间的会话查找）；
// 第一次调用（派发终界准备）直接放行。release 幂等（R7-P2-02）。
type gatedAICollectExec struct {
	*jobTestExecutor
	entered chan struct{}
	gate    chan struct{}
	once    sync.Once
	calls   atomic.Int64
}

func (g *gatedAICollectExec) release() { g.once.Do(func() { close(g.gate) }) }

func (g *gatedAICollectExec) HasSession(nodeID string) bool {
	if g.calls.Add(1) == 2 {
		g.entered <- struct{}{}
		<-g.gate
	}
	return g.jobTestExecutor.HasSession(nodeID)
}

// TestJobDispatchAICredentialRevokedDuringCollectPrep 验证 P0-02（B）：AI 快照
// 的类型专属阻塞准备（采集锁后的会话查找）期间凭据被降级，Agent 执行器调用
// 前的完整终界复核必须拒绝派发。
func TestJobDispatchAICredentialRevokedDuringCollectPrep(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["j1"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{CollectedAtUnix: 1}}}
	gate := &gatedAICollectExec{jobTestExecutor: exec, entered: make(chan struct{}, 1), gate: make(chan struct{})}
	// R7-P2-02：gate.release 在 jobHTTPTestServer 之后注册（LIFO：Shutdown
	// join worker 前 gate 已释放）。
	srv, ts, admin := jobHTTPTestServer(t, gate)
	t.Cleanup(gate.release)
	patCreateUser(t, ts, admin, "jaiprep", "operator", "jai-prep-password-1")
	acct := mustAccountIDOf(t, srv, "jaiprep")
	j := BatchJob{ID: "job_aiprep", Type: JobAISnapshot, Group: "prod", Status: JobStatusQueued,
		CreatedBy: "jaiprep", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "jaiprep", AuthMethod: "cookie", AccountID: acct}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached AI collect-prep gate")
	}
	upResp, _ := patDoJSONBody(t, ts, http.MethodPut, "/api/v1/auth/users/jaiprep", `{"role":"viewer"}`, admin)
	patRequireCode(t, upResp.StatusCode, http.StatusOK)
	gate.release()
	final := waitForJobTerminal(t, srv, "job_aiprep")
	if len(final.Results) != 1 || final.Results[0].ErrorCode != "credential_revoked" {
		t.Fatalf("credential revocation during AI collect prep must fail dispatch: %+v", final.Results)
	}
}

// TestJobDispatchCookieRoleAccountAtomicSnapshot 验证 P0-02（C）：Cookie 复核
// 的角色与账号生成身份是单一临界区一致快照——降级与删除重建后绝不出
// 「旧角色 + 新账号」的混合快照。
func TestJobDispatchCookieRoleAccountAtomicSnapshot(t *testing.T) {
	srv, ts, admin := jobHTTPTestServer(t, newJobTestExecutor())
	patCreateUser(t, ts, admin, "atomicop", "operator", "atomic-password-1")
	role, acctID, ok := srv.cfg.ConsoleAuth.userRoleAndAccountID("atomicop")
	if !ok || role != roleOperator || acctID == "" {
		t.Fatalf("bad initial snapshot: role=%q acct=%q ok=%v", role, acctID, ok)
	}
	// 角色降级：角色与账号身份保持同一快照。
	upResp, _ := patDoJSONBody(t, ts, http.MethodPut, "/api/v1/auth/users/atomicop", `{"role":"viewer"}`, admin)
	patRequireCode(t, upResp.StatusCode, http.StatusOK)
	role, acctID2, _ := srv.cfg.ConsoleAuth.userRoleAndAccountID("atomicop")
	if role != roleViewer || acctID2 != acctID {
		t.Fatalf("downgrade snapshot inconsistent: role=%q acct=%q", role, acctID2)
	}
	// 删除重建同名账号（新 AccountID）：角色与新身份一致快照。
	delResp, _ := patDoJSONBody(t, ts, http.MethodDelete, "/api/v1/auth/users/atomicop", "", admin)
	patRequireCode(t, delResp.StatusCode, http.StatusNoContent)
	patCreateUser(t, ts, admin, "atomicop", "operator", "atomic-password-2")
	role, acctID3, _ := srv.cfg.ConsoleAuth.userRoleAndAccountID("atomicop")
	if role != roleOperator || acctID3 == "" || acctID3 == acctID {
		t.Fatalf("recreated snapshot inconsistent: role=%q acct=%q", role, acctID3)
	}
}

// ---------------- P0-02（R9）：一致终界授权决策（凭据复核窗口快照一致性） ----------------

// TestJobDispatchCoherentAuthSnapshotGroupChange 验证 P0-02（R9）：派发终界
// 一致授权决策把节点快照与凭据复核绑定到同一轮——节点快照预读（prod）之后、
// 凭据复核阻塞期间节点移出目标分组（prod → dev），终界复核必须用同轮最新
// 快照拒绝派发（target_ineligible），绝不放行混合快照。
func TestJobDispatchCoherentAuthSnapshotGroupChange(t *testing.T) {
	exec := newJobTestExecutor()
	srv, _, _ := jobHTTPTestServer(t, exec)
	gate := &jobsAuthGate{entered: make(chan struct{}, 1), gate: make(chan struct{})}
	srv.jobManager.authGateMain = gate
	// R7-P2-02：gate 释放注册在服务器构造之后（LIFO：Shutdown join worker 前 gate 已释放）。
	t.Cleanup(gate.release)
	j := BatchJob{ID: "job_coherent", Type: JobServiceControl, Group: "prod", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached coherent auth decision gate")
	}
	// 节点快照已预读（prod），凭据复核阻塞在门上：此时把 j1 移出 prod 分组。
	n, ok := srv.store.GetNode("j1")
	if !ok {
		t.Fatal("j1 missing")
	}
	n.Meta.Group = "dev"
	if err := srv.store.SaveNode(n); err != nil {
		t.Fatal(err)
	}
	gate.release()
	final := waitForJobTerminal(t, srv, "job_coherent")
	if len(final.Results) != 1 || final.Results[0].ErrorCode != "target_ineligible" {
		t.Fatalf("group change between final credential and target reads must fail dispatch: %+v", final.Results)
	}
}

// TestJobDispatchCoherentAuthSnapshotRoleDowngrade 验证 P0-02（R9）：凭据复核
// 阻塞窗口内创建者角色被降级，同轮凭据复核必须看到已降级的角色（拒绝派发，
// credential_revoked），绝不使用降级前的凭据证据。
func TestJobDispatchCoherentAuthSnapshotRoleDowngrade(t *testing.T) {
	exec := newJobTestExecutor()
	srv, ts, admin := jobHTTPTestServer(t, exec)
	patCreateUser(t, ts, admin, "coherentop", "operator", "coherent-password-1")
	gate := &jobsAuthGate{entered: make(chan struct{}, 1), gate: make(chan struct{})}
	srv.jobManager.authGateMain = gate
	t.Cleanup(gate.release)
	acct := mustAccountIDOf(t, srv, "coherentop")
	j := BatchJob{ID: "job_coherent_role", Type: JobServiceControl, Group: "prod", Status: JobStatusQueued,
		CreatedBy: "coherentop", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "coherentop", AuthMethod: "cookie", AccountID: acct}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached coherent auth decision gate")
	}
	upResp, _ := patDoJSONBody(t, ts, http.MethodPut, "/api/v1/auth/users/coherentop", `{"role":"viewer"}`, admin)
	patRequireCode(t, upResp.StatusCode, http.StatusOK)
	gate.release()
	final := waitForJobTerminal(t, srv, "job_coherent_role")
	if len(final.Results) != 1 || final.Results[0].ErrorCode != "credential_revoked" {
		t.Fatalf("role downgrade inside credential revalidation window must fail dispatch: %+v", final.Results)
	}
}

// TestJobDispatchCoherentAuthSnapshotAIRevalidate 验证 P0-02（R9，AI 采集
// 路径）：类型专属准备完成后的 revalidate 回调同样执行一致终界授权决策——
// 节点快照预读（prod）后、凭据复核阻塞期间节点移出目标分组，派发前必须拒绝。
func TestJobDispatchCoherentAuthSnapshotAIRevalidate(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["j1"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{CollectedAtUnix: 1}}}
	collect := &gatedAICollectExec{jobTestExecutor: exec, entered: make(chan struct{}, 1), gate: make(chan struct{})}
	srv, _, _ := jobHTTPTestServer(t, collect)
	t.Cleanup(collect.release)
	mainGate := &jobsAuthGate{entered: make(chan struct{}, 1), gate: make(chan struct{})}
	revalidateGate := &jobsAuthGate{entered: make(chan struct{}, 1), gate: make(chan struct{})}
	srv.jobManager.authGateMain = mainGate
	srv.jobManager.authGateRevalidate = revalidateGate
	t.Cleanup(mainGate.release)
	t.Cleanup(revalidateGate.release)
	j := BatchJob{ID: "job_coherent_ai", Type: JobAISnapshot, Group: "prod", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
		t.Fatal(err)
	}
	// 主派发终界决策：快照预读后阻塞在门上，不改分组直接放行（主决策通过）。
	select {
	case <-mainGate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached main coherent auth gate")
	}
	mainGate.release()
	// AI 采集准备（第二次会话查找）门控。
	select {
	case <-collect.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached AI collect-prep gate")
	}
	collect.release()
	// revalidate 回调：节点快照预读（prod）后阻塞；此时把 j1 移出 prod 分组。
	select {
	case <-revalidateGate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached revalidate coherent auth gate")
	}
	n, ok := srv.store.GetNode("j1")
	if !ok {
		t.Fatal("j1 missing")
	}
	n.Meta.Group = "dev"
	if err := srv.store.SaveNode(n); err != nil {
		t.Fatal(err)
	}
	revalidateGate.release()
	final := waitForJobTerminal(t, srv, "job_coherent_ai")
	if len(final.Results) != 1 || final.Results[0].Status != JobNodeFailed {
		t.Fatalf("group change during AI revalidate must fail dispatch: %+v", final.Results)
	}
	if final.Results[0].ErrorCode != "credential_revoked" {
		t.Fatalf("AI revalidate rejection must classify credential_revoked: %+v", final.Results[0])
	}
}

// ---------------- P0-02（R10）：单调修订线性化（凭据窗口/ABA/准入等锁） ----------------

// TestJobDispatchCoherentAuthCredentialChangeDuringSecondRead 验证 P0-02/R10：
// 凭据复核通过之后、第二次节点快照重读之前令牌被撤销——authRev 单调计数
// 检出授权状态变化，重跑完整决策后凭据复核看到已撤销令牌，拒绝派发
// （credential_revoked），绝不接受第一次凭据复核的旧证据。
func TestJobDispatchCoherentAuthCredentialChangeDuringSecondRead(t *testing.T) {
	exec := newJobTestExecutor()
	srv, ts, admin := jobHTTPTestServer(t, exec)
	patCreateUser(t, ts, admin, "crevop", "operator", "crev-password-1")
	secret := patCreateToken(t, ts, admin, `{"name":"crev2nd","role":"operator","ttl_days":1}`)
	_ = secret
	// 取令牌 ID（撤销用）。
	_, raw := patDoJSONBody(t, ts, http.MethodGet, "/api/v1/auth/tokens", "", admin)
	var tokenList struct {
		Tokens []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal([]byte(raw), &tokenList); err != nil {
		t.Fatal(err)
	}
	var credID string
	for _, tok := range tokenList.Tokens {
		if tok.Name == "crev2nd" {
			credID = tok.ID
		}
	}
	if credID == "" {
		t.Fatal("crev2nd token not found")
	}
	gate := &jobsAuthGate{
		entered: make(chan struct{}, 1), gate: make(chan struct{}),
		entered2: make(chan struct{}, 1), gate2: make(chan struct{}),
	}
	srv.jobManager.authGateMain = gate
	t.Cleanup(gate.release)
	j := BatchJob{ID: "job_cred2nd", Type: JobHardwareSnapshot, Group: "prod", Status: JobStatusQueued,
		CreatedBy: "crevop", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "crevop", AuthMethod: "pat", CredentialID: credID}); err != nil {
		t.Fatal(err)
	}
	// 第一道门：节点快照已预读，凭据复核尚未开始；放行后凭据复核通过
	// （令牌仍有效），worker 阻塞在第二次节点重读前的第二道门。
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached first coherent auth gate")
	}
	gate.gate <- struct{}{}
	select {
	case <-gate.entered2:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached second-read gate")
	}
	// 凭据复核与第二次节点重读之间撤销令牌：authRev 递增。
	delResp, _ := patDoJSONBody(t, ts, http.MethodDelete, "/api/v1/auth/tokens/"+credID, "", admin)
	patRequireCode(t, delResp.StatusCode, http.StatusNoContent)
	gate.release()
	final := waitForJobTerminal(t, srv, "job_cred2nd")
	if len(final.Results) != 1 || final.Results[0].ErrorCode != "credential_revoked" {
		t.Fatalf("credential revocation between credential check and second node read must fail dispatch: %+v", final.Results)
	}
}

// TestJobDispatchCoherentAuthNodeABARevCheck 验证 P0-02/R10：凭据复核阻塞窗口
// 内节点分组 ABA 转换（prod → dev → prod）——值相等但 nodeMetaRev 不相等，
// 一致决策必须重跑并以重读后的稳定快照重新评估（本例重跑后分组稳定为
// prod，派发成功）；若重跑期间分组再次变化则 fail closed。
func TestJobDispatchCoherentAuthNodeABARevCheck(t *testing.T) {
	exec := newJobTestExecutor()
	srv, _, _ := jobHTTPTestServer(t, exec)
	gate := &jobsAuthGate{entered: make(chan struct{}, 1), gate: make(chan struct{})}
	srv.jobManager.authGateMain = gate
	t.Cleanup(gate.release)
	j := BatchJob{ID: "job_aba", Type: JobHardwareSnapshot, Group: "prod", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached coherent auth decision gate")
	}
	// ABA：prod → dev → prod（两次 SaveNode，nodeMetaRev 递增两次）。
	n, ok := srv.store.GetNode("j1")
	if !ok {
		t.Fatal("j1 missing")
	}
	n.Meta.Group = "dev"
	if err := srv.store.SaveNode(n); err != nil {
		t.Fatal(err)
	}
	n.Meta.Group = "prod"
	if err := srv.store.SaveNode(n); err != nil {
		t.Fatal(err)
	}
	gate.release()
	final := waitForJobTerminal(t, srv, "job_aba")
	if len(final.Results) != 1 || final.Results[0].Status != JobNodeSucceeded {
		t.Fatalf("stable ABA re-evaluation must re-dispatch against the re-read snapshot: %+v", final.Results)
	}
	// R11-P2-03：重跑必须确实发生（值相等实现无法同时满足修订不等触发重跑）。
	if gate.attempts.Load() < 2 {
		t.Fatalf("ABA transition must re-run the coherent decision at least twice, got %d attempts", gate.attempts.Load())
	}
}

// TestJobDispatchCoherentAuthAdmissionWaitRecheck 验证 P0-02/R10：服务变更在
// m.mu 准入复核点阻塞期间节点被移出目标分组——等锁后修订复核检出不一致，
// 释放锁重跑一致授权决策并以最新快照拒绝派发（target_ineligible）。
func TestJobDispatchCoherentAuthAdmissionWaitRecheck(t *testing.T) {
	exec := newJobTestExecutor()
	srv, _, _ := jobHTTPTestServer(t, exec)
	srv.jobManager.admissionGate = make(chan struct{}, 1)
	srv.jobManager.admissionRelease = make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-srv.jobManager.admissionRelease:
		default:
			close(srv.jobManager.admissionRelease)
		}
	})
	j := BatchJob{ID: "job_admwait_r10", Type: JobServiceControl, Group: "prod", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
		t.Fatal(err)
	}
	// 确定性等待：worker 已越过一致授权决策，阻塞在准入复核点。
	select {
	case <-srv.jobManager.admissionGate:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached admission recheck gate")
	}
	// 等锁期间节点移出目标分组：nodeMetaRev 递增。
	n, ok := srv.store.GetNode("j1")
	if !ok {
		t.Fatal("j1 missing")
	}
	n.Meta.Group = "dev"
	if err := srv.store.SaveNode(n); err != nil {
		t.Fatal(err)
	}
	close(srv.jobManager.admissionRelease)
	final := waitForJobTerminal(t, srv, "job_admwait_r10")
	if len(final.Results) != 1 || final.Results[0].ErrorCode != "target_ineligible" {
		t.Fatalf("group change while waiting on admission lock must re-evaluate and reject: %+v", final.Results)
	}
}

// ---------------- P0-02（R11）：PAT 自然过期跨越派发阻塞窗口 ----------------

// patTokenIDByName 按名称返回 PAT 的 ID（自然过期注入用）。
func patTokenIDByName(t *testing.T, ts *httptestServerAlias, admin *http.Cookie, name string) string {
	t.Helper()
	_, raw := patDoJSONBody(t, ts, http.MethodGet, "/api/v1/auth/tokens", "", admin)
	var tokenList struct {
		Tokens []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal([]byte(raw), &tokenList); err != nil {
		t.Fatal(err)
	}
	for _, tok := range tokenList.Tokens {
		if tok.Name == name {
			return tok.ID
		}
	}
	t.Fatalf("token %s not listed", name)
	return ""
}

// setTokenExpiresAt 直接改写 PAT 的自然过期期限（不递增 authRev）：模拟派发
// 阻塞窗口内的自然过期（P0-02/R11）。修订线性化覆盖不到墙钟期限，最终授权
// 决策必须复核期限。
func setTokenExpiresAt(t *testing.T, ca *ConsoleAuth, tokenID string, expiresAt int64) {
	t.Helper()
	ca.mu.Lock()
	defer ca.mu.Unlock()
	for _, tok := range ca.tokens {
		if tok.ID == tokenID {
			tok.ExpiresAt = expiresAt
			return
		}
	}
	t.Fatalf("token %s not found in console auth", tokenID)
}

// waitUntilPastTokenExpiry 确定性等待墙钟严格越过给定过期期限（Unix 秒）：
// 秒级对齐时短 sleep 不保证跨越（P0-02/R11 测试）。
func waitUntilPastTokenExpiry(t *testing.T, expiresAt int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Unix() <= expiresAt {
		if time.Now().After(deadline) {
			t.Fatal("token expiry deadline never crossed")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestJobDispatchNaturalPATExpiryDuringSecondRead 验证 P0-02/R11：凭据复核
// 通过之后、第二次节点快照重读之前 PAT 自然过期（nodeMetaRev/authRev 均不
// 变化）——最终授权决策复核凭据期限并拒绝派发（credential_revoked），绝不
// 接受过期前的凭据快照。
func TestJobDispatchNaturalPATExpiryDuringSecondRead(t *testing.T) {
	exec := newJobTestExecutor()
	srv, ts, admin := jobHTTPTestServer(t, exec)
	patCreateUser(t, ts, admin, "patexp1", "operator", "pat-exp-password-1")
	patCreateToken(t, ts, admin, `{"name":"patexp2nd","role":"operator","ttl_days":1}`)
	credID := patTokenIDByName(t, ts, admin, "patexp2nd")
	gate := &jobsAuthGate{
		entered: make(chan struct{}, 1), gate: make(chan struct{}),
		entered2: make(chan struct{}, 1), gate2: make(chan struct{}),
	}
	srv.jobManager.authGateMain = gate
	t.Cleanup(gate.release)
	j := BatchJob{ID: "job_patexp_second", Type: JobHardwareSnapshot, Group: "prod", Status: JobStatusQueued,
		CreatedBy: "patexp1", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "patexp1", AuthMethod: "pat", CredentialID: credID}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached first coherent auth gate")
	}
	// 短期限（1s）：放行后凭据复核取有效快照，第二次读阻塞期间期限跨越。
	expiresAt := time.Now().Unix() + 1
	setTokenExpiresAt(t, srv.cfg.ConsoleAuth, credID, expiresAt)
	gate.gate <- struct{}{}
	select {
	case <-gate.entered2:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached second-read gate")
	}
	waitUntilPastTokenExpiry(t, expiresAt)
	gate.release()
	final := waitForJobTerminal(t, srv, "job_patexp_second")
	if len(final.Results) != 1 || final.Results[0].ErrorCode != "credential_revoked" {
		t.Fatalf("natural PAT expiry between credential check and second node read must fail dispatch: %+v", final.Results)
	}
}

// TestJobDispatchNaturalPATExpiryDuringAdmissionWait 验证 P0-02/R11：服务变更
// 等准入锁期间 PAT 自然过期（修订不变）——最终准入复核复核凭据期限并拒绝派发
// （credential_revoked）。
func TestJobDispatchNaturalPATExpiryDuringAdmissionWait(t *testing.T) {
	exec := newJobTestExecutor()
	srv, ts, admin := jobHTTPTestServer(t, exec)
	patCreateUser(t, ts, admin, "patexp2", "operator", "pat-exp-password-2")
	patCreateToken(t, ts, admin, `{"name":"patexp3adm","role":"operator","ttl_days":1}`)
	credID := patTokenIDByName(t, ts, admin, "patexp3adm")
	srv.jobManager.admissionGate = make(chan struct{}, 1)
	srv.jobManager.admissionRelease = make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-srv.jobManager.admissionRelease:
		default:
			close(srv.jobManager.admissionRelease)
		}
	})
	// 2s 期限在凭据快照获取前注入：worker 的一致决策与凭据复核立即完成，
	// 快照携带近未来期限，准入等待期间跨越。
	expiresAt := time.Now().Unix() + 2
	setTokenExpiresAt(t, srv.cfg.ConsoleAuth, credID, expiresAt)
	j := BatchJob{ID: "job_patexp_adm", Type: JobServiceControl, Group: "prod", Status: JobStatusQueued,
		CreatedBy: "patexp2", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "patexp2", AuthMethod: "pat", CredentialID: credID}); err != nil {
		t.Fatal(err)
	}
	// 确定性等待：worker 已越过一致授权决策，阻塞在准入复核点。
	select {
	case <-srv.jobManager.admissionGate:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached admission recheck gate")
	}
	// 等锁期间自然过期：修订不变，期限跨越后放行。
	waitUntilPastTokenExpiry(t, expiresAt)
	close(srv.jobManager.admissionRelease)
	final := waitForJobTerminal(t, srv, "job_patexp_adm")
	if len(final.Results) != 1 || final.Results[0].ErrorCode != "credential_revoked" {
		t.Fatalf("natural PAT expiry during admission wait must fail dispatch: %+v", final.Results)
	}
}

// TestJobDispatchNaturalPATExpiryAICallback 验证 P0-02/R11：AI 采集回调的
// revalidate 决策中凭据复核通过后 PAT 自然过期（修订不变）——回调复核凭据
// 期限并拒绝派发（credential_revoked）。
func TestJobDispatchNaturalPATExpiryAICallback(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["j1"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{CollectedAtUnix: 1}}}
	collect := &gatedAICollectExec{jobTestExecutor: exec, entered: make(chan struct{}, 1), gate: make(chan struct{})}
	srv, ts, admin := jobHTTPTestServer(t, collect)
	t.Cleanup(collect.release)
	patCreateUser(t, ts, admin, "patexp3", "operator", "pat-exp-password-3")
	patCreateToken(t, ts, admin, `{"name":"patexp4ai","role":"operator","ttl_days":1}`)
	credID := patTokenIDByName(t, ts, admin, "patexp4ai")
	mainGate := &jobsAuthGate{entered: make(chan struct{}, 1), gate: make(chan struct{})}
	revalidateGate := &jobsAuthGate{
		entered: make(chan struct{}, 1), gate: make(chan struct{}),
		entered2: make(chan struct{}, 1), gate2: make(chan struct{}),
	}
	srv.jobManager.authGateMain = mainGate
	srv.jobManager.authGateRevalidate = revalidateGate
	t.Cleanup(mainGate.release)
	t.Cleanup(revalidateGate.release)
	// 2s 期限：主决策凭据复核立即取有效快照；revalidate 回调的凭据复核同样
	// 取近未来期限快照，entered2 阻塞期间期限跨越。
	expiresAt := time.Now().Unix() + 2
	setTokenExpiresAt(t, srv.cfg.ConsoleAuth, credID, expiresAt)
	j := BatchJob{ID: "job_patexp_ai", Type: JobAISnapshot, Group: "prod", Status: JobStatusQueued,
		CreatedBy: "patexp3", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "patexp3", AuthMethod: "pat", CredentialID: credID}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-mainGate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached main coherent auth gate")
	}
	mainGate.release()
	select {
	case <-collect.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached AI collect-prep gate")
	}
	collect.release()
	select {
	case <-revalidateGate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached revalidate coherent auth gate")
	}
	revalidateGate.gate <- struct{}{}
	select {
	case <-revalidateGate.entered2:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached revalidate second-read gate")
	}
	waitUntilPastTokenExpiry(t, expiresAt)
	revalidateGate.release()
	final := waitForJobTerminal(t, srv, "job_patexp_ai")
	if len(final.Results) != 1 || final.Results[0].Status != JobNodeFailed || final.Results[0].ErrorCode != "credential_revoked" {
		t.Fatalf("natural PAT expiry during AI callback revalidation must fail dispatch: %+v", final.Results[0])
	}
}

// ---------------- R11-P1-01：在线状态转换纳入 nodeMetaRev + AI 回调在线复核 ----------------

// TestJobDispatchNodeOfflineExpiryRevCheck 验证 R11-P1-01：两次节点快照读取
// 之间心跳收割器把节点标离线（MarkOfflineIfExpired 递增 nodeMetaRev）——一致
// 决策检出修订变化并重跑，以离线快照拒绝派发（target_ineligible），绝不返回
// 第一次读取的陈旧在线记录。
func TestJobDispatchNodeOfflineExpiryRevCheck(t *testing.T) {
	exec := newJobTestExecutor()
	srv, _, _ := jobHTTPTestServer(t, exec)
	gate := &jobsAuthGate{
		entered: make(chan struct{}, 1), gate: make(chan struct{}),
		entered2: make(chan struct{}, 1), gate2: make(chan struct{}),
	}
	srv.jobManager.authGateMain = gate
	t.Cleanup(gate.release)
	j := BatchJob{ID: "job_offexp", Type: JobHardwareSnapshot, Group: "prod", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached first coherent auth gate")
	}
	gate.gate <- struct{}{}
	select {
	case <-gate.entered2:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached second-read gate")
	}
	// 两次节点读取之间收割 j1 为离线：nodeMetaRev 必须递增。
	_, revBefore, _ := srv.store.GetNodeWithRev("j1")
	ids := srv.store.MarkOfflineIfExpired(time.Now())
	_, revAfter, _ := srv.store.GetNodeWithRev("j1")
	if revAfter <= revBefore {
		t.Fatalf("MarkOfflineIfExpired must increment nodeMetaRev: before=%d after=%d", revBefore, revAfter)
	}
	found := false
	for _, id := range ids {
		if id == "j1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("j1 must be expired offline, got %v", ids)
	}
	gate.release()
	final := waitForJobTerminal(t, srv, "job_offexp")
	if len(final.Results) != 1 {
		t.Fatalf("offline transition between node reads must produce one result: %+v", final.Results)
	}
	// 陈旧在线记录绝不放行：重跑后的离线快照按离线路径拒绝（offline /
	// target_ineligible 均可）。
	r := final.Results[0]
	if r.ErrorCode != "offline" && r.ErrorCode != "target_ineligible" {
		t.Fatalf("offline transition between node reads must be re-evaluated and rejected: %+v", final.Results)
	}
}

// TestJobDispatchNodeHeartbeatRecoveryABARevCheck 验证 R11-P1-01：两次节点
// 读取之间节点 offline → online 心跳恢复（值回摆但 nodeMetaRev 递增）——一致
// 决策以修订检出 ABA 并重跑，以恢复后的稳定在线快照重新评估（本例派发成功）。
func TestJobDispatchNodeHeartbeatRecoveryABARevCheck(t *testing.T) {
	exec := newJobTestExecutor()
	srv, _, _ := jobHTTPTestServer(t, exec)
	gate := &jobsAuthGate{entered: make(chan struct{}, 1), gate: make(chan struct{})}
	srv.jobManager.authGateMain = gate
	t.Cleanup(gate.release)
	j := BatchJob{ID: "job_hbaba", Type: JobHardwareSnapshot, Group: "prod", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached coherent auth decision gate")
	}
	// ABA：收割离线 → 心跳恢复在线（两次状态转换，nodeMetaRev 递增两次）。
	if ids := srv.store.MarkOfflineIfExpired(time.Now()); len(ids) == 0 {
		t.Fatal("MarkOfflineIfExpired must expire online nodes")
	}
	if err := srv.store.UpdateHeartbeat("j1", protocol.HeartbeatPayload{}); err != nil {
		t.Fatal(err)
	}
	gate.release()
	final := waitForJobTerminal(t, srv, "job_hbaba")
	if len(final.Results) != 1 || final.Results[0].Status != JobNodeSucceeded {
		t.Fatalf("heartbeat ABA re-evaluation must re-dispatch against the re-read snapshot: %+v", final.Results)
	}
	if gate.attempts.Load() < 2 {
		t.Fatalf("heartbeat ABA must re-run the coherent decision at least twice, got %d attempts", gate.attempts.Load())
	}
}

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

// TestJobDispatchAICallbackRejectsOfflineNode 验证 R11-P1-01：AI 采集回调的
// revalidate 决策中节点被收割为离线（nodeMetaRev 递增）——重跑后以离线快照
// 拒绝派发（jobsRevalidateTarget 在线复核），绝不放行离线记录。
func TestJobDispatchAICallbackRejectsOfflineNode(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["j1"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{CollectedAtUnix: 1}}}
	collect := &gatedAICollectExec{jobTestExecutor: exec, entered: make(chan struct{}, 1), gate: make(chan struct{})}
	srv, _, _ := jobHTTPTestServer(t, collect)
	t.Cleanup(collect.release)
	mainGate := &jobsAuthGate{entered: make(chan struct{}, 1), gate: make(chan struct{})}
	revalidateGate := &jobsAuthGate{entered: make(chan struct{}, 1), gate: make(chan struct{})}
	srv.jobManager.authGateMain = mainGate
	srv.jobManager.authGateRevalidate = revalidateGate
	t.Cleanup(mainGate.release)
	t.Cleanup(revalidateGate.release)
	j := BatchJob{ID: "job_ai_offline", Type: JobAISnapshot, Group: "prod", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-mainGate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached main coherent auth gate")
	}
	mainGate.release()
	select {
	case <-collect.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached AI collect-prep gate")
	}
	collect.release()
	select {
	case <-revalidateGate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached revalidate coherent auth gate")
	}
	// revalidate 决策的节点快照预读后、凭据复核前收割 j1 为离线。
	if ids := srv.store.MarkOfflineIfExpired(time.Now()); len(ids) == 0 {
		t.Fatal("MarkOfflineIfExpired must expire online nodes")
	}
	revalidateGate.release()
	final := waitForJobTerminal(t, srv, "job_ai_offline")
	if len(final.Results) != 1 || final.Results[0].Status != JobNodeFailed || final.Results[0].ErrorCode != "credential_revoked" {
		t.Fatalf("AI callback must reject a node that went offline: %+v", final.Results[0])
	}
}

// ---------------- R8-P2-02（R10）：排队取消节点完成时间戳 + 重启审计重建 ----------------

// TestJobQueuedCancelNodeTimestampsSurviveRestart 验证 R8-P2-02：真实排队取消
// 路径（活动槽位占满、任务未启动即取消）为任务与每个节点结果赋同一真实
// 完成时间戳（无手工夹具注入），且跨重启（JobStore 重载 + 周期对账重建）
// 保留：变更审计事件时间戳等于落盘的节点完成时间戳，绝不回退到重建时刻。
func TestJobQueuedCancelNodeTimestampsSurviveRestart(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv, _, _ := jobHTTPTestServer(t, exec)
	dir := srv.cfg.DataDir
	acct := mustAccountIDOf(t, srv, "admin")
	mkJob := func(id, typ, unit string) BatchJob {
		j := BatchJob{ID: id, Type: typ, Group: "prod", Status: JobStatusQueued,
			CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
			Params:  JobParams{Unit: unit, Operation: "restart"},
			Results: []JobNodeResult{{NodeID: "j1", Status: JobNodePending}}}
		recomputeJobProgress(&j)
		return j
	}
	// 占满全部活动槽位（hardware_snapshot + 阻塞执行器，绝不释放），job_qc
	// 排队绝不启动。
	for i := 0; i < jobsMaxActiveJobs; i++ {
		if err := srv.jobManager.Submit(mkJob("fillqc"+itoa(i), JobHardwareSnapshot, ""), jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: acct}); err != nil {
			t.Fatal(err)
		}
	}
	waitForNodeStart(t, exec, jobsMaxActiveJobs)
	if err := srv.jobManager.Submit(mkJob("job_qc", JobServiceControl, "x.service"), jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: acct}); err != nil {
		t.Fatal(err)
	}
	cancelled, err := srv.jobManager.Cancel("job_qc")
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.Status != JobStatusCancelled {
		t.Fatalf("queued cancel must return cancelled, got %+v", cancelled)
	}
	if cancelled.FinishedAtUnix <= 0 || len(cancelled.Results) != 1 || cancelled.Results[0].FinishedAtUnix <= 0 {
		t.Fatalf("queued cancellation must stamp job and node completion timestamps: %+v", cancelled)
	}
	if cancelled.Results[0].FinishedAtUnix != cancelled.FinishedAtUnix {
		t.Fatalf("queued cancellation must share one timestamp across job and nodes: %+v", cancelled)
	}
	if cancelled.Results[0].ErrorCode != "not_dispatched" {
		t.Fatalf("queued cancellation must mark nodes not_dispatched: %+v", cancelled.Results[0])
	}
	cancelTS := cancelled.Results[0].FinishedAtUnix
	// 重启：释放执行器阻塞 → 关停第一任 → 同目录重开第二任并对账。
	close(exec.block)
	_ = srv.Close()
	time.Sleep(1200 * time.Millisecond) // 确保重建时刻与取消时刻可区分（秒粒度）
	store2, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	auth2, _, err := NewConsoleAuth(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	hub2 := NewHub(store2, log.New(io.Discard, "", 0))
	t.Cleanup(hub2.CloseAll)
	srv2 := NewServer(Config{DataDir: dir, ConsoleAuth: auth2}, store2, hub2, log.New(io.Discard, "", 0))
	t.Cleanup(func() { _ = srv2.Close() })
	// 落盘文档跨重启保留节点完成时间戳。
	reloaded, ok := srv2.jobManager.store.Get("job_qc")
	if !ok {
		t.Fatal("job_qc lost across restart")
	}
	if len(reloaded.Results) != 1 || reloaded.Results[0].FinishedAtUnix != cancelTS {
		t.Fatalf("node completion timestamp must survive restart: %+v", reloaded.Results)
	}
	srv2.jobManager.reconcileFinalAudits()
	st2 := srv2.readAuditStore()
	if st2 == nil {
		t.Fatal("audit store unavailable")
	}
	q := st2.Query(AuditQueryFilter{Q: "job_qc", Limit: 10})
	var jsm *AuditEvent
	for i := range q.Events {
		if q.Events[i].ID == "jsm_job_qc_j1" {
			ev := q.Events[i]
			jsm = &ev
		}
	}
	if jsm == nil {
		t.Fatal("mutation audit event never rebuilt after restart")
	}
	if jsm.TimestampUnix != cancelTS {
		t.Fatalf("rebuilt mutation audit must keep the queued-cancellation timestamp %d, got %d", cancelTS, jsm.TimestampUnix)
	}
	if jsm.TimestampUnix >= time.Now().Unix() {
		t.Fatalf("rebuilt audit timestamp must not fall back to reconstruction time: %+v", jsm)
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
	// 恢复前无终态审计（恢复周期 2s，尚未触发）；派发前失败的变更审计
	// （pre_dispatch_failed）随 worker 内联交付，不受终态落盘失败影响。
	st := srv.readAuditStore()
	preQ := st.Query(AuditQueryFilter{Q: "job_psr", Limit: 50})
	for _, ev := range preQ.Events {
		if ev.Action == "job_final_service_control" {
			t.Fatalf("final audit must be deferred until save succeeds: %+v", ev)
		}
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

// ---------------- R8-P1-01：取代性提交 + 保留退役后排空 manager 级待恢复迁移 ----------------

// TestJobPendingSaveRetiredBySupersededCommitAndRetention 验证 R8-P1-01：中间
// 状态落盘失败登记高修订待恢复迁移（挂起准入）→ 存储恢复 → 低修订取代性终态
// 提交 + 终态审计 → 保留清理退役文档 → 恢复周期命中 errJobNotFound 干净退役，
// pendingSaves 排空、admissionHeld 归还 false。
func TestJobPendingSaveRetiredBySupersededCommitAndRetention(t *testing.T) {
	exec := newJobTestExecutor()
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "ret1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "ret"}})
	m := srv.jobManager
	// 手动构造运行态（不入队，杜绝 dispatchLoop 干扰修订号）。
	job := BatchJob{ID: "job_retire", Type: JobHardwareSnapshot, Group: "ret", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Results: []JobNodeResult{{NodeID: "ret1", Status: JobNodePending}}}
	recomputeJobProgress(&job)
	auth := jobAuthMeta{Actor: "admin", AuthMethod: "cookie"}
	if err := m.store.Create(&jobStoreDoc{Version: jobsDocVersion, Revision: 1, Job: cloneBatchJob(job), Auth: auth}); err != nil {
		t.Fatal(err)
	}
	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	run := &jobRunState{job: cloneBatchJob(job), ctx: runCtx, cancel: runCancel, rev: 1, started: true, persisted: true}
	m.mu.Lock()
	m.runs[job.ID] = run
	m.mu.Unlock()
	// 中间状态落盘失败：rev 2/3/4 全部失败，pendingSaves 停在 rev4，准入挂起。
	m.store.saveErrFn = func(BatchJob, int64) error { return errors.New("disk full") }
	for i := 0; i < 3; i++ {
		m.mutateRun(run, auth, func(*BatchJob) {})
	}
	m.mu.Lock()
	held := m.admissionHeld
	pend := m.pendingSaves[job.ID]
	m.mu.Unlock()
	if !held || pend.rev != 4 {
		t.Fatalf("intermediate failures must hold admission and keep pending rev 4: held=%v pend=%+v", held, pend)
	}
	// 存储恢复：取代性终态提交（rev 2 > 存储 rev 1，且 <= pending rev 4）。
	m.store.saveErrFn = nil
	term := cloneBatchJob(run.job)
	term.Status = JobStatusSucceeded
	term.FinishedAtUnix = time.Now().Unix()
	recomputeJobProgress(&term)
	if err := m.saveRunLocked(term, 2, auth, ""); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	_, stillPending := m.pendingSaves[job.ID]
	m.mu.Unlock()
	if !stillPending {
		t.Fatal("pending rev above committed rev must survive superseding commit")
	}
	// 终态审计补记（提交 rev3）。
	if err := m.store.MarkFinalAudited(job.ID); err != nil {
		t.Fatal(err)
	}
	// 保留清理退役：时钟前推 40 天 → 终态已审计硬件任务被删除。
	m.store.mu.Lock()
	m.store.nowFn = func() time.Time { return time.Now().Add(40 * 24 * time.Hour) }
	m.store.mu.Unlock()
	m.store.EnforceRetention()
	if _, ok := m.store.Get(job.ID); ok {
		t.Fatal("retention must evict the final-audited hardware job")
	}
	// 恢复周期：pending rev4 的 Save 命中 errJobNotFound → 干净退役，准入恢复。
	m.recoverPending()
	m.mu.Lock()
	heldAfter := m.admissionHeld
	pendingCount := len(m.pendingSaves)
	m.mu.Unlock()
	if pendingCount != 0 || heldAfter {
		t.Fatalf("recovery must drain pending saves and release admission: pending=%d held=%v", pendingCount, heldAfter)
	}
}

// ---------------- R9-P1-01：分离恢复义务与取代性提交的准入一致性 ----------------

// TestJobRecoveryDetachedObligationHoldsAdmission 验证 R9-P1-01：recoverPending
// 分离（detach）的待恢复迁移在重试期间对准入决策可见。确定性复现 Round-9
// 交错：任务 A 落盘失败入队 → recoverPending 语义分离 A（A 进入分离在途，
// 存储队列排空）→ 任务 B 落盘失败登记（准入挂起）→ B 取代性提交退役 B 的
// 待恢复条目 → 准入绝不在 A 未解决时恢复 → A 重试失败重登记后准入保持挂起
// → 存储恢复后 A 排空，准入归还。恢复周期放长到 1h，杜绝 recoveryLoop 干扰。
func TestJobRecoveryDetachedObligationHoldsAdmission(t *testing.T) {
	exec := newJobTestExecutor()
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "r9a1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "r9a"}})
	m := srv.jobManager
	setRecoveryInterval(m, time.Hour)
	auth := jobAuthMeta{Actor: "admin", AuthMethod: "cookie"}
	mkRun := func(id string) *jobRunState {
		job := BatchJob{ID: id, Type: JobHardwareSnapshot, Group: "r9a", Status: JobStatusQueued,
			CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
			Results: []JobNodeResult{{NodeID: "r9a1", Status: JobNodePending}}}
		recomputeJobProgress(&job)
		if err := m.store.Create(&jobStoreDoc{Version: jobsDocVersion, Revision: 1, Job: cloneBatchJob(job), Auth: auth}); err != nil {
			t.Fatal(err)
		}
		runCtx, runCancel := context.WithCancel(context.Background())
		t.Cleanup(runCancel)
		run := &jobRunState{job: cloneBatchJob(job), ctx: runCtx, cancel: runCancel, rev: 1, started: true, persisted: true}
		m.mu.Lock()
		m.runs[id] = run
		m.mu.Unlock()
		return run
	}
	runA := mkRun("job_r9a")
	runB := mkRun("job_r9b")
	// A 的落盘按 aSucceed 控制最终成功；B 的落盘按 bFail 控制。
	var aSucceed atomic.Bool
	var bFail atomic.Bool
	bFail.Store(true)
	m.store.saveErrFn = func(job BatchJob, rev int64) error {
		if job.ID == "job_r9a" {
			if aSucceed.Load() {
				return nil
			}
			return errors.New("disk full")
		}
		if bFail.Load() {
			return errors.New("disk full")
		}
		return nil
	}
	// 任务 A 中间状态落盘失败：pendingSaves[A rev4]，准入挂起。
	for i := 0; i < 3; i++ {
		m.mutateRun(runA, auth, func(*BatchJob) {})
	}
	m.mu.Lock()
	held := m.admissionHeld
	pendRevA := m.pendingSaves["job_r9a"].rev
	m.mu.Unlock()
	if !held || pendRevA != 4 {
		t.Fatalf("A pending save must hold admission: held=%v rev=%d", held, pendRevA)
	}
	// recoverPending 的分离语义：A 移入分离在途表，存储队列排空。
	m.mu.Lock()
	detached := m.pendingSaves["job_r9a"]
	m.pendingSaves = make(map[string]jobPendingSave)
	m.recoveringSaves["job_r9a"] = detached
	m.mu.Unlock()
	// 任务 B 落盘失败登记（准入保持挂起），随后取代性提交退役 B 的待恢复条目。
	m.mutateRun(runB, auth, func(*BatchJob) {})
	m.mu.Lock()
	pendRevB := m.pendingSaves["job_r9b"].rev
	m.mu.Unlock()
	if pendRevB != 2 {
		t.Fatalf("B pending save must register rev 2, got %d", pendRevB)
	}
	bFail.Store(false)
	term := cloneBatchJob(runB.job)
	term.Status = JobStatusSucceeded
	term.FinishedAtUnix = time.Now().Unix()
	recomputeJobProgress(&term)
	if err := m.saveRunLocked(term, 2, auth, ""); err != nil {
		t.Fatal(err)
	}
	// R9-P1-01：pendingSaves 已排空（A 在分离在途），准入绝不在 A 未解决时恢复。
	m.mu.Lock()
	heldDuringRecovery := m.admissionHeld
	recCount := len(m.recoveringSaves)
	m.mu.Unlock()
	if !heldDuringRecovery || recCount != 1 {
		t.Fatalf("admission must stay held while detached recovery in flight: held=%v recovering=%d", heldDuringRecovery, recCount)
	}
	// A 重试失败重登记（recoverPending 的失败重登记语义）：准入保持挂起。
	m.mu.Lock()
	delete(m.recoveringSaves, "job_r9a")
	m.requeuePendingSave("job_r9a", detached)
	if len(m.pendingSaves) > 0 {
		m.admissionHeld = true
	}
	heldAfter := m.admissionHeld
	pendRevAfter := m.pendingSaves["job_r9a"].rev
	recAfter := len(m.recoveringSaves)
	m.mu.Unlock()
	if !heldAfter || pendRevAfter != 4 || recAfter != 0 {
		t.Fatalf("requeued obligation must keep admission held: held=%v rev=%d recovering=%d", heldAfter, pendRevAfter, recAfter)
	}
	// 存储恢复：真实 recoverPending 排空 A，准入归还。
	aSucceed.Store(true)
	m.recoverPending()
	m.mu.Lock()
	heldFinal := m.admissionHeld
	pendFinal := len(m.pendingSaves)
	m.mu.Unlock()
	if heldFinal || pendFinal != 0 {
		t.Fatalf("drained recovery must release admission: held=%v pending=%d", heldFinal, pendFinal)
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

// TestJobMutationAuditUndeliveredNoCompletionMark 验证 P1-16（A，R7）：节点
// 变更审计未持久化交付（内联重试全部失败进入恢复队列）时，任务文档绝不标记
// MutationAudited；恢复队列交付后由周期对账收敛完成标记（崩溃-恢复序列）。
func TestJobMutationAuditUndeliveredNoCompletionMark(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"state": "active"}}
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "mad"}})
	setRecoveryInterval(srv.jobManager, 20*time.Millisecond)
	st := srv.readAuditStore()
	var failAudit atomic.Bool
	failAudit.Store(true)
	auditPath := filepath.Join(srv.cfg.DataDir, "audit_log.json")
	st.persistEventsFn = func(events []AuditEvent) error {
		if failAudit.Load() {
			return errors.New("audit disk full")
		}
		// 成功后真实落盘：磁盘文件可直接验证恢复队列交付。
		raw, err := json.MarshalIndent(events, "", "  ")
		if err != nil {
			return err
		}
		return writeFileAtomic(auditPath, raw)
	}
	j := BatchJob{ID: "job_mad", Type: JobServiceControl, Group: "mad", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
		t.Fatal(err)
	}
	waitForJobTerminal(t, srv, "job_mad")
	jobPath := filepath.Join(srv.cfg.DataDir, "jobs", "job_job_mad.json")
	readDoc := func() jobStoreDoc {
		raw, err := os.ReadFile(jobPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc jobStoreDoc
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	// 崩溃序列：终态文档已提交，但变更审计从未交付——完成标记必须缺席，
	// 审计文件绝不落盘（Record 失败时事件仅存内存）。
	doc := readDoc()
	if doc.MutationAudited {
		t.Fatalf("undelivered mutation audit must not mark completion: %+v", doc)
	}
	if raw, err := os.ReadFile(auditPath); err == nil && (strings.Contains(string(raw), "jsm_job_mad_n1") || strings.Contains(string(raw), "jfa_job_mad")) {
		t.Fatalf("no audit event may be durable while audit store fails: %s", raw)
	}
	// 审计存储恢复：恢复队列交付 jsm，周期对账收敛完成标记。
	failAudit.Store(false)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if readDoc().MutationAudited {
			raw, err := os.ReadFile(auditPath)
			if err != nil {
				t.Fatal(err)
			}
			var persisted []AuditEvent
			if json.Unmarshal(raw, &persisted) == nil {
				var jsm, jfa int
				for _, ev := range persisted {
					switch ev.ID {
					case "jsm_job_mad_n1":
						jsm++
					case "jfa_job_mad":
						jfa++
					}
				}
				if jsm == 1 && jfa == 1 {
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("mutation audit completion never converged after audit store recovery")
}

// TestJobServiceControlPreDispatchOfflineAudited 验证 P1-16（B，R7）：派发前
// 结束的离线节点同样计入变更审计（pre_dispatch_failed），完成标记正常收敛。
func TestJobServiceControlPreDispatchOfflineAudited(t *testing.T) {
	exec := newJobTestExecutor()
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "off1", Status: graph.StatusOffline, Meta: NodeMeta{Group: "pdo"}})
	j := BatchJob{ID: "job_pdo", Type: JobServiceControl, Group: "pdo", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "off1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
		t.Fatal(err)
	}
	final := waitForJobTerminal(t, srv, "job_pdo")
	if final.Results[0].Status != JobNodeOffline || final.Results[0].ErrorCode != "offline" {
		t.Fatalf("offline node must be recorded offline: %+v", final.Results[0])
	}
	st := srv.readAuditStore()
	q := st.Query(AuditQueryFilter{Q: "x.service", Limit: 10})
	var outcome, op string
	var auditTS int64
	for _, ev := range q.Events {
		if ev.Action == "job_service_mutation" {
			outcome, op, auditTS = ev.Detail["outcome"], ev.Detail["operation"], ev.TimestampUnix
		}
	}
	if !strings.Contains(outcome, "pre_dispatch_failed") || op != "restart" {
		t.Fatalf("pre-dispatch offline node must audit pre_dispatch_failed: outcome=%q op=%q", outcome, op)
	}
	// R11-P2-02：变更审计时间戳复用落盘前盖章的节点完成时间戳（绝不晚于它）。
	if auditTS != final.Results[0].FinishedAtUnix {
		t.Fatalf("mutation audit timestamp must equal persisted node completion timestamp: audit=%d node=%d", auditTS, final.Results[0].FinishedAtUnix)
	}
	// 审计内联持久化交付：完成标记收敛。
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(filepath.Join(srv.cfg.DataDir, "jobs", "job_job_pdo.json"))
		if err == nil {
			var doc jobStoreDoc
			if json.Unmarshal(raw, &doc) == nil && doc.MutationAudited {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("mutation completion mark never converged for pre-dispatch offline job")
}

// TestJobRetentionProtectsOutstandingMutationAudit 验证 P1-16（C，R7）：
// FinalAudited=true 且 MutationAudited=false 的服务任务受保留清理保护；
// 完成标记收敛后才参与清理。
func TestJobRetentionProtectsOutstandingMutationAudit(t *testing.T) {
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
	old := BatchJob{ID: "job_mprot", Type: JobServiceControl, Group: "g", Status: JobStatusSucceeded,
		CreatedAtUnix: now.Add(-40 * 24 * time.Hour).Unix(), FinishedAtUnix: now.Add(-40 * 24 * time.Hour).Unix(),
		Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodeSucceeded, FinishedAtUnix: now.Add(-40 * 24 * time.Hour).Unix()}}}
	recomputeJobProgress(&old)
	if err := st.Create(&jobStoreDoc{Version: jobsDocVersion, Job: old, Auth: jobAuthMeta{}, FinalAudited: true}); err != nil {
		t.Fatal(err)
	}
	st.EnforceRetention()
	if _, ok := st.Get("job_mprot"); !ok {
		t.Fatal("outstanding mutation audit obligation must survive retention")
	}
	if err := st.MarkMutationAudited("job_mprot"); err != nil {
		t.Fatal(err)
	}
	st.EnforceRetention()
	if _, ok := st.Get("job_mprot"); ok {
		t.Fatal("mutation-audited job must be retention-eligible")
	}
}

// TestJobMutationAuditPreservesFinishedTimestamp 验证 P1-16（D，R7）：历史
// 重建保留原始节点完成时间戳（绝不冒充重建时刻）。
func TestJobMutationAuditPreservesFinishedTimestamp(t *testing.T) {
	srv, _ := alertTestServer(t)
	job := BatchJob{ID: "job_mts", Type: JobServiceControl, Params: JobParams{Unit: "x.service", Operation: "restart"}}
	res := JobNodeResult{NodeID: "n1", Status: JobNodeSucceeded, FinishedAtUnix: 1234567,
		Data: &JobNodeData{Service: &JobServiceData{Outcome: "confirmed", Confirmed: true}}}
	if !srv.jobManager.auditJobNodeMutation(jobAuthMeta{Actor: "admin"}, job, res) {
		t.Fatal("audit must persist durably")
	}
	st := srv.readAuditStore()
	q := st.Query(AuditQueryFilter{Q: "job_mts", Limit: 10})
	var found bool
	for _, ev := range q.Events {
		if ev.ID == "jsm_job_mts_n1" {
			found = true
			if ev.TimestampUnix != 1234567 {
				t.Fatalf("audit timestamp must preserve node finish time, got %d", ev.TimestampUnix)
			}
		}
	}
	if !found {
		t.Fatal("mutation audit event missing")
	}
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
