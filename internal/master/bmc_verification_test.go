package master_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/master"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// bmcVerifyFakeExecutor is a configurable executor for bmc_verification tests.
// probeState is returned for bmc_power_state probes; powerReset drives bmc_power.
// probeSeq, when non-empty, feeds successive probe states in order (last value sticks).
type bmcVerifyFakeExecutor struct {
	mu          sync.Mutex
	calls       []bmcPowerCall
	probeState  string         // power_state for bmc_power_state probes
	probeErr    string         // transport-ish error for bmc_power_state probes
	probeData   map[string]any // full bmc_power_state data override
	probeSeq    []string       // successive probe state sequence
	dispatchSys string         // bmc_power 响应中回填的 system_id（模拟多 System 刀箱钉住）
	// probeGate（R7-D P2-01）非 nil 时，每次 bmc_power_state 探测先等待其释放
	// （阻塞验证 worker 的探测返回），用于 barrier 控制迟到观测的落点。
	probeGate chan struct{}
	// probeGateFrom（R8-C）非 nil 时只阻塞第 probeGateFrom 次起的 bmc_power_state
	// 探测（0-based 序号）：用于"第一轮 Off 正常返回、第二轮 On 被阻塞"的迟到
	// On 观测 barrier 场景。与 probeGate 并存时同时生效。
	probeGateFrom *int
}

func (f *bmcVerifyFakeExecutor) ExecuteCommand(ctx context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, bmcPowerCall{NodeID: nodeID, Action: req.Action, Params: req.Params})
	gate := f.probeGate
	gateFrom := -1
	if req.Action == "bmc_power_state" && f.probeGateFrom != nil {
		gateFrom = *f.probeGateFrom
	}
	probeN := 0
	if req.Action == "bmc_power_state" {
		for _, c := range f.calls {
			if c.Action == "bmc_power_state" {
				probeN++
			}
		}
	}
	f.mu.Unlock()
	if req.Action == "bmc_power_state" && gate != nil && (probeN-1 >= gateFrom) {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.Action == "bmc_power_state" {
		if f.probeErr != "" {
			return nil, &errString{f.probeErr}
		}
		state := f.probeState
		if len(f.probeSeq) > 0 {
			state = f.probeSeq[0]
			f.probeSeq = f.probeSeq[1:]
		}
		data := f.probeData
		if data == nil {
			data = map[string]any{"bmc_power_state": map[string]any{
				"target_ip":        "10.0.0.9",
				"power_state":      state,
				"observed_at_unix": time.Now().Unix(),
				"verified":         true,
			}}
		}
		return &protocol.CommandResponse{OK: true, Data: data}, nil
	}
	powerData := map[string]any{"reset_type": "ForceOff", "operation": "off"}
	if f.dispatchSys != "" {
		powerData["system_id"] = f.dispatchSys
	}
	return &protocol.CommandResponse{OK: true, Output: "dispatched", Data: map[string]any{
		"bmc_power": powerData,
	}}, nil
}

func (f *bmcVerifyFakeExecutor) HasSession(nodeID string) bool { return true }
func (f *bmcVerifyFakeExecutor) ActiveCount() int              { return 1 }

// probeCalls 统计已发起的 bmc_power_state 探测次数（R7-D barrier 测试用）。
func (f *bmcVerifyFakeExecutor) probeCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.Action == "bmc_power_state" {
			n++
		}
	}
	return n
}

func (f *bmcVerifyFakeExecutor) powerCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.Action == "bmc_power" {
			n++
		}
	}
	return n
}

type errString struct{ s string }

func (e *errString) Error() string { return e.s }

func newBmcVerifyServer(t *testing.T, exec master.CommandExecutor) *httptest.Server {
	t.Helper()
	return newBmcVerifyServerCfg(t, exec, master.Config{})
}

