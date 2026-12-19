package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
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
