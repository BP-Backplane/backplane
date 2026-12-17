//go:build linux || darwin

package agent

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/creack/pty"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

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
		home, _ := os.UserHomeDir()
		if home != "" {
			cmd.Dir = home
		}
		cmd.Env = append(os.Environ(), "TERM=xterm-256color", "COLORTERM=truecolor")
		return cmd, nil

	case protocol.TargetLXC:
		if _, err := exec.LookPath("pct"); err == nil {
			cmd := exec.Command("pct", "enter", strings.TrimSpace(req.TargetID))
			cmd.Env = append(os.Environ(), "TERM=xterm-256color")
			return cmd, nil
		}
		if _, err := exec.LookPath("lxc-attach"); err == nil {
			cmd := exec.Command("lxc-attach", "-n", strings.TrimSpace(req.TargetID), "--", "/bin/sh", "-c", "command -v bash >/dev/null 2>&1 && exec bash -l || exec sh -i")
			cmd.Env = append(os.Environ(), "TERM=xterm-256color")
			return cmd, nil
		}
		return nil, fmt.Errorf("本机未检测到 pct 或 lxc-attach 命令")

	case protocol.TargetDocker:
		tool := findContainerCLIForTarget(strings.TrimSpace(req.TargetID))
		if _, err := exec.LookPath(tool); err != nil {
			return nil, fmt.Errorf("本机未检测到 %s 命令", tool)
		}
		cmd := exec.Command(tool, "exec", "-it", "-e", "TERM=xterm-256color", strings.TrimSpace(req.TargetID), "/bin/sh", "-c", "command -v bash >/dev/null 2>&1 && exec bash || exec sh")
		cmd.Env = append(os.Environ(), "TERM=xterm-256color")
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
