// jobs_r3_dispatch_auth_test.go — 派发终界授权复核回归（P0-02/R9/R10/R11：锁等待复核、一致快照、PAT 自然过期）。
// 自 jobs_r3_test.go 纯结构拆分，测试与断言未改动。

package master

import (
	"encoding/json"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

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
