//go:build linux || darwin

package agent

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// TestRunPlatformTerminalUnblocksOnChildExit 验证：子 shell 立即退出、
// stream 输入端处于空闲（阻塞在读上、无客户端数据）时，runPlatformTerminal
// 会立即返回并关闭 stream，而不是挂到客户端断开或发送数据。
func TestRunPlatformTerminalUnblocksOnChildExit(t *testing.T) {
	clientSide, stream := net.Pipe()
	defer func() { _ = clientSide.Close() }()

	req := protocol.TerminalOpenRequest{
		TargetType: protocol.TargetHost,
		Shell:      "/bin/true", // 忽略参数，立即退出
		Cols:       80,
		Rows:       24,
	}

	done := make(chan struct{})
	go func() {
		runPlatformTerminal(context.Background(), stream, req)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runPlatformTerminal did not return after child exited while input side idle")
	}

	// 子进程退出后输出协程应已关闭 stream，客户端侧读取得到 EOF。
	_ = clientSide.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 64)
	if _, err := clientSide.Read(buf); err != io.EOF {
		t.Fatalf("client side read after stream close = %v, want io.EOF", err)
	}
}

func envSliceToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

func TestResolveUnixUserIdentityFallback(t *testing.T) {
	// 1. systemd 启动场景：HOME/LOGNAME 缺失，仅 USER=root
	ident := resolveUnixUserIdentityWith(
		func(k string) string {
			if k == "USER" {
				return "root"
			}
			return ""
		},
		func() (*user.User, error) {
			return &user.User{Username: "root", HomeDir: "/root"}, nil
		},
		func() int { return 0 },
	)
	if ident.username != "root" || ident.homeDir != "/root" {
		t.Fatalf("unexpected identity from user.Current fallback: %+v", ident)
	}

	// 2. user.Current 失败时，euid=0 保底 /root 与 root
	identRoot := resolveUnixUserIdentityWith(
		func(string) string { return "" },
		func() (*user.User, error) { return nil, errors.New("nss unavailable") },
		func() int { return 0 },
	)
	if identRoot.username != "root" || identRoot.homeDir != "/root" {
		t.Fatalf("unexpected root fallback: %+v", identRoot)
	}

	// 3. 显式环境变量优先
	identCustom := resolveUnixUserIdentityWith(
		func(k string) string {
			switch k {
			case "HOME":
				return "/home/ops"
			case "USER":
				return "ops"
			}
			return ""
		},
		func() (*user.User, error) {
			return &user.User{Username: "other", HomeDir: "/home/other"}, nil
		},
		func() int { return 1000 },
	)
	if identCustom.username != "ops" || identCustom.homeDir != "/home/ops" {
		t.Fatalf("expected explicit env preserved, got %+v", identCustom)
	}
}

func TestBuildUnixHostTerminalEnvReplacesMissingOrEmptyHome(t *testing.T) {
	env := buildUnixHostTerminalEnv(
		[]string{"PATH=/usr/bin", "HOME=", "TERM=dumb", "USER=alice"},
		"/bin/bash",
		unixUserIdentity{username: "alice", homeDir: "/home/alice"},
	)
	m := envSliceToMap(env)
	if m["HOME"] != "/home/alice" {
		t.Fatalf("HOME = %q, want /home/alice", m["HOME"])
	}
	if m["USER"] != "alice" || m["LOGNAME"] != "alice" || m["SHELL"] != "/bin/bash" {
		t.Fatalf("unexpected user/shell env: %v", m)
	}
	if m["TERM"] != "xterm-256color" || m["COLORTERM"] != "truecolor" {
		t.Fatalf("unexpected TERM/COLORTERM: %v", m)
	}
	// Ensure no duplicate HOME entries remain.
	homeCount := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, "HOME=") {
			homeCount++
		}
	}
	if homeCount != 1 {
		t.Fatalf("expected single HOME entry, got %d in %v", homeCount, env)
	}
}

func TestBuildUnixTerminalCmdSetsHomeWhenProcessEnvOmitsIt(t *testing.T) {
	t.Setenv("HOME", "")
	cmd, err := buildUnixTerminalCmd(protocol.TerminalOpenRequest{TargetType: protocol.TargetHost})
	if err != nil {
		t.Fatalf("buildUnixTerminalCmd failed: %v", err)
	}
	m := envSliceToMap(cmd.Env)
	if strings.TrimSpace(m["HOME"]) == "" {
		t.Fatalf("expected non-empty HOME in terminal cmd.Env, got %v", m)
	}
	if m["TERM"] != "xterm-256color" {
		t.Fatalf("TERM = %q, want xterm-256color", m["TERM"])
	}
}

func TestResolveUnixTerminalWorkDir(t *testing.T) {
	tmpDir := t.TempDir()
	if got := resolveUnixTerminalWorkDir(tmpDir, os.Stat); got != tmpDir {
		t.Fatalf("resolveUnixTerminalWorkDir(%q) = %q, want %q", tmpDir, got, tmpDir)
	}
	filePath := filepath.Join(tmpDir, "not-a-dir")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	if got := resolveUnixTerminalWorkDir(filePath, os.Stat); got != "" {
		t.Fatalf("expected empty dir for regular file, got %q", got)
	}
	if got := resolveUnixTerminalWorkDir(filepath.Join(tmpDir, "missing"), os.Stat); got != "" {
		t.Fatalf("expected empty dir for missing path, got %q", got)
	}
}

func TestBuildUnixTerminalCmdDefaultsToHomeDir(t *testing.T) {
	t.Setenv("HOME", "")
	ident := resolveUnixUserIdentity()
	wantDir := resolveUnixTerminalWorkDir(ident.homeDir, os.Stat)

	cmd, err := buildUnixTerminalCmd(protocol.TerminalOpenRequest{TargetType: protocol.TargetHost})
	if err != nil {
		t.Fatalf("buildUnixTerminalCmd failed: %v", err)
	}
	if cmd.Dir != wantDir {
		t.Fatalf("cmd.Dir = %q, want %q", cmd.Dir, wantDir)
	}
	if wantDir == "" {
		t.Fatalf("expected existing resolved home directory for current user %+v", ident)
	}
}