func newBmcVerifyServerCfg(t *testing.T, exec master.CommandExecutor, cfg master.Config) *httptest.Server {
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
		t.Fatalf("SaveNode: %v", err)
	}
	hub := master.NewHub(store, log.New(io.Discard, "", 0))
	srv := master.NewServerWithExecutor(cfg, store, hub, exec, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func decodeOp(t *testing.T, resp *http.Response) protocol.BmcOperationInspect {
	t.Helper()
	raw, _ := io.ReadAll(resp.Body)
	var out protocol.BmcOperationInspect
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode op %q: %v", string(raw), err)
	}
	return out
}

// TestBMCPowerOperationTracking asserts the POST /api/v1/bmc/power response carries
// operation_id, dispatch_status=dispatched, verification_status=verifying.
func TestBMCPowerOperationTracking(t *testing.T) {
	fake := &bmcVerifyFakeExecutor{}
	ts := newBmcVerifyServer(t, fake)
	resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json",
		byStr(`{"target_ip":"10.0.0.9","operation":"on"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out["operation_id"] == "" {
		t.Fatalf("expected operation_id, got %+v", out)
	}
	if out["dispatch_status"] != "dispatched" {
		t.Fatalf("expected dispatch_status=dispatched, got %v", out["dispatch_status"])
	}
	if out["verification_status"] != "verifying" {
		t.Fatalf("expected verification_status=verifying, got %v", out["verification_status"])
	}
}

func byStr(s string) *strings.Reader { return strings.NewReader(s) }

// TestBMCPowerOperationVerifiedOn polls the operation until verified when the fresh
// probe reports On for an "on" operation.
func TestBMCPowerOperationVerifiedOn(t *testing.T) {
	fake := &bmcVerifyFakeExecutor{probeState: "On"}
	ts := newBmcVerifyServer(t, fake)
	resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json", byStr(`{"target_ip":"10.0.0.9","operation":"on"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	opID := decodeOp(t, resp).OperationID
	_ = resp.Body.Close()

	deadline := time.Now().Add(15 * time.Second)
	var got protocol.BmcOperationInspect
	for time.Now().Before(deadline) {
		gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
		if err != nil {
			t.Fatalf("get op: %v", err)
		}
		got = decodeOp(t, gresp)
		_ = gresp.Body.Close()
		if got.VerificationStatus == "verified" {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if got.VerificationStatus != "verified" {
		t.Fatalf("expected verified, got %+v", got)
	}
}

// TestBMCPowerOperationIndeterminateOnUnknownCommand covers old Agents that do not
// support bmc_power_state: verification falls back to indeterminate.
func TestBMCPowerOperationIndeterminateOnUnknownCommand(t *testing.T) {
	fake := &bmcVerifyFakeExecutor{probeErr: "unknown command: bmc_power_state"}
	ts := newBmcVerifyServer(t, fake)
	resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json", byStr(`{"target_ip":"10.0.0.9","operation":"on"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	opID := decodeOp(t, resp).OperationID
	_ = resp.Body.Close()

	deadline := time.Now().Add(15 * time.Second)
	var got protocol.BmcOperationInspect
	for time.Now().Before(deadline) {
		gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
		if err != nil {
			t.Fatalf("get op: %v", err)
		}
		got = decodeOp(t, gresp)
		_ = gresp.Body.Close()
		if got.VerificationStatus == "indeterminate" {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if got.VerificationStatus != "indeterminate" {
		t.Fatalf("expected indeterminate, got %+v", got)
	}
}

// TestBMCPowerOperationLockConflict: while an operation is verifying, a second
// dispatch against the same BMC IP is rejected with 409.
func TestBMCPowerOperationLockConflict(t *testing.T) {
	// probeState Off for an "on" op => evaluateVerification never satisfied => stays verifying.
	fake := &bmcVerifyFakeExecutor{probeState: "Off"}
	ts := newBmcVerifyServer(t, fake)
	resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json", byStr(`{"target_ip":"10.0.0.9","operation":"on"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	opID := decodeOp(t, resp).OperationID
	_ = resp.Body.Close()

	resp2, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json", byStr(`{"target_ip":"10.0.0.9","operation":"off","confirm":true}`))
	if err != nil {
		t.Fatalf("post2: %v", err)
	}
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for conflicting op, got %d", resp2.StatusCode)
	}
	// The first op's dispatch count must remain 1 (never replayed).
	if n := fake.powerCalls(); n != 1 {
		t.Fatalf("expected 1 bmc_power dispatch, got %d", n)
	}
	_ = opID
}

// TestBMCPowerOperationGetNotFound covers GET operations/{id} for unknown id -> 404.
func TestBMCPowerOperationGetNotFound(t *testing.T) {
	fake := &bmcVerifyFakeExecutor{}
	ts := newBmcVerifyServer(t, fake)
	resp, err := http.Get(ts.URL + "/api/v1/bmc/operations/bm_doesnotexist")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", resp.StatusCode)
	}
}

// TestBMCPowerProbeCarriesCredentials asserts the async bmc_power_state verification
// probes authenticate with the credentials resolved at dispatch time (explicit or
// stored), instead of probing anonymously.
func TestBMCPowerProbeCarriesCredentials(t *testing.T) {
	fake := &bmcVerifyFakeExecutor{probeState: "On"}
	ts := newBmcVerifyServer(t, fake)
	resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json",
		byStr(`{"target_ip":"10.0.0.9","username":"admin","password":"s3cret","operation":"on"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	opID := decodeOp(t, resp).OperationID
	_ = resp.Body.Close()

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		fake.mu.Lock()
		var probeParams map[string]any
		for _, c := range fake.calls {
			if c.Action == "bmc_power_state" {
				probeParams = c.Params
				break
			}
		}
		fake.mu.Unlock()
		if probeParams != nil {
			if probeParams["username"] != "admin" || probeParams["password"] != "s3cret" ||
				probeParams["target_ip"] != "10.0.0.9" {
				t.Fatalf("expected credentials on probe params, got %+v", probeParams)
			}
			gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
			if err != nil {
				t.Fatalf("get op: %v", err)
			}
			got := decodeOp(t, gresp)
			_ = gresp.Body.Close()
			if got.VerificationStatus != "verified" {
				t.Fatalf("expected verified op with credentials, got %+v", got)
			}
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatal("expected bmc_power_state probe with credentials")
}

// TestBMCPowerObservationTargetMismatchRejected: observations bound to a different
// target IP must be rejected (operation stays verifying, no last observation recorded).
func TestBMCPowerObservationTargetMismatchRejected(t *testing.T) {
	fake := &bmcVerifyFakeExecutor{probeData: map[string]any{"bmc_power_state": map[string]any{
		"target_ip":        "10.0.0.77",
		"power_state":      "On",
		"observed_at_unix": time.Now().Unix(),
		"verified":         true,
	}}}
	ts := newBmcVerifyServer(t, fake)
	resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json", byStr(`{"target_ip":"10.0.0.9","operation":"on"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	opID := decodeOp(t, resp).OperationID
	_ = resp.Body.Close()

	// Wait long enough for at least two probes, then assert still verifying with no observation.
	time.Sleep(6 * time.Second)
	gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
	if err != nil {
		t.Fatalf("get op: %v", err)
	}
	got := decodeOp(t, gresp)
	_ = gresp.Body.Close()
	if got.VerificationStatus != "verifying" {
		t.Fatalf("expected verifying (mismatch rejected), got %+v", got)
	}
	if got.LastPowerState != "" {
		t.Fatalf("expected no last observation recorded, got %+v", got)
	}
}

// TestBMCPowerLegacyUnknownActionChinese covers the actual error string current/old
// Agents return for unregistered actions ("未知的指令动作: bmc_power_state"):
// verification must fall back to indeterminate promptly, not time out.
func TestBMCPowerLegacyUnknownActionChinese(t *testing.T) {
	fake := &bmcVerifyFakeExecutor{probeErr: "未知的指令动作: bmc_power_state"}
	ts := newBmcVerifyServer(t, fake)
	resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json", byStr(`{"target_ip":"10.0.0.9","operation":"on"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	opID := decodeOp(t, resp).OperationID
	_ = resp.Body.Close()

	deadline := time.Now().Add(10 * time.Second)
	var got protocol.BmcOperationInspect
	for time.Now().Before(deadline) {
		gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
		if err != nil {
			t.Fatalf("get op: %v", err)
		}
		got = decodeOp(t, gresp)
		_ = gresp.Body.Close()
		if got.VerificationStatus == "indeterminate" {
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("expected indeterminate for legacy unknown action, got %+v", got)
}

// TestBMCPowerCycleOffThenOn covers cycle physical transition tracking: the verifier
// observes Off (power down window) then On (power up), and only then reports verified.
func TestBMCPowerCycleOffThenOn(t *testing.T) {
	fake := &bmcVerifyFakeExecutor{probeSeq: []string{"Off", "On"}}
	ts := newBmcVerifyServer(t, fake)
	resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json",
		byStr(`{"target_ip":"10.0.0.9","operation":"cycle","confirm":true}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	opID := decodeOp(t, resp).OperationID
	_ = resp.Body.Close()

	deadline := time.Now().Add(20 * time.Second)
	var got protocol.BmcOperationInspect
	for time.Now().Before(deadline) {
		gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
		if err != nil {
			t.Fatalf("get op: %v", err)
		}
		got = decodeOp(t, gresp)
		_ = gresp.Body.Close()
		if got.VerificationStatus == "verified" {
			break
		}
		time.Sleep(400 * time.Millisecond)
	}
	if got.VerificationStatus != "verified" {
		t.Fatalf("expected verified after Off->On, got %+v", got)
	}
	if got.LastPowerState != "On" {
		t.Fatalf("expected last observation On, got %+v", got)
	}
}

// TestBMCPowerCycleVerifiedWaitsForRecovery: cycle 物理迁移验证（Off->On）后，
// 绑定受控主机的恢复追踪仍在进行：verified 且 agent_recovery=waiting 期间
// 操作保持可查询、目标锁保持持有（409 冲突），恢复证据成立后才收敛。
// 锁持有语义以"重启后历史仍可查询 + 同 BMC 冲突 409"为锚点（不依赖超时窗口）。
func TestBMCPowerCycleVerifiedWaitsForRecovery(t *testing.T) {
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
	_ = resp.Body.Close()

	// 等待物理迁移验证完成（Off->On）。
	deadline := time.Now().Add(20 * time.Second)
	var got protocol.BmcOperationInspect
	for time.Now().Before(deadline) {
		gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
		if err != nil {
			t.Fatalf("get op: %v", err)
		}
		got = decodeOp(t, gresp)
		_ = gresp.Body.Close()
		if got.VerificationStatus == "verified" {
			break
		}
		time.Sleep(400 * time.Millisecond)
	}
	if got.VerificationStatus != "verified" {
		t.Fatalf("expected verified after Off->On, got %+v", got)
	}
	if got.AgentRecovery != "waiting" {
		t.Fatalf("expected agent_recovery=waiting while tracking bound host, got %+v", got)
	}
	// 恢复追踪期间目标锁仍被持有：同 BMC 的冲突指令回 409。
	// （acquire 的锁冲突判定：prev 非终态即冲突；verified+waiting 的 cycle 操作
	// 在恢复收敛前始终非终态——锁由 finalizeRecovery 释放。）
	resp2, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json",
		byStr(`{"target_ip":"10.0.0.9","operation":"off","confirm":true}`))
	if err != nil {
		t.Fatalf("post2: %v", err)
	}
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 while recovery tracking holds the lock, got %d", resp2.StatusCode)
	}

	// 恢复证据成立（uptime 相对基线回落）后收敛为 recovered。
	rec, ok := store.GetNode("host1")
	if !ok {
		t.Fatal("host1 missing")
	}
	rec.LastSeen = time.Now()
	rec.LastHeartbeat = protocol.HeartbeatPayload{TimestampUnix: time.Now().Unix(), UptimeSec: 120}
	if err := store.SaveNode(rec); err != nil {
		t.Fatalf("SaveNode host1: %v", err)
	}
	deadline = time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
		if err != nil {
			t.Fatalf("get op: %v", err)
		}
		got = decodeOp(t, gresp)
		_ = gresp.Body.Close()
		if got.AgentRecovery == "recovered" {
			return
		}
		time.Sleep(400 * time.Millisecond)
	}
	t.Fatalf("expected agent_recovery=recovered after uptime reset, got %+v", got)
}

// TestBMCPowerStrictSystemBinding: 派发钉住 system_id 后，观测缺失 System 身份
// 或 System 不符一律拒绝（操作保持 verifying，不记录观测）。
func TestBMCPowerStrictSystemBinding(t *testing.T) {
	cases := []struct {
		name string
		data map[string]any
	}{
		{
			"missing system identity",
			map[string]any{"bmc_power_state": map[string]any{
				"target_ip":        "10.0.0.9",
				"power_state":      "On",
				"observed_at_unix": time.Now().Unix(),
				"verified":         true,
			}},
		},
		{
			"mismatched system identity",
			map[string]any{"bmc_power_state": map[string]any{
				"target_ip":        "10.0.0.9",
				"system_id":        "slot-2",
				"power_state":      "On",
				"observed_at_unix": time.Now().Unix(),
				"verified":         true,
			}},
		},
		{
			"zero observation timestamp",
			map[string]any{"bmc_power_state": map[string]any{
				"target_ip":        "10.0.0.9",
				"system_id":        "slot-1",
				"power_state":      "On",
				"observed_at_unix": 0,
				"verified":         true,
			}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := &bmcVerifyFakeExecutor{probeData: c.data, dispatchSys: "slot-1"}
			hub := master.NewHub(nil, log.New(io.Discard, "", 0))
			store, err := master.NewFileStore("")
			if err != nil {
				t.Fatalf("NewFileStore: %v", err)
			}
			if err := store.SaveNode(&master.NodeRecord{
				ID:     "n1",
				Status: graph.StatusOnline,
				Host:   protocol.HostSummary{Hostname: "h1", PrimaryIPs: []string{"10.0.0.5"}},
			}); err != nil {
				t.Fatalf("SaveNode: %v", err)
			}
			srv := master.NewServerWithExecutor(master.Config{}, store, hub, fake, log.New(io.Discard, "", 0))
			ts := httptest.NewServer(srv.Handler())
			t.Cleanup(ts.Close)

			resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json",
				byStr(`{"target_ip":"10.0.0.9","operation":"on","system_id":"slot-1"}`))
			if err != nil {
				t.Fatalf("post: %v", err)
			}
			opID := decodeOp(t, resp).OperationID
			_ = resp.Body.Close()

			time.Sleep(6 * time.Second) // 至少覆盖一轮探测
			gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
			if err != nil {
				t.Fatalf("get op: %v", err)
			}
			got := decodeOp(t, gresp)
			_ = gresp.Body.Close()
			if got.VerificationStatus != "verifying" {
				t.Fatalf("expected verifying (observation rejected), got %+v", got)
			}
			if got.LastPowerState != "" {
				t.Fatalf("expected no observation recorded, got %+v", got)
			}
		})
	}
}

// TestBMCPowerOperationHistoryPreservedOnEmptyShutdown: 重启后没有任何新 BMC
// 请求就关闭 Master，bmc_operations.json 的历史绝不被覆盖成 []。
func TestBMCPowerOperationHistoryPreservedOnEmptyShutdown(t *testing.T) {
	dir := t.TempDir()
	fake := &bmcVerifyFakeExecutor{probeState: "Off"} // on-op 永不验证 -> 重启后 in-flight
	ts1 := newBmcVerifyServerCfg(t, fake, master.Config{DataDir: dir})
	resp, err := http.Post(ts1.URL+"/api/v1/bmc/power", "application/json", byStr(`{"target_ip":"10.0.0.9","operation":"on"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	opID := decodeOp(t, resp).OperationID
	_ = resp.Body.Close()
	time.Sleep(1200 * time.Millisecond) // 至少一轮探测落盘

	// 模拟重启：新 Server 加载历史后直接关闭（无任何新 BMC 请求）。
	store, err := master.NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{
		ID:     "n1",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "h1", PrimaryIPs: []string{"10.0.0.5"}},
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	hub := master.NewHub(store, log.New(io.Discard, "", 0))
	srv2 := master.NewServerWithExecutor(master.Config{DataDir: dir}, store, hub, fake, log.New(io.Discard, "", 0))
	if err := srv2.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "bmc_operations.json"))
	if err != nil {
		t.Fatalf("read bmc_operations.json: %v", err)
	}
	var f struct {
		Records []map[string]any `json:"records"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("decode persisted history %q: %v", string(raw), err)
	}
	if len(f.Records) == 0 {
		t.Fatalf("history wiped on empty-session shutdown: %s", string(raw))
	}
	found := false
	for _, rec := range f.Records {
		if rec["id"] == opID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("persisted history missing op %s: %s", opID, string(raw))
	}
}

// TestBMCPowerActiveOpsNotEvictedByRetention: 超过持久化上限时，非终态（active）
// 操作绝不被有界保留淘汰——否则其持有的目标锁会指向不存在的操作。
func TestBMCPowerActiveOpsNotEvictedByRetention(t *testing.T) {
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
		t.Fatalf("SaveNode: %v", err)
	}
	fake := &bmcVerifyFakeExecutor{probeState: "Off"} // on-op 永不验证 -> 全部 active
	hub := master.NewHub(store, log.New(io.Discard, "", 0))
	srv := master.NewServerWithExecutor(master.Config{DataDir: dir}, store, hub, fake, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// 派发 maxBMCOpsPersisted+10 个不同 BMC 的 on 操作（全部 active，永不完全验证）。
	// 用 bmcPowerFakeExecutor 不行（probeState On 会立即 verified）——用 verify fake。
	ops := make([]string, 0, maxBMCOpsPersistedTest+10)
	for i := 0; i < maxBMCOpsPersistedTest+10; i++ {
		ip := fmt.Sprintf("10.%d.%d.%d", (i>>16)&0xff, (i>>8)&0xff, i&0xff)
		resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json",
			byStr(fmt.Sprintf(`{"target_ip":"%s","operation":"on"}`, ip)))
		if err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
		ops = append(ops, decodeOp(t, resp).OperationID)
		_ = resp.Body.Close()
	}
	time.Sleep(1200 * time.Millisecond) // 让持久化至少落一轮

	// 全部操作都应仍可查询（active 不被淘汰）。
	for i, id := range ops {
		gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + id)
		if err != nil {
			t.Fatalf("get op %d: %v", i, err)
		}
		got := decodeOp(t, gresp)
		_ = gresp.Body.Close()
		if got.OperationID != id {
			t.Fatalf("active op %d (%s) evicted: %+v", i, id, got)
		}
	}
}

const maxBMCOpsPersistedTest = 64

// TestBMCPowerOperationSurvivesRestart: sanitized operation history is persisted;
// after a Master restart the operation timeline is still queryable and in-flight
// operations become indeterminate.
func TestBMCPowerOperationSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	fake := &bmcVerifyFakeExecutor{probeState: "Off"} // on-op never verifies -> in-flight at restart
	ts1 := newBmcVerifyServerCfg(t, fake, master.Config{DataDir: dir})
	resp, err := http.Post(ts1.URL+"/api/v1/bmc/power", "application/json", byStr(`{"target_ip":"10.0.0.9","operation":"on"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	opID := decodeOp(t, resp).OperationID
	_ = resp.Body.Close()
	time.Sleep(1200 * time.Millisecond) // let at least one probe land

	// Simulate Master restart: fresh server over the same DataDir.
	ts2 := newBmcVerifyServerCfg(t, fake, master.Config{DataDir: dir})
	gresp, err := http.Get(ts2.URL + "/api/v1/bmc/operations/" + opID)
	if err != nil {
		t.Fatalf("get op after restart: %v", err)
	}
	got := decodeOp(t, gresp)
	_ = gresp.Body.Close()
	if got.OperationID != opID {
		t.Fatalf("expected persisted op %s, got %+v", opID, got)
	}
	if got.VerificationStatus != "indeterminate" {
		t.Fatalf("expected in-flight op indeterminate after restart, got %+v", got)
	}
}

// TestBMCPowerAuditRecordedOncePerOperation: P2-03——每个操作至多落一条验证完成
// 审计事件。cycle 物理迁移 verified 时恢复追踪未收敛（waiting）不落审计，恢复
// 收敛（recovered）时由 finalizeRecovery 落唯一一条；on 操作 verified 直接落
// 唯一一条。用 audit store 查询 bmc_power_verify 事件按 operation_id 去重断言。
func TestBMCPowerAuditRecordedOncePerOperation(t *testing.T) {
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
	_ = resp.Body.Close()

	// 等待 verified（恢复追踪 waiting，不落审计）。
	deadline := time.Now().Add(20 * time.Second)
	var got protocol.BmcOperationInspect
	for time.Now().Before(deadline) {
		gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
		if err != nil {
			t.Fatalf("get op: %v", err)
		}
		got = decodeOp(t, gresp)
		_ = gresp.Body.Close()
		if got.VerificationStatus == "verified" {
			break
		}
		time.Sleep(400 * time.Millisecond)
	}
	if got.VerificationStatus != "verified" {
		t.Fatalf("expected verified, got %+v", got)
	}
	// verified 时恢复追踪未收敛：不应已有 bmc_power_verify 审计。
	if n := countVerifyAudits(t, srv, opID); n != 0 {
		t.Fatalf("expected 0 verify audits while recovery tracking, got %d", n)
	}

	// 恢复证据成立 -> recovered -> finalizeRecovery 落唯一一条审计。
	rec, ok := store.GetNode("host1")
	if !ok {
		t.Fatal("host1 missing")
	}
	rec.LastSeen = time.Now()
	rec.LastHeartbeat = protocol.HeartbeatPayload{TimestampUnix: time.Now().Unix(), UptimeSec: 120}
	if err := store.SaveNode(rec); err != nil {
		t.Fatalf("SaveNode host1: %v", err)
	}
	deadline = time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
		if err != nil {
			t.Fatalf("get op: %v", err)
		}
		got = decodeOp(t, gresp)
		_ = gresp.Body.Close()
		if got.AgentRecovery == "recovered" {
			break
		}
		time.Sleep(400 * time.Millisecond)
	}
	if got.AgentRecovery != "recovered" {
		t.Fatalf("expected recovered, got %+v", got)
	}
	// 恢复收敛后：恰好一条验证完成审计（auditRecorded 闸门防重复）。
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if n := countVerifyAudits(t, srv, opID); n == 1 {
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("expected exactly 1 verify audit after recovery convergence, got %d", countVerifyAudits(t, srv, opID))
}

// countVerifyAudits 统计指定 operation_id 的 bmc_power_verify 审计事件条数。
func countVerifyAudits(t *testing.T, srv *master.Server, opID string) int {
	t.Helper()
	st := srv.ReadAuditStoreForTest()
	if st == nil {
		t.Fatal("audit store not initialized")
	}
	list := st.Query(master.AuditQueryFilter{Category: string(master.AuditCategoryBMCPower), Q: "bmc_power_verify", Limit: 100})
	n := 0
	for i := range list.Events {
		if list.Events[i].Detail["operation_id"] == opID {
			n++
		}
	}
	return n
}
