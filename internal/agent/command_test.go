package agent

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// TestCommandRegistryCoverage verifies the refactor kept every action from the
// legacy executeCommand switch registered, with per-action timeouts intact.
func TestCommandRegistryCoverage(t *testing.T) {
	want := map[string]time.Duration{
		"chassis_identify":    15 * time.Second,
		"dmesg_errors":        15 * time.Second,
		"dmesg_logs":          30 * time.Second,
		"self_refresh":        15 * time.Second,
		"probe_redfish":       70 * time.Second,
		"probe_snmp":          70 * time.Second,
		"services_snapshot":   15 * time.Second,
		"service_logs":        15 * time.Second,
		"service_control":     15 * time.Second,
		"service_unit_read":   15 * time.Second,
		"service_unit_verify": 15 * time.Second,
		"service_unit_save":   15 * time.Second,
		"apt_sources_list":    15 * time.Second,
		"apt_sources_save":    120 * time.Second,
		"apt_sources_delete":  15 * time.Second,
		"apt_mirror_preview":  15 * time.Second,
		"apt_mirror_apply":    120 * time.Second,
		"apt_update":          120 * time.Second,
	}
	for action, wantTimeout := range want {
		if _, ok := lookupCommand(action); !ok {
			t.Errorf("action %q not registered", action)
		}
		if got := commandTimeoutFor(action); got != wantTimeout {
			t.Errorf("action %q timeout = %v, want %v", action, got, wantTimeout)
		}
	}
}

// TestCommandDispatchUnknownAction verifies unregistered actions still yield the
// legacy "未知的指令动作" error.
func TestCommandDispatchUnknownAction(t *testing.T) {
	c := &Client{}
	resp := c.executeCommand(context.Background(), protocol.CommandRequest{Action: "no_such_action"}, nil, nil, &sync.Mutex{})
	if resp.OK || !strings.Contains(resp.Error, "未知的指令动作") || !strings.Contains(resp.Error, "no_such_action") {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

// TestCommandRegistryRegistration verifies later modules can plug in via
// registerCommand without touching commands.go.
func TestCommandRegistryRegistration(t *testing.T) {
	const probeAction = "test_probe_action"
	c := &Client{}
	var seenReq protocol.CommandRequest
	var seenCreds *Credentials
	handler := func(ctx context.Context, req protocol.CommandRequest, cctx *CommandContext) protocol.CommandResponse {
		seenReq = req
		seenCreds = cctx.Creds
		if cctx.Client != c {
			t.Error("CommandContext.Client mismatch")
		}
		return protocol.CommandResponse{OK: true, Output: "test-ok"}
	}
	registerCommand(probeAction, handler)
	defer unregisterCommand(probeAction)

	creds := &Credentials{NodeID: "node-42"}
	resp := c.executeCommand(context.Background(), protocol.CommandRequest{Action: probeAction, Params: map[string]any{"k": "v"}}, creds, nil, &sync.Mutex{})
	if !resp.OK || resp.Output != "test-ok" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if seenReq.Action != probeAction || seenReq.Params["k"] != "v" || seenCreds != creds {
		t.Fatalf("handler did not receive request: %+v (creds %+v)", seenReq, seenCreds)
	}
}

// TestServiceActionsUnsupportedOffLinux verifies non-Linux builds get the
// explicit unsupported error for every service action, while Linux keeps the
// real (exec-based) handlers.
func TestServiceActionsUnsupportedOffLinux(t *testing.T) {
	svcActions := []string{"services_snapshot", "service_control", "service_logs", "service_unit_read", "service_unit_save", "service_unit_verify"}
	c := &Client{}
	for _, action := range svcActions {
		resp := c.executeCommand(context.Background(), protocol.CommandRequest{Action: action}, nil, nil, &sync.Mutex{})
		if runtime.GOOS == "linux" {
			// On Linux the real handlers run; we only assert they exist and are not the stub.
			if strings.Contains(resp.Error, "当前平台暂不支持") {
				t.Errorf("action %q unexpectedly returns unsupported stub on linux", action)
			}
			continue
		}
		if resp.OK || resp.Error != "当前平台暂不支持（"+action+" on "+runtime.GOOS+"）" {
			t.Errorf("action %q on %s: unexpected response %+v", action, runtime.GOOS, resp)
		}
	}
}
