package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// TestBMCPowerRegistration verifies command_bmc.go plugs bmc_power into the shared
// registry without touching commands.go, with the 30s timeout override.
func TestBMCPowerRegistration(t *testing.T) {
	if _, ok := lookupCommand("bmc_power"); !ok {
		t.Fatal("action bmc_power not registered")
	}
	if got := commandTimeoutFor("bmc_power"); got != 30*time.Second {
		t.Fatalf("expected 30s timeout for bmc_power, got %v", got)
	}
	if _, ok := lookupCommand("bmc_power_state"); !ok {
		t.Fatal("action bmc_power_state not registered")
	}
	if got := commandTimeoutFor("bmc_power_state"); got != 25*time.Second {
		t.Fatalf("expected 25s timeout for bmc_power_state, got %v", got)
	}
}

// TestHandleBMCPowerValidation covers parameter parsing and error semantics:
// missing target_ip / unsupported operation surface as OK=false with the raw
// ResetRedfishPower message (no panic, no network needed for these paths).
func TestHandleBMCPowerValidation(t *testing.T) {
	cases := []struct {
		name    string
		params  map[string]any
		wantSub string
	}{
		{
			name:    "empty target ip",
			params:  map[string]any{"target_ip": "", "operation": "on"},
			wantSub: "目标 IP",
		},
		{
			name:    "unsupported operation",
			params:  map[string]any{"target_ip": "127.0.0.1:1", "operation": "reboot"},
			wantSub: "不支持的电源操作",
		},
		{
			name: "nested bmc_power_request payload",
			params: map[string]any{"bmc_power_request": map[string]any{
				"target_ip": "", "operation": "toggle",
			}},
			wantSub: "不支持的电源操作",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp := handleBMCPower(context.Background(), protocol.CommandRequest{
				Action: "bmc_power",
				Params: c.params,
			}, &CommandContext{})
			if resp.OK {
				t.Fatalf("expected failure for %s, got %+v", c.name, resp)
			}
			if !strings.Contains(resp.Error, c.wantSub) {
				t.Fatalf("expected error containing %q, got %q", c.wantSub, resp.Error)
			}
		})
	}
}

// TestHandleBMCPowerStateValidation covers bmc_power_state param parsing: missing
// target_ip surfaces as OK=false with the raw message (no network for these paths).
func TestHandleBMCPowerStateValidation(t *testing.T) {
	cases := []struct {
		name    string
		params  map[string]any
		wantSub string
	}{
		{
			name:    "empty target ip",
			params:  map[string]any{"target_ip": ""},
			wantSub: "target_ip",
		},
		{
			name: "nested bmc_power_state_request payload",
			params: map[string]any{"bmc_power_state_request": map[string]any{
				"target_ip": "",
			}},
			wantSub: "target_ip",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp := handleBMCPowerState(context.Background(), protocol.CommandRequest{
				Action: "bmc_power_state",
				Params: c.params,
			}, &CommandContext{})
			if resp.OK {
				t.Fatalf("expected failure for %s, got %+v", c.name, resp)
			}
			if !strings.Contains(resp.Error, c.wantSub) {
				t.Fatalf("expected error containing %q, got %q", c.wantSub, resp.Error)
			}
		})
	}
}
