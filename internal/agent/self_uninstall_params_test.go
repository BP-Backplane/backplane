package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestBoolParam(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params map[string]any
		key    string
		def    bool
		want   bool
	}{
		{name: "nil params", params: nil, key: "k", def: true, want: true},
		{name: "nil params default false", params: nil, key: "k", def: false, want: false},
		{name: "missing key", params: map[string]any{"other": true}, key: "k", def: true, want: true},
		{name: "nil value", params: map[string]any{"k": nil}, key: "k", def: true, want: true},
		{name: "true", params: map[string]any{"k": true}, key: "k", def: false, want: true},
		{name: "false", params: map[string]any{"k": false}, key: "k", def: true, want: false},
		{name: "wrong type falls back to default", params: map[string]any{"k": "yes"}, key: "k", def: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := boolParam(tc.params, tc.key, tc.def); got != tc.want {
				t.Errorf("boolParam = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsSafeAgentStateDir(t *testing.T) {
	safe := filepath.Join(t.TempDir(), "agent-state")
	for _, tc := range []struct {
		dir  string
		want bool
	}{
		{dir: "", want: false},
		{dir: "   ", want: false},
		{dir: ".", want: false},
		{dir: "..", want: false},
		{dir: "/var/lib", want: false},
		{dir: "/var/log", want: false},
		{dir: "/etc/systemd/system", want: false},
		{dir: "/usr/local/bin", want: false},
		{dir: "/var", want: false}, // single-level directory is still too shallow
		{dir: safe, want: true},
		{dir: "/var/lib/backplane-agent", want: true},
	} {
		t.Run(fmt.Sprintf("%q", tc.dir), func(t *testing.T) {
			if got := isSafeAgentStateDir(tc.dir); got != tc.want {
				t.Errorf("isSafeAgentStateDir(%q) = %v, want %v", tc.dir, got, tc.want)
			}
		})
	}
}

func TestHandleAgentSelfUninstallContextAndHookErrors(t *testing.T) {
	// Missing client context.
	resp := handleAgentSelfUninstall(context.Background(), protocol.CommandRequest{
		Action: protocol.ActionAgentSelfUninstall,
	}, &CommandContext{})
	if resp.OK || resp.Error == "" {
		t.Fatalf("resp = %+v, want missing client context error", resp)
	}

	origHook := scheduleAgentUninstallFn
	t.Cleanup(func() { scheduleAgentUninstallFn = origHook })

	client, err := NewClient(Config{MasterURL: "http://127.0.0.1:1", StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	cctx := &CommandContext{Client: client}

	// Hook failure propagates as an error response.
	scheduleAgentUninstallFn = func(keepData bool, _ *Client) error {
		return errors.New("simulated staging failure")
	}
	resp = handleAgentSelfUninstall(context.Background(), protocol.CommandRequest{
		Action: protocol.ActionAgentSelfUninstall,
	}, cctx)
	if resp.OK || resp.Error != "simulated staging failure" {
		t.Fatalf("resp = %+v, want propagated hook error", resp)
	}

	// Successful keep_data=true result carries expected data payload.
	scheduleAgentUninstallFn = func(keepData bool, _ *Client) error {
		if !keepData {
			t.Error("expected keep_data=true default")
		}
		return nil
	}
	resp = handleAgentSelfUninstall(context.Background(), protocol.CommandRequest{
		Action: protocol.ActionAgentSelfUninstall,
	}, cctx)
	if !resp.OK {
		t.Fatalf("resp = %+v, want ok", resp)
	}
	if resp.Data["keep_data"] != true {
		t.Errorf("data keep_data = %v, want true", resp.Data["keep_data"])
	}
	if resp.Data["state_dir"] != client.cfg.StateDir {
		t.Errorf("data state_dir = %v, want %q", resp.Data["state_dir"], client.cfg.StateDir)
	}
}
