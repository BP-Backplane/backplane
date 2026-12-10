package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestHandleAgentSelfUninstallParamsAndSafety(t *testing.T) {
	origHook := scheduleAgentUninstallFn
	t.Cleanup(func() { scheduleAgentUninstallFn = origHook })

	var capturedKeepData bool
	var capturedClient *Client
	scheduleAgentUninstallFn = func(keepData bool, client *Client) error {
		capturedKeepData = keepData
		capturedClient = client
		return nil
	}

	safeDir := filepath.Join(t.TempDir(), "agent-state")
	client, err := NewClient(Config{MasterURL: "http://127.0.0.1:1", StateDir: safeDir})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	cctx := &CommandContext{Client: client}

	// Default keep_data=true when omitted.
	resp := handleAgentSelfUninstall(context.Background(), protocol.CommandRequest{
		Action: protocol.ActionAgentSelfUninstall,
	}, cctx)
	if !resp.OK || !capturedKeepData || capturedClient != client {
		t.Fatalf("expected default keep_data=true, got resp=%+v capturedKeepData=%v", resp, capturedKeepData)
	}

	// Explicit keep_data=false with safe nested directory.
	resp = handleAgentSelfUninstall(context.Background(), protocol.CommandRequest{
		Action: protocol.ActionAgentSelfUninstall,
		Params: map[string]any{"keep_data": false},
	}, cctx)
	if !resp.OK || capturedKeepData {
		t.Fatalf("expected keep_data=false, got resp=%+v capturedKeepData=%v", resp, capturedKeepData)
	}

	// Reject dangerous state directory when keep_data=false.
	for _, badDir := range []string{"/", "/etc", "/var/lib", "/usr/local"} {
		badClient, err := NewClient(Config{MasterURL: "http://127.0.0.1:1", StateDir: badDir})
		if err != nil {
			t.Fatalf("NewClient(%q): %v", badDir, err)
		}
		badResp := handleAgentSelfUninstall(context.Background(), protocol.CommandRequest{
			Action: protocol.ActionAgentSelfUninstall,
			Params: map[string]any{"keep_data": false},
		}, &CommandContext{Client: badClient})
		if badResp.OK || !strings.Contains(badResp.Error, "不安全") {
			t.Fatalf("expected unsafe state dir %q to be rejected, got %+v", badDir, badResp)
		}
	}
}
