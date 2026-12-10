package master

// runtime_control 审计埋点与超时分支的内部（同包）测试：
//   - 成功（start/stop/restart 三枚举各一）：status=success、Target="engine:instance"、
//     summary 含 target 与 op、detail 仅白名单字段 engine/op/instance；
//   - Agent 返回 OK:false：status=failed 且 detail.error_kind=agent_error（原始错误文案绝不入审计）；
//   - 传输失败（executor 返回 error → 502 提前 return 路径）：status=failed 且 error_kind=exec_error；
//   - 红线回归：请求 params 里塞入 password/cmd 等敏感/未知字段，断言绝不出现在
//     任何 runtime 审计记录的 target/summary/detail 中；
//   - 非法 engine/op/instance（如 rm 动作、- 开头实例 ID）：Target 回 "unknown"，原文绝不入 target；
//   - 契约冻结：runtime_list 与 runtime_logs 只读，执行后审计记录条数为 0。

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// ---------------- 测试夹具（不复用 server_audit_test.go 的 auditFakeExec，自备独立假执行器） ----------------

// runtimeFakeExec 可编程假执行器：runtimeControlResp 非 nil 时 runtime_control 返回该响应；
// runtimeControlErr 非 nil 时 runtime_control 返回传输错误；runtimeOtherErr 非 nil 时其余
// action 返回该传输错误（供只读契约断言）；否则一律 OK。
type runtimeFakeExec struct {
	runtimeControlResp *protocol.CommandResponse
	runtimeControlErr  error
	runtimeOtherErr    error
	lastAction         string
}

func (f *runtimeFakeExec) ExecuteCommand(ctx context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	f.lastAction = req.Action
	if req.Action == protocol.ActionRuntimeControl {
		if f.runtimeControlErr != nil {
			return nil, f.runtimeControlErr
		}
		if f.runtimeControlResp != nil {
			return f.runtimeControlResp, nil
		}
	} else if f.runtimeOtherErr != nil {
		return nil, f.runtimeOtherErr
	}
	return &protocol.CommandResponse{OK: true, Output: "ok " + req.Action}, nil
}
func (f *runtimeFakeExec) HasSession(nodeID string) bool { return true }
func (f *runtimeFakeExec) ActiveCount() int              { return 1 }

// runtimeAuditSetup 构造注入 runtimeFakeExec 的测试 Server（复用同包 auditDo/auditListEvents 夹具）。
func runtimeAuditSetup(t *testing.T, fake *runtimeFakeExec) (*httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	var logBuf auditLogBuf
	testLog := log.New(&logBuf, "", log.LstdFlags)
	hub := NewHub(store, testLog)
	t.Cleanup(hub.CloseAll)
	if _, err := store.EnsureInitialToken("bp_runtime_seed", false); err != nil {
		t.Fatalf("EnsureInitialToken: %v", err)
	}
	// DataDir 置空避免 FileStore 与 Server 争用同一 state 文件锁；审计为纯内存模式。
	srv := NewServerWithExecutor(Config{}, store, hub, fake, testLog)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = srv.Close() })
	nodeID := auditSeedNode(t, ts, "bp_runtime_seed", "runtime-audit-host")
	return ts, nodeID
}

// ---------------- 断言 helper ----------------

// runtimePostCommand 执行节点 command（返回状态码与原始 body）。
func runtimePostCommand(t *testing.T, ts *httptest.Server, nodeID, action string, params map[string]any) (*http.Response, []byte) {
	t.Helper()
	return auditDo(t, ts, "POST", "/api/v1/nodes/"+nodeID+"/command", map[string]any{
		"action": action,
		"params": params,
	}, nil)
}

// runtimeAssertNoLeak 红线断言：敏感/未知原文绝不出现在 target/summary/detail（任意值或任意键）。
func runtimeAssertNoLeak(t *testing.T, ev AuditEvent, forbidden ...string) {
	t.Helper()
	for _, bad := range forbidden {
		if ev.Target == bad {
			t.Fatalf("audit target leaked forbidden value %q", bad)
		}
		if ev.Summary == bad {
			t.Fatalf("audit summary leaked forbidden value %q", bad)
		}
		for k, v := range ev.Detail {
			if k == bad || v == bad {
				t.Fatalf("audit detail leaked forbidden value %q (key=%s)", bad, k)
			}
		}
	}
}

// ---------------- 测试 ----------------

