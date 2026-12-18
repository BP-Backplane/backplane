package master_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/master"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// bmcPowerFakeExecutor 记录 bmc_power 指令下发参数，用于断言代理转发链路的
// action/params/目标节点选择；同时支持模拟传输层失败与 Agent 侧执行失败。
type bmcPowerFakeExecutor struct {
	mu        sync.Mutex
	calls     []bmcPowerCall
	transport bool   // true 时返回传输层错误（模拟代理节点失联）
	agentFail string // 非空时返回 OK=false 的 CommandResponse
}

type bmcPowerCall struct {
	NodeID string
	Action string
	Params map[string]any
}

func (f *bmcPowerFakeExecutor) ExecuteCommand(ctx context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, bmcPowerCall{NodeID: nodeID, Action: req.Action, Params: req.Params})
	if f.transport {
		return nil, io.ErrClosedPipe
	}
	if f.agentFail != "" {
		return &protocol.CommandResponse{OK: false, Error: f.agentFail}, nil
	}
	if req.Action == "bmc_power_state" {
		return &protocol.CommandResponse{OK: true, Data: map[string]any{"bmc_power_state": map[string]any{
			"target_ip":        "10.0.0.9",
			"power_state":      "On",
			"observed_at_unix": time.Now().Unix(),
			"verified":         true,
		}}}, nil
	}
	return &protocol.CommandResponse{
		OK:     true,
		Output: "已对 BMC 下发电源指令 on（ResetType=On）",
		Data:   map[string]any{"bmc_power": map[string]any{"reset_type": "On", "operation": "on"}},
	}, nil
}

func (f *bmcPowerFakeExecutor) HasSession(nodeID string) bool { return true }
func (f *bmcPowerFakeExecutor) ActiveCount() int              { return 1 }

func (f *bmcPowerFakeExecutor) lastCall(t *testing.T) bmcPowerCall {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	// 忽略异步验证发出的 bmc_power_state 探测调用，只返回 bmc_power 派发调用。
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i].Action == "bmc_power" {
			return f.calls[i]
		}
	}
	t.Fatal("expected executor to be called with bmc_power")
	return bmcPowerCall{}
}

// newBMCPowerTestServer 构造带在线节点 n1 与注入 executor 的测试 Master。
func newBMCPowerTestServer(t *testing.T, exec master.CommandExecutor) (*httptest.Server, *bmcPowerFakeExecutor) {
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
	fake, _ := exec.(*bmcPowerFakeExecutor)
	srv := master.NewServerWithExecutor(master.Config{}, store, hub, exec, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, fake
}

func postBMCPower(t *testing.T, ts *httptest.Server, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json", bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatalf("POST /api/v1/bmc/power: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func decodeBMCPowerError(t *testing.T, resp *http.Response) string {
	t.Helper()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode error body %q: %v", string(raw), err)
	}
	msg, _ := out["error"].(string)
	return msg
}

// waitBMCPowerTerminal 轮询 GET /api/v1/bmc/operations/{id} 直到操作进入终态
// （verified/timed_out/indeterminate/waiting_agent），消除验证 goroutine 与后续
// 派发之间的竞态。resp 需携带 operation_id。
func waitBMCPowerTerminal(t *testing.T, ts *httptest.Server, opID string) protocol.BmcOperationInspect {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var got protocol.BmcOperationInspect
	for time.Now().Before(deadline) {
		resp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
		if err != nil {
			t.Fatalf("get operation: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("decode operation %q: %v", string(raw), err)
		}
		switch got.VerificationStatus {
		case "verified", "timed_out", "indeterminate", "waiting_agent":
			return got
		}
		time.Sleep(200 * time.Millisecond)
	}
	return got
}

// waitBMCPowerOpID 从 power 响应体解析 operation_id 并等待其进入终态。
func waitBMCPowerOpID(t *testing.T, ts *httptest.Server, resp *http.Response) {
	t.Helper()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return
	}
	opID, _ := out["operation_id"].(string)
	if opID == "" {
		return
	}
	waitBMCPowerTerminal(t, ts, opID)
}

// TestBMCPowerValidation 覆盖参数校验与 confirm 安全门槛：非法 IP、非法 operation、
// off/cycle 缺 confirm 均回 400 且不触碰 executor。
func TestBMCPowerValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
		sub  string
	}{
		{"invalid target ip", `{"target_ip":"not-an-ip","operation":"on"}`, "target_ip"},
		{"empty target ip", `{"target_ip":"","operation":"on"}`, "target_ip"},
		{"unsupported operation", `{"target_ip":"10.0.0.9","operation":"reboot"}`, "operation"},
		{"off without confirm", `{"target_ip":"10.0.0.9","operation":"off"}`, "confirm"},
		{"cycle without confirm", `{"target_ip":"10.0.0.9","operation":"cycle","confirm":false}`, "confirm"},
		{"malformed json", `{`, "格式无效"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := &bmcPowerFakeExecutor{}
			ts, _ := newBMCPowerTestServer(t, fake)
			resp := postBMCPower(t, ts, c.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("expected 400 for %s, got %d", c.name, resp.StatusCode)
			}
			if msg := decodeBMCPowerError(t, resp); !strings.Contains(msg, c.sub) {
				t.Fatalf("expected error containing %q, got %q", c.sub, msg)
			}
			fake.mu.Lock()
			calls := len(fake.calls)
			fake.mu.Unlock()
			if calls != 0 {
				t.Fatalf("expected executor untouched for %s, got %d calls", c.name, calls)
			}
		})
	}
}

