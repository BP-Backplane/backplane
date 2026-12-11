package protocol

// WSNetConn 测试：经真实 WebSocket 回环验证 net.Conn 适配器的读写、多帧续读、
// 地址、deadline 与关闭行为。

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func newWSPair(t *testing.T) (*websocket.Conn, *WSNetConn, func()) {
	t.Helper()
	upgrader := websocket.Upgrader{}
	serverSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.Close() }()
		for {
			msgType, msg, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if err := ws.WriteMessage(msgType, msg); err != nil {
				return
			}
		}
	}))
	url := "ws" + strings.TrimPrefix(serverSrv.URL, "http")
	ws, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	cleanup := func() {
		_ = ws.Close()
		serverSrv.Close()
	}
	return ws, NewWSNetConn(ws), cleanup
}

func TestWSNetConnReadWriteRoundTrip(t *testing.T) {
	_, conn, cleanup := newWSPair(t)
	defer cleanup()

	payload := []byte("yamux control stream says hi")
	n, err := conn.Write(payload)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if n != len(payload) {
		t.Fatalf("write n=%d", n)
	}

	var buf bytes.Buffer
	tmp := make([]byte, 256)
	for buf.Len() < len(payload) {
		rn, err := conn.Read(tmp)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		buf.Write(tmp[:rn])
	}
	if !bytes.Equal(buf.Bytes(), payload) {
		t.Fatalf("echo mismatch: %q", buf.String())
	}
}

func TestWSNetConnSequentialFrames(t *testing.T) {
	_, conn, cleanup := newWSPair(t)
	defer cleanup()

	if _, err := conn.Write([]byte("frame-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("frame-2")); err != nil {
		t.Fatal(err)
	}

	// 连续读取必须按发送顺序返回两个独立帧（内部 reader 重置逻辑）。
	readOne := func() string {
		var out bytes.Buffer
		tmp := make([]byte, 64)
		for out.Len() < 7 {
			rn, err := conn.Read(tmp)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			out.Write(tmp[:rn])
		}
		return out.String()
	}
	if got := readOne(); got != "frame-1" {
		t.Fatalf("第一帧 %q", got)
	}
	if got := readOne(); got != "frame-2" {
		t.Fatalf("第二帧 %q", got)
	}
}

func TestWSNetConnAddrAndClose(t *testing.T) {
	ws, conn, cleanup := newWSPair(t)
	defer cleanup()

	if conn.LocalAddr() == nil || conn.RemoteAddr() == nil {
		t.Fatal("地址不应为空")
	}
	if conn.LocalAddr().String() != ws.LocalAddr().String() {
		t.Error("LocalAddr 应透传")
	}
	if conn.RemoteAddr().String() != ws.RemoteAddr().String() {
		t.Error("RemoteAddr 应透传")
	}

	if err := conn.SetDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("SetDeadline: %v", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	if err := conn.SetWriteDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("SetWriteDeadline: %v", err)
	}

	// 过期 deadline 后读取应报错（验证 deadline 确实生效）。
	past := time.Now().Add(-time.Second)
	if err := conn.SetReadDeadline(past); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(make([]byte, 16)); err == nil {
		t.Fatal("过期 read deadline 应报错")
	}

	if err := conn.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestDefaultYamuxConfig(t *testing.T) {
	cfg := DefaultYamuxConfig()
	if cfg.KeepAliveInterval != 15*time.Second {
		t.Errorf("KeepAliveInterval = %v", cfg.KeepAliveInterval)
	}
	if cfg.MaxStreamWindowSize != 2*1024*1024 {
		t.Errorf("MaxStreamWindowSize = %d", cfg.MaxStreamWindowSize)
	}
}