func TestRuntimeControlAuditSuccessThreeOps(t *testing.T) {
	fake := &runtimeFakeExec{
		runtimeControlResp: &protocol.CommandResponse{
			OK: true,
			Data: map[string]any{"runtime_control": protocol.RuntimeControlResult{
				Engine: "docker", Op: "start", Instance: "nginx-prod", OK: true,
			}},
		},
	}
	ts, nodeID := runtimeAuditSetup(t, fake)

	// start/stop/restart 三枚举各执行一次（params 塞入敏感/未知字段做泄露回归）。
	ops := []string{protocol.RuntimeOpStart, protocol.RuntimeOpStop, protocol.RuntimeOpRestart}
	for _, op := range ops {
		resp, raw := runtimePostCommand(t, ts, nodeID, protocol.ActionRuntimeControl, map[string]any{
			"engine":   "docker",
			"op":       op,
			"instance": "nginx-prod",
			"password": "sup3r-s3cret",
			"cmd":      "rm -rf /var",
			"exec":     "shell",
			"api_key":  "sk-leak-me",
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("op=%s: expect 200 got %d body=%s", op, resp.StatusCode, string(raw))
		}
	}

	out := auditListEvents(t, ts, "category=runtime")
	if out.Total != 3 {
		t.Fatalf("expect 3 runtime audit events, got %d", out.Total)
	}
	for _, ev := range out.Events {
		if ev.Category != AuditCategoryRuntime {
			t.Fatalf("category mismatch: %s", ev.Category)
		}
		if ev.Status != AuditStatusSuccess {
			t.Fatalf("op=%s: expect status=success got %s detail=%v", ev.Detail["op"], ev.Status, ev.Detail)
		}
		if ev.Target != "docker:nginx-prod" {
			t.Fatalf("target mismatch: %q", ev.Target)
		}
		switch ev.Detail["op"] {
		case protocol.RuntimeOpStart, protocol.RuntimeOpStop, protocol.RuntimeOpRestart:
		default:
			t.Fatalf("unexpected op in audit: %q", ev.Detail["op"])
		}
		if ev.Detail["engine"] != "docker" || ev.Detail["instance"] != "nginx-prod" {
			t.Fatalf("detail whitelist fields mismatch: %v", ev.Detail)
		}
		// detail 仅白名单三字段（成功路径无 error_kind）。
		if len(ev.Detail) != 3 {
			t.Fatalf("detail should contain only engine/op/instance, got %v", ev.Detail)
		}
		if _, hasEK := ev.Detail["error_kind"]; hasEK {
			t.Fatalf("success path must not carry error_kind: %v", ev.Detail)
		}
		runtimeAssertNoLeak(t, ev, "sup3r-s3cret", "rm -rf /var", "sk-leak-me")
	}

	// 每条记录 Target 形如 docker:nginx-prod，summary 含各自 op（三枚举全覆盖，
	// 不断言倒序稳定性——同秒事件间无严格先后保证）。
	seenOps := map[string]bool{}
	for _, ev := range out.Events {
		if ev.Target != "docker:nginx-prod" {
			t.Fatalf("target mismatch: %q", ev.Target)
		}
		if !strings.Contains(ev.Summary, ev.Detail["op"]) {
			t.Fatalf("summary should mention op %q: %q", ev.Detail["op"], ev.Summary)
		}
		seenOps[ev.Detail["op"]] = true
	}
	for _, op := range ops {
		if !seenOps[op] {
			t.Fatalf("missing audited op %q", op)
		}
	}
}

func TestRuntimeControlAuditAgentFailure(t *testing.T) {
	fake := &runtimeFakeExec{
		runtimeControlResp: &protocol.CommandResponse{
			OK:    false,
			Error: "docker stop nginx-prod 失败：权限被拒绝",
		},
	}
	ts, nodeID := runtimeAuditSetup(t, fake)

	resp, raw := runtimePostCommand(t, ts, nodeID, protocol.ActionRuntimeControl, map[string]any{
		"engine":   "docker",
		"op":       "stop",
		"instance": "nginx-prod",
		"password": "top-secret-pw",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expect 200 got %d body=%s", resp.StatusCode, string(raw))
	}

	out := auditListEvents(t, ts, "category=runtime")
	if out.Total != 1 || len(out.Events) != 1 {
		t.Fatalf("expect 1 runtime audit event, got %+v", out)
	}
	ev := out.Events[0]
	if ev.Status != AuditStatusFailed {
		t.Fatalf("expect status=failed got %s", ev.Status)
	}
	if ev.Target != "docker:nginx-prod" {
		t.Fatalf("target mismatch: %q", ev.Target)
	}
	if ev.Detail["error_kind"] != "agent_error" {
		t.Fatalf("expect error_kind=agent_error got %q (detail=%v)", ev.Detail["error_kind"], ev.Detail)
	}
	if len(ev.Detail) != 4 { // engine/op/instance/error_kind
		t.Fatalf("detail should contain engine/op/instance/error_kind only, got %v", ev.Detail)
	}
	// 红线：Agent 原始错误文案与密码绝不入审计。
	runtimeAssertNoLeak(t, ev, "top-secret-pw", "docker stop nginx-prod 失败：权限被拒绝")
	for _, v := range ev.Detail {
		if v == "docker stop nginx-prod 失败：权限被拒绝" {
			t.Fatalf("agent error text leaked into detail")
		}
	}
}

func TestRuntimeControlAuditTransportFailure502(t *testing.T) {
	transportErr := fmt.Errorf("yamux stream broken: connection reset by peer")
	fake := &runtimeFakeExec{runtimeControlErr: transportErr}
	ts, nodeID := runtimeAuditSetup(t, fake)

	resp, _ := runtimePostCommand(t, ts, nodeID, protocol.ActionRuntimeControl, map[string]any{
		"engine":   "podman",
		"op":       "restart",
		"instance": "web-01",
		"password": "leak-check",
	})
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expect 502 got %d", resp.StatusCode)
	}

	out := auditListEvents(t, ts, "category=runtime")
	if out.Total != 1 || len(out.Events) != 1 {
		t.Fatalf("expect 1 runtime audit event on 502 path, got %+v", out)
	}
	ev := out.Events[0]
	if ev.Status != AuditStatusFailed {
		t.Fatalf("expect status=failed got %s", ev.Status)
	}
	if ev.Detail["error_kind"] != "exec_error" {
		t.Fatalf("expect error_kind=exec_error got %q", ev.Detail["error_kind"])
	}
	if ev.Target != "podman:web-01" {
		t.Fatalf("target mismatch: %q", ev.Target)
	}
	if len(ev.Detail) != 4 {
		t.Fatalf("detail should contain engine/op/instance/error_kind only, got %v", ev.Detail)
	}
	// 红线：原始传输错误文案与密码绝不入审计。
	runtimeAssertNoLeak(t, ev, "leak-check", "yamux stream broken: connection reset by peer")
}

func TestRuntimeControlAuditInvalidFieldsNoRawTarget(t *testing.T) {
	fake := &runtimeFakeExec{}
	ts, nodeID := runtimeAuditSetup(t, fake)

	// rm 属高危动作（ValidateRuntimeOp 拒绝）；实例 ID 以 "-" 开头亦非法（防选项注入）。
	resp, _ := runtimePostCommand(t, ts, nodeID, protocol.ActionRuntimeControl, map[string]any{
		"engine":   "rm",
		"op":       "rm",
		"instance": "-rf /",
		"password": "pw-not-here",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expect 200 got %d", resp.StatusCode)
	}

	out := auditListEvents(t, ts, "category=runtime")
	if out.Total != 1 || len(out.Events) != 1 {
		t.Fatalf("expect 1 runtime audit event, got %+v", out)
	}
	ev := out.Events[0]
	if ev.Target != "unknown" {
		t.Fatalf("invalid fields must not raw-echo into target, got %q", ev.Target)
	}
	// 红线：密码绝不入审计；高危 op 字面量绝不入 target/summary。
	// 注：engine/op/instance 属审计白名单字段（与 service 埋点记 unit/operation 同风格），
	// 原始非法值会出现在 detail 对应键中——但 Target 已回 "unknown"，绝不拼接原文。
	runtimeAssertNoLeak(t, ev, "pw-not-here")
	if ev.Target == "rm" || ev.Target == "rm:rm" || strings.Contains(ev.Target, "-") {
		t.Fatalf("target echoed invalid values: %q", ev.Target)
	}
	if strings.Contains(ev.Summary, "rm") || strings.Contains(ev.Summary, "-") {
		t.Fatalf("summary echoed invalid op: %q", ev.Summary)
	}
	if ev.Detail["op"] != "rm" || ev.Detail["engine"] != "rm" || ev.Detail["instance"] != "-rf /" {
		t.Fatalf("whitelist detail fields should preserve raw values for forensics: %v", ev.Detail)
	}
}

func TestRuntimeListAndLogsNoAudit(t *testing.T) {
	// 只读契约冻结：runtime_list / runtime_logs 执行后审计记录条数为 0
	//（即便 executor 侧执行"成功"，也绝不产生任何审计事件）。
	fake := &runtimeFakeExec{}
	ts, nodeID := runtimeAuditSetup(t, fake)

	for _, action := range []string{protocol.ActionRuntimeList, protocol.ActionRuntimeLogs} {
		resp, raw := runtimePostCommand(t, ts, nodeID, action, map[string]any{
			"engine":    "docker",
			"container": "nginx-prod",
			"tail":      50,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: expect 200 got %d body=%s", action, resp.StatusCode, string(raw))
		}
		if fake.lastAction != action {
			t.Fatalf("executor saw action %q, want %q", fake.lastAction, action)
		}
	}

	out := auditListEvents(t, ts, "")
	if out.Total != 0 || len(out.Events) != 0 {
		t.Fatalf("runtime_list/runtime_logs are read-only: expect 0 audit events, got %+v", out)
	}
	out = auditListEvents(t, ts, "category=runtime")
	if out.Total != 0 {
		t.Fatalf("category=runtime must be empty after read-only actions, got %d", out.Total)
	}
	if nodeID == "" {
		t.Fatal("seed node id must not be empty")
	}
}