// TestBMCPowerProxyForward 覆盖成功链路：on 直接下发；off/cycle 带 confirm 经代理转发，
// 断言 action=bmc_power、嵌套 params 内容以及节点选择。
func TestBMCPowerProxyForward(t *testing.T) {
	fake := &bmcPowerFakeExecutor{}
	ts, _ := newBMCPowerTestServer(t, fake)

	resp := postBMCPower(t, ts, `{"target_ip":"10.0.0.9","username":"admin","password":"secret","operation":"on"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for on, got %d", resp.StatusCode)
	}
	onBody, _ := io.ReadAll(resp.Body)
	var onResp map[string]any
	_ = json.Unmarshal(onBody, &onResp)
	onOpID, _ := onResp["operation_id"].(string)
	call := fake.lastCall(t)
	if call.Action != "bmc_power" || call.NodeID != "n1" {
		t.Fatalf("unexpected dispatch: %+v", call)
	}
	nested, ok := call.Params["bmc_power_request"].(map[string]any)
	if !ok {
		t.Fatalf("expected nested bmc_power_request params, got %+v", call.Params)
	}
	if nested["target_ip"] != "10.0.0.9" || nested["operation"] != "on" ||
		nested["username"] != "admin" || nested["password"] != "secret" {
		t.Fatalf("unexpected nested params: %+v", nested)
	}

	// off + confirm:true 应放行。等待 on 操作进入终态以释放每 IP 操作锁。
	if onOpID != "" {
		waitBMCPowerTerminal(t, ts, onOpID)
	}
	resp = postBMCPower(t, ts, `{"target_ip":"10.0.0.9","operation":"off","confirm":true}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for confirmed off, got %d: %s", resp.StatusCode, decodeBMCPowerError(t, resp))
	}
	call = fake.lastCall(t)
	nested = call.Params["bmc_power_request"].(map[string]any)
	if nested["operation"] != "off" || nested["confirm"] != true {
		t.Fatalf("unexpected off params: %+v", nested)
	}
}

