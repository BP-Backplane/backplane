package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// fakeCmdStream is an in-memory io.ReadWriteCloser used to exercise
// handleMasterCommandStream without Yamux or a live control connection.
type fakeCmdStream struct {
	in  *bytes.Reader
	out bytes.Buffer
}

func (f *fakeCmdStream) Read(p []byte) (int, error)  { return f.in.Read(p) }
func (f *fakeCmdStream) Write(p []byte) (int, error) { return f.out.Write(p) }
func (f *fakeCmdStream) Close() error                { return nil }

func writeReqFrame(t *testing.T, frameType protocol.FrameType, seq uint64, payload any) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	frame, err := protocol.NewFrame(frameType, seq, payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.WriteFrame(&buf, frame); err != nil {
		t.Fatal(err)
	}
	return &buf
}

func readRespFrame(t *testing.T, s *fakeCmdStream) protocol.CommandResponse {
	t.Helper()
	frame, err := protocol.ReadFrame(bytes.NewReader(s.out.Bytes()))
	if err != nil {
		t.Fatalf("read response frame: %v", err)
	}
	if frame.Type != protocol.FrameCommandResp {
		t.Fatalf("response frame type = %s, want command_resp", frame.Type)
	}
	var resp protocol.CommandResponse
	if err := json.Unmarshal(frame.Payload, &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	return resp
}

func TestHandleMasterCommandStreamDispatch(t *testing.T) {
	action := "test/agent-stream-dispatch"
	var captured protocol.CommandRequest
	handlerCalled := false
	registerCommand(action, func(_ context.Context, req protocol.CommandRequest, cctx *CommandContext) protocol.CommandResponse {
		handlerCalled = true
		captured = req
		if cctx == nil || cctx.Client == nil || cctx.Creds == nil || cctx.SendMu == nil {
			t.Error("command context missing client/creds/sendMu")
		}
		return protocol.CommandResponse{OK: true, Output: "pong"}
	})
	t.Cleanup(func() { unregisterCommand(action) })

	client, err := NewClient(Config{MasterURL: "http://127.0.0.1:1", StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	creds := &Credentials{NodeID: "node-1"}

	t.Run("valid command request", func(t *testing.T) {
		buf := writeReqFrame(t, protocol.FrameCommandReq, 7, protocol.CommandRequest{
			Action: action,
			Params: map[string]any{"k": "v"},
		})
		stream := &fakeCmdStream{in: bytes.NewReader(buf.Bytes())}
		var sendMu sync.Mutex
		client.handleMasterCommandStream(context.Background(), stream, creds, &stream.out, &sendMu)

		resp := readRespFrame(t, stream)
		if !resp.OK || resp.Output != "pong" {
			t.Fatalf("resp = %+v, want ok with output pong", resp)
		}
		if !handlerCalled || captured.Action != action {
			t.Fatalf("handler not called with action: called=%v captured=%+v", handlerCalled, captured)
		}
		if captured.Params["k"] != "v" {
			t.Errorf("params = %v, want k=v", captured.Params)
		}
	})

	t.Run("invalid json payload", func(t *testing.T) {
		// A scalar payload unmarshals as a valid frame but fails CommandRequest decoding.
		buf := writeReqFrame(t, protocol.FrameCommandReq, 8, "not-an-object")
		stream := &fakeCmdStream{in: bytes.NewReader(buf.Bytes())}
		var sendMu sync.Mutex
		client.handleMasterCommandStream(context.Background(), stream, creds, &stream.out, &sendMu)
		resp := readRespFrame(t, stream)
		if resp.OK || !strings.Contains(resp.Error, "无效的指令请求 JSON") {
			t.Fatalf("resp = %+v, want invalid json error", resp)
		}
	})

	t.Run("unknown action", func(t *testing.T) {
		buf := writeReqFrame(t, protocol.FrameCommandReq, 9, protocol.CommandRequest{Action: "does/not/exist"})
		stream := &fakeCmdStream{in: bytes.NewReader(buf.Bytes())}
		var sendMu sync.Mutex
		client.handleMasterCommandStream(context.Background(), stream, creds, &stream.out, &sendMu)
		resp := readRespFrame(t, stream)
		if resp.OK || !strings.Contains(resp.Error, "未知的指令动作") {
			t.Fatalf("resp = %+v, want unknown action error", resp)
		}
	})

	t.Run("unsupported frame type", func(t *testing.T) {
		buf := writeReqFrame(t, protocol.FrameError, 10, protocol.CommandRequest{Action: action})
		stream := &fakeCmdStream{in: bytes.NewReader(buf.Bytes())}
		var sendMu sync.Mutex
		client.handleMasterCommandStream(context.Background(), stream, creds, &stream.out, &sendMu)
		resp := readRespFrame(t, stream)
		if resp.OK || !strings.Contains(resp.Error, "不支持的指令帧类型") {
			t.Fatalf("resp = %+v, want unsupported frame error", resp)
		}
	})

	t.Run("unreadable stream", func(t *testing.T) {
		stream := &fakeCmdStream{in: bytes.NewReader(nil)}
		var sendMu sync.Mutex
		client.handleMasterCommandStream(context.Background(), stream, creds, &stream.out, &sendMu)
		if stream.out.Len() != 0 {
			t.Error("no response expected for empty stream")
		}
	})
}

func TestServiceOpLabel(t *testing.T) {
	for _, tc := range []struct{ op, want string }{
		{"start", "启动"},
		{"stop", "停止"},
		{"restart", "重启"},
		{"reload", "重载配置"},
		{"enable", "设为开机自启"},
		{"disable", "取消开机自启"},
		{"status", "status"},
		{"", ""},
	} {
		if got := serviceOpLabel(tc.op); got != tc.want {
			t.Errorf("serviceOpLabel(%q) = %q, want %q", tc.op, got, tc.want)
		}
	}
}

func TestHandleChassisIdentifyRequiresIPMITool(t *testing.T) {
	if _, err := exec.LookPath("ipmitool"); err == nil {
		t.Skip("ipmitool available in PATH; skipping negative test")
	}
	for _, tc := range []struct {
		name   string
		params map[string]any
	}{
		{name: "default", params: nil},
		{name: "seconds given", params: map[string]any{"seconds": 10.0}},
		{name: "negative clamped", params: map[string]any{"seconds": -5.0}},
		{name: "oversized clamped", params: map[string]any{"seconds": 1000.0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := handleChassisIdentify(context.Background(), protocol.CommandRequest{
				Action: "chassis_identify",
				Params: tc.params,
			}, nil)
			if resp.OK || !strings.Contains(resp.Error, "定位指示灯控制失败") {
				t.Fatalf("resp = %+v, want ipmitool failure", resp)
			}
		})
	}
}
