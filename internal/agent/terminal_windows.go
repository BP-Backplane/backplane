//go:build windows

package agent

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/UserExistsError/conpty"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func buildWindowsCommandLine(req protocol.TerminalOpenRequest) (string, error) {
	switch req.TargetType {
	case protocol.TargetHost:
		return selectWindowsHostShellCommand(req.Shell, exec.LookPath), nil
	case protocol.TargetDocker:
		tool := findContainerCLIForTarget(strings.TrimSpace(req.TargetID))
		return fmt.Sprintf(`%s exec -it "%s" /bin/sh -c "command -v bash >/dev/null 2>&1 && exec bash || exec sh"`, tool, strings.TrimSpace(req.TargetID)), nil
	default:
		return "", fmt.Errorf("Windows 节点不支持目标类型: %s", req.TargetType) //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}
}

func runPlatformTerminal(ctx interface{ Done() <-chan struct{} }, stream io.ReadWriteCloser, req protocol.TerminalOpenRequest) {
	cmdLine, err := buildWindowsCommandLine(req)
	if err != nil {
		_ = protocol.WriteTerminalPacket(stream, protocol.TermMsgError, []byte(err.Error()))
		return
	}
	home, _ := os.UserHomeDir()
	workDir := defaultWindowsTerminalWorkDir(home, os.Getenv("WINDIR"), os.Getenv("SystemDrive"))
	cpty, err := conpty.Start(cmdLine, conpty.ConPtyDimensions(req.Cols, req.Rows), conpty.ConPtyWorkDir(workDir))
	if err != nil {
		_ = protocol.WriteTerminalPacket(stream, protocol.TermMsgError, []byte("启动 Windows ConPTY 失败: "+err.Error()))
		return
	}

	var closeOnce sync.Once
	cleanup := func() {
		closeOnce.Do(func() {
			_ = cpty.Close()
		})
	}
	defer cleanup()

	var writeMu sync.Mutex
	writeStream := func(tag byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return protocol.WriteTerminalPacket(stream, tag, payload)
	}

	doneCh := make(chan struct{})
	defer close(doneCh)
	go func() {
		select {
		case <-ctx.Done():
			cleanup()
		case <-doneCh:
		}
	}()

	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		// 子进程退出/PTY 输出结束时关闭 stream，立即解除输入 reader 的阻塞，
		// 避免 goroutine 挂到客户端断开或发送数据为止。
		defer func() { _ = stream.Close() }()
		buf := make([]byte, 32*1024)
		for {
			n, rErr := cpty.Read(buf)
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

	for {
		tag, payload, rErr := protocol.ReadTerminalPacket(stream)
		if rErr != nil {
			break
		}
		switch tag {
		case protocol.TermMsgData:
			if len(payload) > 0 {
				if _, wErr := cpty.Write(payload); wErr != nil {
					cleanup()
					return
				}
			}
		case protocol.TermMsgResize:
			if len(payload) >= 4 {
				cols := int(binary.BigEndian.Uint16(payload[0:2]))
				rows := int(binary.BigEndian.Uint16(payload[2:4]))
				if cols > 0 && rows > 0 {
					_ = cpty.Resize(cols, rows)
				}
			}
		}
	}

	cleanup()
	<-outDone
}
