//go:build linux || darwin

package agent

import (
	"context"
	"io"
	"net"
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
