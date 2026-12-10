package protocol

// Frame 编解码边界测试：nil 帧、超限帧、非法 JSON、截断流、零长度与 nil payload。

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

type errWriter struct{}

func (w *errWriter) Write(p []byte) (int, error) {
	return 0, errors.New("write failed")
}

func TestNewFrameNilPayload(t *testing.T) {
	f, err := NewFrame(FrameAck, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.Payload != nil {
		t.Errorf("nil payload 应为空 RawMessage: %s", f.Payload)
	}
	if f.Type != FrameAck || f.Seq != 0 {
		t.Errorf("帧头错误: %+v", f)
	}
}

func TestNewFrameMarshalError(t *testing.T) {
	// channel 无法序列化，必须报错而非 panic。
	if _, err := NewFrame(FrameError, 1, make(chan int)); err == nil {
		t.Fatal("期望序列化错误")
	}
}

func TestWriteFrameNil(t *testing.T) {
	if err := WriteFrame(io.Discard, nil); err == nil {
		t.Fatal("nil frame 应报错")
	}
}

func TestWriteFrameInvalidPayloadJSON(t *testing.T) {
	// 非法 RawMessage 使 Marshal 失败，覆盖 WriteFrame 的 marshal 错误分支。
	f := &Frame{Type: FrameError, Payload: json.RawMessage("{invalid")}
	var buf bytes.Buffer
	if err := WriteFrame(&buf, f); err == nil {
		t.Fatal("期望 marshal 错误")
	}
}

func TestWriteFrameOversize(t *testing.T) {
	f := &Frame{Type: FrameError, Payload: json.RawMessage(`"` + strings.Repeat("a", MaxFrameSize) + `"`)}
	var buf bytes.Buffer
	if err := WriteFrame(&buf, f); err == nil {
		t.Fatal("超限帧应报错")
	}
}

func TestWriteFrameWriterError(t *testing.T) {
	f, err := NewFrame(FrameHeartbeat, 1, HeartbeatPayload{NodeID: "n"})
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&errWriter{}, f); err == nil {
		t.Fatal("底层写错误应透传")
	}
}

func TestReadFrameEmptyInput(t *testing.T) {
	if _, err := ReadFrame(bytes.NewReader(nil)); err == nil {
		t.Fatal("空输入应报错")
	}
}

func TestReadFrameZeroSize(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{0, 0, 0, 0}) // 长度 0
	if _, err := ReadFrame(&buf); err == nil {
		t.Fatal("零长度帧应报错")
	}
}

func TestReadFrameOversize(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{0xFF, 0xFF, 0xFF, 0xFF}) // 超过 MaxFrameSize
	if _, err := ReadFrame(&buf); err == nil {
		t.Fatal("超限帧应报错")
	}
}

func TestReadFrameTruncatedBody(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{0, 0, 0, 10}) // 声明 10 字节但只给 3 字节
	buf.Write([]byte("abc"))
	if _, err := ReadFrame(&buf); err == nil {
		t.Fatal("截断 body 应报错")
	}
}

func TestReadFrameInvalidJSON(t *testing.T) {
	body := []byte("{not json}")
	var buf bytes.Buffer
	buf.Write([]byte{0, 0, 0, byte(len(body))})
	buf.Write(body)
	if _, err := ReadFrame(&buf); err == nil {
		t.Fatal("非法 JSON 应报错")
	}
}
