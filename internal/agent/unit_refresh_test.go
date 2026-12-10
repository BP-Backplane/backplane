package agent

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestLastNonEmptyLine(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{in: "first\nsecond\n", want: "second"},
		{in: "only\r\n\r\n  \r\n", want: "only"},
		{in: "", want: "(无输出)"},
		{in: "\n \n\t\n", want: "(无输出)"},
		{in: "a\nb", want: "b"},
	} {
		if got := lastNonEmptyLine(tc.in); got != tc.want {
			t.Errorf("lastNonEmptyLine(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestWriteFileAtomicPerm(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "unit.conf")
	if err := writeFileAtomicPerm(target, []byte("[Service]\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "[Service]\n" {
		t.Fatalf("content = %q (err %v)", got, err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o640 {
		t.Errorf("perm = %o, want 640", perm)
	}

	// Failure path: directory cannot be created for the target.
	badTarget := filepath.Join(dir, "missing-dir", "unit.conf")
	if err := writeFileAtomicPerm(badTarget, []byte("x"), 0o600); err == nil || !strings.Contains(err.Error(), "创建临时单元文件失败") {
		t.Errorf("err = %v, want temp creation failure", err)
	}

	// Leftover temp files are cleaned up on failure.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), "bp-tmp-") {
			t.Errorf("temp file leaked: %s", e.Name())
		}
	}
}

func TestDetermineUnitEditTargetDropinAndDirect(t *testing.T) {
	// Direct edit for units already under /etc/systemd/system.
	mode, target := DetermineUnitEditTarget("custom.service", "/etc/systemd/system/custom.service")
	if mode != "direct" || target != "/etc/systemd/system/custom.service" {
		t.Errorf("got (%q, %q), want direct edit", mode, target)
	}
	// Library units get a drop-in override target.
	mode, target = DetermineUnitEditTarget("nginx.service", "/usr/lib/systemd/system/nginx.service")
	if mode != "dropin" || target != "/etc/systemd/system/nginx.service.d/override.conf" {
		t.Errorf("got (%q, %q), want dropin override", mode, target)
	}
	// Empty fragment with no on-disk unit falls back to drop-in.
	mode, target = DetermineUnitEditTarget("definitely-missing-unit.service", "")
	if mode != "dropin" || target != "/etc/systemd/system/definitely-missing-unit.service.d/override.conf" {
		t.Errorf("got (%q, %q), want dropin override", mode, target)
	}
}

func TestHandleSelfRefreshSendsSnapshots(t *testing.T) {
	client, err := NewClient(Config{MasterURL: "http://127.0.0.1:1", StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	cctx := &CommandContext{
		Client:        client,
		Creds:         &Credentials{NodeID: "node-refresh"},
		ControlStream: io.Discard,
		SendMu:        &sync.Mutex{},
	}
	resp := handleSelfRefresh(context.Background(), protocol.CommandRequest{Action: "self_refresh"}, cctx)
	if !resp.OK {
		t.Fatalf("resp = %+v, want ok", resp)
	}
	if !strings.Contains(resp.Output, "刷新") {
		t.Errorf("output = %q", resp.Output)
	}
}
