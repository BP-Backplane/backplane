package master_test

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/master"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// bmcRecoveryEnv 构造带代理节点 n1 与（可选）BMC 绑定受控主机 host1 的测试环境。
type bmcRecoveryEnv struct {
	ts    *httptest.Server
	store master.Store
	fake  *bmcVerifyFakeExecutor
}

func newBmcRecoveryEnv(t *testing.T, fake *bmcVerifyFakeExecutor, boundBmcIP string) bmcRecoveryEnv {
	t.Helper()
	store, err := master.NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{
		ID:     "n1",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "h1", PrimaryIPs: []string{"10.0.0.5"}},
	}); err != nil {
		t.Fatalf("SaveNode n1: %v", err)
	}
	if boundBmcIP != "" {
		if err := store.SaveNode(&master.NodeRecord{
			ID:       "host1",
			Status:   graph.StatusOnline,
			LastSeen: time.Now(),
			LastHeartbeat: protocol.HeartbeatPayload{
				TimestampUnix: time.Now().Add(-60 * time.Second).Unix(),
				UptimeSec:     500000,
			},
			Host: protocol.HostSummary{Hostname: "host1", BMC: protocol.BMCInfo{IP: boundBmcIP}},
		}); err != nil {
			t.Fatalf("SaveNode host1: %v", err)
		}
	}
	hub := master.NewHub(store, log.New(io.Discard, "", 0))
	srv := master.NewServerWithExecutor(master.Config{}, store, hub, fake, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return bmcRecoveryEnv{ts: ts, store: store, fake: fake}
}