// TestBMCPowerCredentialResolution 覆盖凭据解析路径：未传凭据时自动继承已存
// default/custom 凭据；显式传用户名时仅补密码。
func TestBMCPowerCredentialResolution(t *testing.T) {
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
	fake := &bmcPowerFakeExecutor{}
	srv := master.NewServerWithExecutor(master.Config{}, store, hub, fake, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 保存 default 凭据后，power 请求未传凭据应自动继承。
	credReq, err := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/bmc/credentials",
		strings.NewReader(`{"scope":"default","username":"root","password":"calvin"}`))
	if err != nil {
		t.Fatalf("new PUT request: %v", err)
	}
	credReq.Header.Set("Content-Type", "application/json")
	credResp, err := http.DefaultClient.Do(credReq)
	if err != nil {
		t.Fatalf("PUT credentials: %v", err)
	}
	_ = credResp.Body.Close()
	if credResp.StatusCode != http.StatusOK {
		t.Fatalf("expected credential save 200, got %d", credResp.StatusCode)
	}

	resp := postBMCPower(t, ts, `{"target_ip":"10.0.0.9","operation":"on"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	waitBMCPowerOpID(t, ts, resp)
	call := fake.lastCall(t)
	nested := call.Params["bmc_power_request"].(map[string]any)
	if nested["username"] != "root" || nested["password"] != "calvin" {
		t.Fatalf("expected default credential inheritance, got %+v", nested)
	}

	// 显式传与已存相同的用户名、缺密码时也应补齐密码。
	resp = postBMCPower(t, ts, `{"target_ip":"10.0.0.9","username":"root","operation":"on"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	waitBMCPowerOpID(t, ts, resp)
	call = fake.lastCall(t)
	nested = call.Params["bmc_power_request"].(map[string]any)
	if nested["username"] != "root" || nested["password"] != "calvin" {
		t.Fatalf("expected password backfill, got %+v", nested)
	}

	// 显式传全新用户名时不注入已存密码。
	resp = postBMCPower(t, ts, `{"target_ip":"10.0.0.9","username":"other","password":"pw1","operation":"on"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	waitBMCPowerOpID(t, ts, resp)
	call = fake.lastCall(t)
	nested = call.Params["bmc_power_request"].(map[string]any)
	if nested["username"] != "other" || nested["password"] != "pw1" {
		t.Fatalf("expected explicit credentials passthrough, got %+v", nested)
	}
}

// TestBMCPowerProxyErrors 覆盖代理链路失败语义：传输层失败与 Agent 执行失败均回 502。
func TestBMCPowerProxyErrors(t *testing.T) {
	t.Run("transport failure returns 502", func(t *testing.T) {
		fake := &bmcPowerFakeExecutor{transport: true}
		ts, _ := newBMCPowerTestServer(t, fake)
		resp := postBMCPower(t, ts, `{"target_ip":"10.0.0.9","operation":"on"}`)
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("expected 502 for transport failure, got %d", resp.StatusCode)
		}
	})

	t.Run("agent failure returns 502", func(t *testing.T) {
		fake := &bmcPowerFakeExecutor{agentFail: "Redfish 认证失败 (HTTP 401)：请检查 BMC 用户名/密码"}
		ts, _ := newBMCPowerTestServer(t, fake)
		resp := postBMCPower(t, ts, `{"target_ip":"10.0.0.9","operation":"on"}`)
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("expected 502 for agent failure, got %d", resp.StatusCode)
		}
		msg := decodeBMCPowerError(t, resp)
		if !strings.Contains(msg, "401") {
			t.Fatalf("expected agent error passthrough, got %q", msg)
		}
	})
}

// TestBMCPowerAcquireRejectedAfterClose: P1-04——Server 关闭（cancelAll 置 closed）
// 后 acquire 必须拒绝受理新操作（ErrVerifierClosed），且绝不派发任何物理 BMC 指令。
// 直接走管理器 API（BmcAcquireForTest 与 HTTP handler 完全相同的受理路径）：
// 关闭前 acquire 成功并派发，关闭后再 acquire 必须被拒。
func TestBMCPowerAcquireRejectedAfterClose(t *testing.T) {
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
	fake := &bmcPowerFakeExecutor{}
	hub := master.NewHub(store, log.New(io.Discard, "", 0))
	srv := master.NewServerWithExecutor(master.Config{}, store, hub, fake, log.New(io.Discard, "", 0))

	// 关闭前 acquire 成功（无冲突、无错误）。
	opID, _, conflict, acquireErr := srv.BmcAcquireForTest("10.0.0.9", "on", "admin", "s3cret")
	if acquireErr != nil {
		t.Fatalf("unexpected acquire error before close: %v", acquireErr)
	}
	if conflict {
		t.Fatal("unexpected conflict before close")
	}
	if opID == "" {
		t.Fatal("expected non-empty operation id before close")
	}
	// 标记派发，启动验证 worker（probeState On => 立即 verified）。
	srv.BmcMarkDispatchedForTest(opID, "n1", "On", "")

	// 等待验证 worker 收敛（verified）——用 mgr 内部 API 避免 HTTP 轮询死锁。
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if st := srv.BmcOperationStatusForTest(opID); st == "verified" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if st := srv.BmcOperationStatusForTest(opID); st != "verified" {
		t.Fatalf("expected verified before close, got %q", st)
	}

	// 关闭 Server：cancelAll 置 closed 并等待全部验证 goroutine 退出。
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 关闭后 acquire 必须被拒（ErrVerifierClosed），绝不派发任何物理 BMC 指令。
	_, _, conflict, acquireErr = srv.BmcAcquireForTest("10.0.0.9", "on", "admin", "s3cret")
	if acquireErr == nil {
		t.Fatal("expected ErrVerifierClosed from acquire after close")
	}
	if conflict {
		t.Fatal("unexpected conflict from acquire after close")
	}
	// 确认没有新的 bmc_power 派发（acquire 本身不派发，这里断言 executor 只被
	// 验证探测调用过，没有额外的 bmc_power）。
	fake.mu.Lock()
	powerCalls := 0
	for _, c := range fake.calls {
		if c.Action == "bmc_power" {
			powerCalls++
		}
	}
	fake.mu.Unlock()
	if powerCalls != 0 {
		t.Fatalf("expected 0 bmc_power dispatches (acquire-only test), got %d", powerCalls)
	}
}
