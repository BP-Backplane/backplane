//go:build linux || darwin

package agent

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/creack/pty"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

type unixUserIdentity struct {
	username string
	homeDir  string
}

// resolveUnixUserIdentityWith resolves effective Unix username and home directory
// from environment variables, falling back to OS user database (needed when bp-agent
// runs under systemd without HOME/LOGNAME populated) and UID 0 defaults.
func resolveUnixUserIdentityWith(
	getenv func(string) string,
	currentUser func() (*user.User, error),
	euid func() int,
) unixUserIdentity {
	var cur *user.User
	loadCur := func() *user.User {
		if cur == nil && currentUser != nil {
			if u, err := currentUser(); err == nil {
				cur = u
			}
		}
		return cur
	}

	home := strings.TrimSpace(getenv("HOME"))
	if home == "" {
		if u := loadCur(); u != nil {
			home = strings.TrimSpace(u.HomeDir)
		}
	}
	if home == "" && euid != nil && euid() == 0 {
		home = "/root"
	}

	username := strings.TrimSpace(getenv("USER"))
	if username == "" {
		username = strings.TrimSpace(getenv("LOGNAME"))
	}
	if username == "" {
		if u := loadCur(); u != nil {
			username = strings.TrimSpace(u.Username)
		}
	}
	if username == "" && euid != nil && euid() == 0 {
		username = "root"
	}

	return unixUserIdentity{
		username: username,
		homeDir:  home,
	}
}

func resolveUnixUserIdentity() unixUserIdentity {
	return resolveUnixUserIdentityWith(os.Getenv, user.Current, os.Geteuid)
}

// mergeUnixEnv merges base environment entries with overrides (always set) and
// defaults (set only when missing or empty in base), avoiding duplicate keys.
func mergeUnixEnv(base []string, overrides, defaults map[string]string) []string {
	merged := make(map[string]string, len(base)+len(overrides)+len(defaults))
	for _, kv := range base {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		merged[k] = v
	}
	for k, v := range defaults {
		if strings.TrimSpace(v) == "" {
			continue
		}
		if strings.TrimSpace(merged[k]) == "" {
			merged[k] = v
		}
	}
	for k, v := range overrides {
		merged[k] = v
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+merged[k])
	}
	return out
}

func buildUnixHostTerminalEnv(base []string, shell string, ident unixUserIdentity) []string {
	defaults := map[string]string{
		"HOME":    ident.homeDir,
		"USER":    ident.username,
		"LOGNAME": ident.username,
		"SHELL":   shell,
	}
	overrides := map[string]string{
		"TERM":      "xterm-256color",
		"COLORTERM": "truecolor",
	}
	return mergeUnixEnv(base, overrides, defaults)
}

func resolveUnixTerminalWorkDir(homeDir string, statFn func(string) (os.FileInfo, error)) string {
	home := strings.TrimSpace(homeDir)
	if home == "" || statFn == nil {
		return ""
	}
	info, err := statFn(home)
	if err != nil || !info.IsDir() {
		return ""
	}
	return home
}

