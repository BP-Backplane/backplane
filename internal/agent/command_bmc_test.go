package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

// TestHandleBMCPowerStateContract asserts the serialized Data["bmc_power_state"]
// payload matches protocol.BmcPowerStateResult field-for-field (the contract
// Master bmc_verification.go decodes): target_ip/power_state/system_id/
// observed_at_unix/verified, with system_id pinning honoured.
func TestHandleBMCPowerStateContract(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/redfish/v1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"RedfishVersion": "1.6.0",
				"Systems":        map[string]any{"@odata.id": "/redfish/v1/Systems"},
			})
		case "/redfish/v1/Systems":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Members": []any{map[string]any{"@odata.id": "/redfish/v1/Systems/1"}},
			})
		case "/redfish/v1/Systems/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":         "1",
				"PowerState": "On",
				"Status":     map[string]any{"Health": "OK"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	resp := handleBMCPowerState(context.Background(), protocol.CommandRequest{
		Action: "bmc_power_state",
		Params: map[string]any{
			"target_ip": ts.Listener.Addr().String(),
			"username":  "admin",
			"password":  "pw",
			"system_id": "1",
		},
	}, &CommandContext{})
	if !resp.OK {
		t.Fatalf("expected OK, got %+v", resp)
	}
	raw, err := json.Marshal(resp.Data["bmc_power_state"])
	if err != nil {
		t.Fatalf("marshal data: %v", err)
	}
	var out protocol.BmcPowerStateResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal data: %v", err)
	}
	if out.TargetIP != ts.Listener.Addr().String() {
		t.Fatalf("expected target_ip %q, got %q", ts.Listener.Addr().String(), out.TargetIP)
	}
	if out.PowerState != "On" || out.SystemID != "1" || out.Health != "OK" {
		t.Fatalf("unexpected result: %+v", out)
	}
	if out.ObservedAtUnix <= 0 || !out.Verified {
		t.Fatalf("expected fresh verified observation, got %+v", out)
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
