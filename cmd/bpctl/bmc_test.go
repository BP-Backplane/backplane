package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// bmcDispatchOK 是 POST /api/v1/bmc/power 的成功派发响应。
const bmcDispatchOK = `{"ok":true,"via_node":"n1","output":"","operation_id":"op1","dispatch_status":"dispatched","verification_status":"requested"}`

func bmcPollJSON(verification, recovery, opID string) string {
	s := `{"operation_id":"` + opID + `","target_ip":"10.0.0.50","operation":"cycle","dispatch_status":"dispatched","verification_status":"` + verification + `","elapsed_ms":123`
	if recovery != "" {
		s += `,"agent_recovery":"` + recovery + `"`
	}
	s += `}`
	return s
}

func TestBmcPowerOnSinglePost(t *testing.T) {
	var posts int32
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			atomic.AddInt32(&posts, 1)
			if r.URL.Path != "/api/v1/bmc/power" {
				t.Errorf("path=%q", r.URL.Path)
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("body: %v", err)
			}
			if body["target_ip"] != "10.0.0.50" || body["operation"] != "on" {
				t.Errorf("body = %+v", body)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(bmcDispatchOK))
	})
	code, out, _ := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation on")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if atomic.LoadInt32(&posts) != 1 {
		t.Fatalf("posts=%d want exactly 1", posts)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc["operation_id"] != "op1" {
		t.Fatalf("doc=%q err=%v", out, err)
	}
}

// TestBmcPowerRejects307And308WithoutReplay 验证 307/308 重定向下电源 POST
// 恰好发出一次：共享客户端在 307/308 会重放 strings.Reader body 产生第二次
// POST（R12-P1-02）。禁止重定向后 3xx 作为显式派发失败退出非零。
func TestBmcPowerRejects307And308WithoutReplay(t *testing.T) {
	for _, status3xx := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(fmt.Sprintf("HTTP %d", status3xx), func(t *testing.T) {
			var posts, followups int32
			_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/api/v1/bmc/power" {
					atomic.AddInt32(&posts, 1)
					w.Header().Set("Location", "/api/v1/bmc/power-followup")
					w.WriteHeader(status3xx)
					return
				}
				if r.URL.Path == "/api/v1/bmc/power-followup" {
					atomic.AddInt32(&followups, 1)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(bmcDispatchOK))
			})
			code, _, errOut := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation on")
			if code == 0 {
				t.Fatalf("exit=0 want non-zero; stderr=%q", errOut)
			}
			if n := atomic.LoadInt32(&posts); n != 1 {
				t.Fatalf("posts=%d want exactly 1", n)
			}
			if n := atomic.LoadInt32(&followups); n != 0 {
				t.Fatalf("followup requests=%d want 0 (redirect must not be followed)", n)
			}
		})
	}
}

func TestBmcPowerInvalidArgs(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("server must not be hit")
	})
	for _, args := range []string{
		"--json bmc power --operation on",                                 // missing ip
		"--json bmc power --target-ip not-an-ip --operation on",           // bad ip
		"--json bmc power --target-ip 10.0.0.50 --operation reboot",       // bad op
		"--json bmc power --target-ip 10.0.0.50 --operation off",          // off needs confirm
		"--json bmc power --target-ip 10.0.0.50 --operation cycle",        // cycle needs confirm
		"--json bmc power --target-ip 10.0.0.50 --operation on extra-pos", // positional
	} {
		code, _, _ := runBpctl(t, srv, args)
		if code != 2 {
			t.Errorf("%s: exit=%d want 2", args, code)
		}
	}
}

func TestBmcPowerWaitCycleRecovered(t *testing.T) {
	var polls int32
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(bmcDispatchOK))
			return
		}
		n := atomic.AddInt32(&polls, 1)
		if n == 1 {
			_, _ = w.Write([]byte(bmcPollJSON("verifying", "", "op1")))
			return
		}
		_, _ = w.Write([]byte(bmcPollJSON("verified", "recovered", "op1")))
	})
	code, out, _ := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation cycle --confirm --wait --timeout 5s --interval 20ms")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc["verification_status"] != "verified" || doc["agent_recovery"] != "recovered" {
		t.Fatalf("doc=%q err=%v", out, err)
	}
	if atomic.LoadInt32(&polls) < 2 {
		t.Errorf("polls=%d want >=2", polls)
	}
}