func (e bmcRecoveryEnv) dispatchCycle(t *testing.T) string {
	t.Helper()
	resp, err := http.Post(e.ts.URL+"/api/v1/bmc/power", "application/json",
		byStr(`{"target_ip":"10.0.0.9","operation":"cycle","confirm":true}`))
	if err != nil {
		t.Fatalf("post cycle: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out struct {
		OperationID string `json:"operation_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.OperationID == "" {
		t.Fatalf("decode power resp %q: %v", string(raw), err)
	}
	return out.OperationID
}

func (e bmcRecoveryEnv) inspect(t *testing.T, opID string) protocol.BmcOperationInspect {
	t.Helper()
	resp, err := http.Get(e.ts.URL + "/api/v1/bmc/operations/" + opID)
	if err != nil {
		t.Fatalf("get op: %v", err)
	}
	defer resp.Body.Close()
	var out protocol.BmcOperationInspect
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode op: %v", err)
	}
	return out
}

// rebootHost 模拟受控主机完成重启：心跳时间刷新到派发之后，uptime 重置为小值。
func (e bmcRecoveryEnv) rebootHost(t *testing.T, uptimeSec uint64) {
	t.Helper()
	rec, ok := e.store.GetNode("host1")
	if !ok {
		t.Fatal("host1 missing")
	}
	rec.LastSeen = time.Now()
	rec.LastHeartbeat = protocol.HeartbeatPayload{
		TimestampUnix: time.Now().Unix(),
		UptimeSec:     uptimeSec,
	}
	if err := e.store.SaveNode(rec); err != nil {
		t.Fatalf("SaveNode host1: %v", err)
	}
}

// TestBMCCycleRecoveryVerifiedUptimeReset: bound host shows a validated uptime reset
// (baseline 500000s -> 120s after dispatch) => cycle verified (Off->On 物理迁移),
// agent_recovery=recovered。物理迁移与恢复证据分轴：reboot 证据只驱动恢复轴。
func TestBMCCycleRecoveryVerifiedUptimeReset(t *testing.T) {
	fake := &bmcVerifyFakeExecutor{probeSeq: []string{"Off", "On"}}
	env := newBmcRecoveryEnv(t, fake, "10.0.0.9")
	opID := env.dispatchCycle(t)

	// 派发后主机完成重启。
	time.Sleep(300 * time.Millisecond)
	env.rebootHost(t, 120)

	deadline := time.Now().Add(20 * time.Second)
	var got protocol.BmcOperationInspect
	for time.Now().Before(deadline) {
		got = env.inspect(t, opID)
		if got.VerificationStatus == "verified" && got.AgentRecovery == "recovered" {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if got.VerificationStatus != "verified" {
		t.Fatalf("expected verified via Off->On transition, got %+v", got)
	}
	if got.AgentRecovery != "recovered" {
		t.Fatalf("expected agent_recovery=recovered via uptime reset, got %+v", got)
	}
}

// TestBMCCycleRecoveryUnboundHost: BMC 未绑定任何受控主机时，物理迁移验证
// （Off->On）后恢复追踪立即收敛为 unavailable（无可追踪的受控主机）。
func TestBMCCycleRecoveryUnboundHost(t *testing.T) {
	fake := &bmcVerifyFakeExecutor{probeSeq: []string{"Off", "On"}}
	env := newBmcRecoveryEnv(t, fake, "")
	opID := env.dispatchCycle(t)

	deadline := time.Now().Add(20 * time.Second)
	var got protocol.BmcOperationInspect
	for time.Now().Before(deadline) {
		got = env.inspect(t, opID)
		if got.VerificationStatus == "verified" {
			break
		}
		time.Sleep(400 * time.Millisecond)
	}
	if got.VerificationStatus != "verified" {
		t.Fatalf("expected verified after Off->On, got %+v", got)
	}
	if got.AgentRecovery != "unavailable" {
		t.Fatalf("expected agent_recovery=unavailable for unbound BMC, got %+v", got)
	}
}

// TestBMCCycleRecoveryRecentlyBootedWithoutReset: 主机派发前就是刚启动状态
// （uptime 基线 120s，派发后仍 120s，无回落），不得判 recovered。
func TestBMCCycleRecoveryRecentlyBootedWithoutReset(t *testing.T) {
	fake := &bmcVerifyFakeExecutor{probeState: "On"}
	env := newBmcRecoveryEnv(t, fake, "10.0.0.9")
	// 把基线 uptime 调成"刚启动"。
	rec, ok := env.store.GetNode("host1")
	if !ok {
		t.Fatal("host1 missing")
	}
	rec.LastHeartbeat.UptimeSec = 120
	if err := env.store.SaveNode(rec); err != nil {
		t.Fatalf("SaveNode host1: %v", err)
	}
	opID := env.dispatchCycle(t)

	time.Sleep(300 * time.Millisecond)
	env.rebootHost(t, 120) // 心跳刷新但 uptime 无回落

	time.Sleep(6 * time.Second)
	got := env.inspect(t, opID)
	if got.AgentRecovery == "recovered" {
		t.Fatalf("recently booted host without reset must not be recovered, got %+v", got)
	}
	if got.AgentRecovery != "waiting" {
		t.Fatalf("expected agent_recovery=waiting for bound host without evidence, got %+v", got)
	}
	if got.VerificationStatus == "verified" {
		t.Fatalf("cycle must not verify without observed Off->On transition, got %+v", got)
	}
}

// TestBMCCycleTimeoutPreservesVerified: cycle 物理迁移 verified 后恢复追踪
// 一直未收敛（绑定主机无重启证据），deadline 到期置 timed_out 时必须
// 保留已成立的 verified 证据（verifiedAt），且目标锁必须释放（后续指令
// 不再 409）。
func TestBMCCycleTimeoutPreservesVerified(t *testing.T) {
	dir := t.TempDir()
	store, err := master.NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{
		ID:     "n1",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "h1", PrimaryIPs: []string{"10.0.0.5"}},
	}); err != nil {
		t.Fatalf("SaveNode n1: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{
		ID:       "host1",
		Status:   graph.StatusOnline,
		LastSeen: time.Now(),
		LastHeartbeat: protocol.HeartbeatPayload{
			TimestampUnix: time.Now().Add(-60 * time.Second).Unix(),
			UptimeSec:     500000,
		},
		Host: protocol.HostSummary{Hostname: "host1", BMC: protocol.BMCInfo{IP: "10.0.0.9"}},
	}); err != nil {
		t.Fatalf("SaveNode host1: %v", err)
	}
	fake := &bmcVerifyFakeExecutor{probeSeq: []string{"Off", "On"}}
	hub := master.NewHub(store, log.New(io.Discard, "", 0))
	srv := master.NewServerWithExecutor(master.Config{DataDir: dir}, store, hub, fake, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json",
		byStr(`{"target_ip":"10.0.0.9","operation":"cycle","confirm":true}`))
	if err != nil {
		t.Fatalf("post cycle: %v", err)
	}
	opID := decodeOp(t, resp).OperationID
	resp.Body.Close()

	// 等待物理迁移 verified（Off->On）。恢复追踪保持 waiting（主机无重启证据）。
	deadline := time.Now().Add(20 * time.Second)
	var got protocol.BmcOperationInspect
	for time.Now().Before(deadline) {
		gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
		if err != nil {
			t.Fatalf("get op: %v", err)
		}
		got = decodeOp(t, gresp)
		gresp.Body.Close()
		if got.VerificationStatus == "verified" {
			break
		}
		time.Sleep(400 * time.Millisecond)
	}
	if got.VerificationStatus != "verified" {
		t.Fatalf("expected verified after Off->On, got %+v", got)
	}
	if got.AgentRecovery != "waiting" {
		t.Fatalf("expected agent_recovery=waiting, got %+v", got)
	}

	// 等 deadline（120s 窗口）到期：timed_out 必须保留 verifiedAt（已验证证据），
	// 且 agent_recovery 收敛（绑定主机无证据 -> waiting 保持，但操作必须终态）。
	deadline = time.Now().Add(140 * time.Second)
	for time.Now().Before(deadline) {
		gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
		if err != nil {
			t.Fatalf("get op: %v", err)
		}
		got = decodeOp(t, gresp)
		gresp.Body.Close()
		if got.VerificationStatus == "timed_out" {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if got.VerificationStatus != "timed_out" {
		t.Fatalf("expected timed_out after deadline, got %+v", got)
	}
	if got.VerifiedAtUnix == 0 {
		t.Fatalf("timed_out must preserve verifiedAt (physical verification evidence), got %+v", got)
	}

	// 终态后目标锁必须释放：同 BMC 的冲突指令不再 409。
	resp2, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json",
		byStr(`{"target_ip":"10.0.0.9","operation":"off","confirm":true}`))
	if err != nil {
		t.Fatalf("post2: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode == http.StatusConflict {
		t.Fatalf("lock must be released after terminal state, got 409")
	}
}

// TestBMCPowerUnknownProbeReleasesLock: cycle 探测遇"Agent 不支持"错误置
// indeterminate 后，目标锁必须释放（后续指令不再 409）——indeterminate 是
// 终态，不得让 agentRecovery=waiting 无 worker 地把目标永久锁死。
func TestBMCPowerUnknownProbeReleasesLock(t *testing.T) {
	fake := &bmcVerifyFakeExecutor{probeErr: "未知的指令动作: bmc_power_state"}
	store, err := master.NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{
		ID:     "n1",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "h1", PrimaryIPs: []string{"10.0.0.5"}},
	}); err != nil {
		t.Fatalf("SaveNode n1: %v", err)
	}
	hub := master.NewHub(store, log.New(io.Discard, "", 0))
	srv := master.NewServerWithExecutor(master.Config{}, store, hub, fake, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json",
		byStr(`{"target_ip":"10.0.0.9","operation":"cycle","confirm":true,"username":"admin","password":"s3cret"}`))
	if err != nil {
		t.Fatalf("post cycle: %v", err)
	}
	opID := decodeOp(t, resp).OperationID
	resp.Body.Close()

	deadline := time.Now().Add(15 * time.Second)
	var got protocol.BmcOperationInspect
	for time.Now().Before(deadline) {
		gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
		if err != nil {
			t.Fatalf("get op: %v", err)
		}
		got = decodeOp(t, gresp)
		gresp.Body.Close()
		if got.VerificationStatus == "indeterminate" {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if got.VerificationStatus != "indeterminate" {
		t.Fatalf("expected indeterminate for unsupported probe, got %+v", got)
	}
	// P1-03: indeterminate 且无存活 worker 可推进恢复追踪 => agent_recovery 必须
	// 收敛为终态值（unavailable），terminal() 为 true，bmc_operation_store 的有界
	// 保留才能正常淘汰该操作（目标锁不被孤儿化）。
	if got.AgentRecovery != "unavailable" {
		t.Fatalf("expected agent_recovery=unavailable (terminal) after indeterminate, got %+v", got)
	}
	// P1-03: worker 退出后凭据必须无条件脱敏——indeterminate 路径的 op 上
	// username/password 必须为空（落盘记录零凭据由 store 保证，这里断言内存态）。
	u, p := srv.BmcOperationCredentialForTest(opID)
	if u != "" || p != "" {
		t.Fatalf("credentials must be scrubbed on worker exit, got username=%q password=%q", u, p)
	}
	// 终态后目标锁必须释放：同 BMC 的冲突指令不再 409。
	resp2, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json",
		byStr(`{"target_ip":"10.0.0.9","operation":"off","confirm":true}`))
	if err != nil {
		t.Fatalf("post2: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode == http.StatusConflict {
		t.Fatalf("lock must be released after indeterminate, got 409")
	}
}

func TestBMCPowerCycleImmediateVerifySingleAudit(t *testing.T) {
	dir := t.TempDir()
	store, err := master.NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{
		ID:     "n1",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "h1", PrimaryIPs: []string{"10.0.0.5"}},
	}); err != nil {
		t.Fatalf("SaveNode n1: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{
		ID:       "host1",
		Status:   graph.StatusOnline,
		LastSeen: time.Now(),
		LastHeartbeat: protocol.HeartbeatPayload{
			TimestampUnix: time.Now().Add(-60 * time.Second).Unix(),
			UptimeSec:     500000,
		},
		Host: protocol.HostSummary{Hostname: "host1", BMC: protocol.BMCInfo{IP: "10.0.0.9"}},
	}); err != nil {
		t.Fatalf("SaveNode host1: %v", err)
	}
	fake := &bmcVerifyFakeExecutor{probeSeq: []string{"Off", "On"}}
	hub := master.NewHub(store, log.New(io.Discard, "", 0))
	t.Cleanup(hub.CloseAll)
	srv := master.NewServerWithExecutor(master.Config{DataDir: dir}, store, hub, fake, log.New(io.Discard, "", 0))
	t.Cleanup(func() { _ = srv.Close() })
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json",
		byStr(`{"target_ip":"10.0.0.9","operation":"cycle","confirm":true}`))
	if err != nil {
		t.Fatalf("post cycle: %v", err)
	}
	opID := decodeOp(t, resp).OperationID
	resp.Body.Close()

	// 等 markDispatched 完成（preUptimeSec=500000 已抓取），然后模拟重启：
	// 心跳刷新到当前 + uptime 回落到 120。120 < 500000 => recovered。
	time.Sleep(300 * time.Millisecond)
	rec, ok := store.GetNode("host1")
	if !ok {
		t.Fatal("host1 missing")
	}
	rec.LastSeen = time.Now()
	rec.LastHeartbeat = protocol.HeartbeatPayload{TimestampUnix: time.Now().Unix(), UptimeSec: 120}
	if err := store.SaveNode(rec); err != nil {
		t.Fatalf("SaveNode host1 reboot: %v", err)
	}

	// 等待 verified + recovered（次轮 On 探测，~5s）。
	deadline := time.Now().Add(30 * time.Second)
	var got protocol.BmcOperationInspect
	for time.Now().Before(deadline) {
		gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
		if err != nil {
			t.Fatalf("get op: %v", err)
		}
		got = decodeOp(t, gresp)
		gresp.Body.Close()
		if got.VerificationStatus == "verified" && got.AgentRecovery == "recovered" {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if got.VerificationStatus != "verified" {
		t.Fatalf("expected verified after Off->On, got %+v", got)
	}
	if got.AgentRecovery != "recovered" {
		t.Fatalf("expected agent_recovery=recovered, got %+v", got)
	}

	// 审计闸门：恰好一条 bmc_power_verify（immediate 验证 + recovery 终态化不得重复）。
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if n := countVerifyAudits(t, srv, opID); n == 1 {
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("expected exactly 1 verify audit, got %d", countVerifyAudits(t, srv, opID))
}
