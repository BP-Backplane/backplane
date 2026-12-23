package master

// jobs_r3_test.go — Round-3 Audit S3 回归测试（P0-01/02/03、P1-09/10/11/12/13/14/15/16、R3-P1-03）。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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