func TestBmcPowerWaitCycleUnavailableExit3(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(bmcDispatchOK))
			return
		}
		_, _ = w.Write([]byte(bmcPollJSON("verified", "unavailable", "op1")))
	})
	code, _, _ := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation cycle --confirm --wait --timeout 5s --interval 20ms")
	if code != 3 {
		t.Fatalf("exit=%d", code)
	}
}

func TestBmcPowerWaitCycleLegacyServerNoRecovery(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(bmcDispatchOK))
			return
		}
		_, _ = w.Write([]byte(bmcPollJSON("verified", "", "op1")))
	})
	code, _, _ := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation cycle --confirm --wait --timeout 5s --interval 20ms")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
}

func TestBmcPowerWaitTerminalFailures(t *testing.T) {
	cases := []struct {
		verification, recovery string
		want                   int
	}{
		{"waiting_agent", "", 3},
		{"timed_out", "", 3},
		{"indeterminate", "", 3},
		{"dispatched", "waiting", -1}, // 继续轮询，下面用 timeout 验证
	}
	for _, tc := range cases {
		name := tc.verification + "/" + tc.recovery
		t.Run(name, func(t *testing.T) {
			_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					_, _ = w.Write([]byte(bmcDispatchOK))
					return
				}
				_, _ = w.Write([]byte(bmcPollJSON(tc.verification, tc.recovery, "op1")))
			})
			code, _, _ := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation cycle --confirm --wait --timeout 200ms --interval 20ms")
			want := tc.want
			if want == -1 {
				want = 4 // 轮询预算耗尽
			}
			if code != want {
				t.Fatalf("exit=%d want %d", code, want)
			}
		})
	}
}

func TestBmcPowerWaitUnknownStateExit1(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(bmcDispatchOK))
			return
		}
		_, _ = w.Write([]byte(bmcPollJSON("banana", "", "op1")))
	})
	code, _, _ := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation cycle --confirm --wait --timeout 5s --interval 20ms")
	if code != 1 {
		t.Fatalf("exit=%d", code)
	}
}

func TestBmcPowerWaitDispatchFailedExit1(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(bmcDispatchOK))
			return
		}
		_, _ = w.Write([]byte(`{"operation_id":"op1","target_ip":"10.0.0.50","operation":"cycle","dispatch_status":"failed","dispatch_error":"timeout","verification_status":"requested","elapsed_ms":5}`))
	})
	code, _, _ := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation cycle --confirm --wait --timeout 5s --interval 20ms")
	if code != 1 {
		t.Fatalf("exit=%d", code)
	}
}

func TestBmcPowerWaitIdentityMismatchExit1(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(bmcDispatchOK))
			return
		}
		_, _ = w.Write([]byte(bmcPollJSON("verified", "recovered", "other-op")))
	})
	code, _, _ := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation cycle --confirm --wait --timeout 5s --interval 20ms")
	if code != 1 {
		t.Fatalf("exit=%d", code)
	}
}

func TestBmcPowerWaitTimeoutExit4LastStatus(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(bmcDispatchOK))
			return
		}
		_, _ = w.Write([]byte(bmcPollJSON("verifying", "", "op1")))
	})
	code, out, _ := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation cycle --confirm --wait --timeout 200ms --interval 20ms")
	if code != 4 {
		t.Fatalf("exit=%d", code)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("timeout output must be one JSON doc: %q err=%v", out, err)
	}
	if doc["operation_id"] != "op1" || doc["verification_status"] != "verifying" {
		t.Errorf("last status doc = %+v", doc)
	}
}

func TestBmcPowerConflictExit1(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"operation in flight"}`))
	})
	code, _, errOut := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation cycle --confirm")
	if code != 1 {
		t.Fatalf("exit=%d err=%q", code, errOut)
	}
}

func TestBmcPowerDispatchFailureKeepsOperationID(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"ok":false,"error":"agent unreachable","operation_id":"op9","dispatch_status":"failed"}`))
	})
	code, _, errOut := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation on")
	if code != 1 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(errOut, "op9") {
		t.Errorf("stderr must carry operation_id for resume: %q", errOut)
	}
}

func TestBmcPowerPollAuthStopExit1(t *testing.T) {
	var polls int32
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(bmcDispatchOK))
			return
		}
		atomic.AddInt32(&polls, 1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"forbidden"}`))
	})
	code, _, _ := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation cycle --confirm --wait --timeout 5s --interval 20ms")
	if code != 1 {
		t.Fatalf("exit=%d", code)
	}
	if atomic.LoadInt32(&polls) != 1 {
		t.Errorf("403 must stop polling immediately, polls=%d", polls)
	}
}

func TestBmcOperationResume(t *testing.T) {
	var gotPath string
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"operation_id":"op1","verification_status":"verified","agent_recovery":"recovered"}`))
	})
	code, out, _ := runBpctl(t, srv, "--json bmc operation op1")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if gotPath != "/api/v1/bmc/operations/op1" {
		t.Errorf("path=%q", gotPath)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc["operation_id"] != "op1" {
		t.Fatalf("doc=%q err=%v", out, err)
	}
}