func buildUnixTerminalCmd(req protocol.TerminalOpenRequest) (*exec.Cmd, error) {
	switch req.TargetType {
	case protocol.TargetHost:
		shell := detectUnixShell(req.Shell)
		base := filepath.Base(shell)
		var cmd *exec.Cmd
		if base == "bash" || base == "zsh" {
			cmd = exec.Command(shell, "-l")
		} else {
			cmd = exec.Command(shell, "-i")
		}
		ident := resolveUnixUserIdentity()
		if dir := resolveUnixTerminalWorkDir(ident.homeDir, os.Stat); dir != "" {
			cmd.Dir = dir
		}
		cmd.Env = buildUnixHostTerminalEnv(os.Environ(), shell, ident)
		return cmd, nil

	case protocol.TargetLXC:
		if _, err := exec.LookPath("pct"); err == nil {
			cmd := exec.Command("pct", "enter", strings.TrimSpace(req.TargetID))
			cmd.Env = mergeUnixEnv(os.Environ(), map[string]string{"TERM": "xterm-256color"}, nil)
			return cmd, nil
		}
		if _, err := exec.LookPath("lxc-attach"); err == nil {
			cmd := exec.Command("lxc-attach", "-n", strings.TrimSpace(req.TargetID), "--", "/bin/sh", "-c", "command -v bash >/dev/null 2>&1 && exec bash -l || exec sh -i")
			cmd.Env = mergeUnixEnv(os.Environ(), map[string]string{"TERM": "xterm-256color"}, nil)
			return cmd, nil
		}
		return nil, fmt.Errorf("本机未检测到 pct 或 lxc-attach 命令")

	case protocol.TargetDocker:
		tool := findContainerCLIForTarget(strings.TrimSpace(req.TargetID))
		if _, err := exec.LookPath(tool); err != nil {
			return nil, fmt.Errorf("本机未检测到 %s 命令", tool)
		}
		cmd := exec.Command(tool, "exec", "-it", "-e", "TERM=xterm-256color", strings.TrimSpace(req.TargetID), "/bin/sh", "-c", "command -v bash >/dev/null 2>&1 && exec bash || exec sh")
		cmd.Env = mergeUnixEnv(os.Environ(), map[string]string{"TERM": "xterm-256color"}, nil)
		return cmd, nil

	default:
		return nil, fmt.Errorf("不支持的终端目标类型: %s", req.TargetType)
	}
}

func runPlatformTerminal(ctx interface{ Done() <-chan struct{} }, stream io.ReadWriteCloser, req protocol.TerminalOpenRequest) {
	cmd, err := buildUnixTerminalCmd(req)
	if err != nil {
		_ = protocol.WriteTerminalPacket(stream, protocol.TermMsgError, []byte(err.Error()))
		return
	}

	winSize := &pty.Winsize{
		Cols: uint16(req.Cols),
		Rows: uint16(req.Rows),
	}
	ptmx, err := pty.StartWithSize(cmd, winSize)
	if err != nil {
		_ = protocol.WriteTerminalPacket(stream, protocol.TermMsgError, []byte("启动终端 PTY 失败: "+err.Error()))
		return
	}

	var closeOnce sync.Once
	cleanup := func() {
		closeOnce.Do(func() {
			_ = ptmx.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
		})
	}
	defer cleanup()

	var writeMu sync.Mutex
	writeStream := func(tag byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return protocol.WriteTerminalPacket(stream, tag, payload)
	}

	// Cancel watcher
	doneCh := make(chan struct{})
	defer close(doneCh)
	go func() {
		select {
		case <-ctx.Done():
			cleanup()
		case <-doneCh:
		}
	}()

	// PTY stdout -> Yamux stream
	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		// 子进程退出/PTY 输出结束时关闭 stream，立即解除输入 reader 的阻塞，
		// 避免 goroutine 挂到客户端断开或发送数据为止。
		defer func() { _ = stream.Close() }()
		buf := make([]byte, 32*1024)
		for {
			n, rErr := ptmx.Read(buf)
			if n > 0 {
				if wErr := writeStream(protocol.TermMsgData, buf[:n]); wErr != nil {
					return
				}
			}
			if rErr != nil {
				return
			}
		}
	}()

	// Yamux stream -> PTY stdin / resize
	for {
		tag, payload, rErr := protocol.ReadTerminalPacket(stream)
		if rErr != nil {
			break
		}
		switch tag {
		case protocol.TermMsgData:
			if len(payload) > 0 {
				if _, wErr := ptmx.Write(payload); wErr != nil {
					cleanup()
					return
				}
			}
		case protocol.TermMsgResize:
			if len(payload) >= 4 {
				cols := binary.BigEndian.Uint16(payload[0:2])
				rows := binary.BigEndian.Uint16(payload[2:4])
				if cols > 0 && rows > 0 {
					_ = pty.Setsize(ptmx, &pty.Winsize{Cols: cols, Rows: rows})
				}
			}
		}
	}

	cleanup()
	<-outDone
}