func TestBmcOperationMissingID(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("server must not be hit")
	})
	code, _, _ := runBpctl(t, srv, "--json bmc operation")
	if code != 2 {
		t.Fatalf("exit=%d", code)
	}
}

// TestBmcPowerWaitPerRequestBoundedByBudget 验证临近总预算发起的轮询请求
// 被剩余预算截断：总等待不超过 --timeout（历史缺陷：每次 GET 固定 30s 超时，
// 可在 deadline 后继续拖 ~30s）。
func TestBmcPowerWaitPerRequestBoundedByBudget(t *testing.T) {
	var polls int32
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(bmcDispatchOK))
			return
		}
		n := atomic.AddInt32(&polls, 1)
		if n == 1 {
			_, _ = w.Write([]byte(bmcPollJSON("verifying", "", "op1")))
			return
		}
		// 第二次轮询故意挂起远超剩余预算（~200ms）：客户端必须在预算内放弃。
		time.Sleep(800 * time.Millisecond)
		_, _ = w.Write([]byte(bmcPollJSON("verifying", "", "op1")))
	})
	start := time.Now()
	code, out, _ := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation cycle --confirm --wait --timeout 300ms --interval 100ms")
	elapsed := time.Since(start)
	if code != 4 {
		t.Fatalf("exit=%d elapsed=%v want 4", code, elapsed)
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("elapsed=%v: per-request timeout not bounded by remaining budget (timeout=300ms)", elapsed)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc["verification_status"] != "verifying" {
		t.Fatalf("timeout doc=%q err=%v", out, err)
	}
}

// TestBmcPowerWaitUnknownAgentRecoveryExit1 验证 verified/cycle 携带未知非空
// agent_recovery 是协议错误（退出 1），不得落入旧服务器仅物理验证成功分支。
func TestBmcPowerWaitUnknownAgentRecoveryExit1(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(bmcDispatchOK))
			return
		}
		_, _ = w.Write([]byte(bmcPollJSON("verified", "banana", "op1")))
	})
	code, _, errOut := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation cycle --confirm --wait --timeout 5s --interval 20ms")
	if code != 1 {
		t.Fatalf("exit=%d want 1; stderr=%q", code, errOut)
	}
	if !strings.Contains(errOut, "agent_recovery") {
		t.Errorf("stderr must mention agent_recovery: %q", errOut)
	}
}

// TestBmcPowerWaitTransientStatusRetries 验证 5xx（及 408/429）瞬时失败在预算内重试。
func TestBmcPowerWaitTransientStatusRetries(t *testing.T) {
	var polls int32
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(bmcDispatchOK))
			return
		}
		n := atomic.AddInt32(&polls, 1)
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"busy"}`))
			return
		}
		_, _ = w.Write([]byte(bmcPollJSON("verified", "recovered", "op1")))
	})
	code, out, _ := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation cycle --confirm --wait --timeout 5s --interval 20ms")
	if code != 0 {
		t.Fatalf("exit=%d want 0", code)
	}
	if atomic.LoadInt32(&polls) != 2 {
		t.Errorf("polls=%d want 2 (503 retried once)", polls)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc["agent_recovery"] != "recovered" {
		t.Fatalf("doc=%q err=%v", out, err)
	}
}

// TestBmcPowerWaitNonTransientStatusExit1 验证非瞬时 4xx（如 400）立即停止，
// 不进入预算内重试。
func TestBmcPowerWaitNonTransientStatusExit1(t *testing.T) {
	var polls int32
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(bmcDispatchOK))
			return
		}
		atomic.AddInt32(&polls, 1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"bad operation id"}`))
	})
	code, _, _ := runBpctl(t, srv, "--json bmc power --target-ip 10.0.0.50 --operation cycle --confirm --wait --timeout 5s --interval 20ms")
	if code != 1 {
		t.Fatalf("exit=%d want 1", code)
	}
	if atomic.LoadInt32(&polls) != 1 {
		t.Errorf("polls=%d want exactly 1 (non-transient 4xx must not retry)", polls)
	}
}
