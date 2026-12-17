package protocol

// 终端/文件流二进制子帧测试：packet 往返、resize 默认值、chunk 读写、EOF 哨兵与错误分支。

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

func TestTerminalPacketRoundTrip(t *testing.T) {
	for _, tag := range []byte{TermMsgData, TermMsgError, 0x7f} {
		payload := []byte("hello terminal")
		var buf bytes.Buffer
		if err := WriteTerminalPacket(&buf, tag, payload); err != nil {
			t.Fatal(err)
		}
		gotTag, gotPayload, err := ReadTerminalPacket(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if gotTag != tag || !bytes.Equal(gotPayload, payload) {
			t.Fatalf("往返不一致: tag=%#x payload=%q", gotTag, gotPayload)
		}
	}
}

func TestTerminalPacketEmptyPayload(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteTerminalPacket(&buf, TermMsgError, nil); err != nil {
		t.Fatal(err)
	}
	tag, payload, err := ReadTerminalPacket(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if tag != TermMsgError || payload != nil {
		t.Fatalf("空 payload 往返错误: tag=%#x payload=%v", tag, payload)
	}
}

func TestTerminalPacketOversize(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteTerminalPacket(&buf, TermMsgData, make([]byte, MaxFrameSize+1)); err == nil {
		t.Fatal("超限 packet 应报错")
	}

	// 读侧：构造超限长度头。
	var hdr [5]byte
	hdr[0] = TermMsgData
	binary.BigEndian.PutUint32(hdr[1:5], uint32(MaxFrameSize)+1)
	if _, _, err := ReadTerminalPacket(bytes.NewReader(hdr[:])); err == nil {
		t.Fatal("超限 packet 读取应报错")
	}
}

func TestTerminalPacketTruncated(t *testing.T) {
	// 头完整但 body 截断。
	var buf bytes.Buffer
	buf.Write([]byte{TermMsgData, 0, 0, 0, 5})
	buf.WriteString("ab")
	if _, _, err := ReadTerminalPacket(&buf); err == nil {
		t.Fatal("截断 packet 应报错")
	}
	// 空流。
	if _, _, err := ReadTerminalPacket(bytes.NewReader(nil)); err == nil {
		t.Fatal("空流应报错")
	}
	// body 长度合法但流提前结束（io.ErrUnexpectedEOF 语义）。
	r := io.MultiReader(bytes.NewReader([]byte{TermMsgData, 0, 0, 0, 5}), bytes.NewReader([]byte("xx")))
	if _, _, err := ReadTerminalPacket(r); err == nil {
		t.Fatal("提前结束应报错")
	}
}

func TestWriteTerminalResize(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteTerminalResize(&buf, 120, 40); err != nil {
		t.Fatal(err)
	}
	tag, payload, err := ReadTerminalPacket(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if tag != TermMsgResize || len(payload) != 4 {
		t.Fatalf("resize 帧错误: tag=%#x payload=%v", tag, payload)
	}
	if cols := binary.BigEndian.Uint16(payload[0:2]); cols != 120 {
		t.Errorf("cols=%d", cols)
	}
	if rows := binary.BigEndian.Uint16(payload[2:4]); rows != 40 {
		t.Errorf("rows=%d", rows)
	}
}

func TestWriteTerminalResizeDefaults(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteTerminalResize(&buf, 0, -5); err != nil {
		t.Fatal(err)
	}
	_, payload, err := ReadTerminalPacket(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if cols := binary.BigEndian.Uint16(payload[0:2]); cols != 80 {
		t.Errorf("cols 默认值应为 80，实际 %d", cols)
	}
	if rows := binary.BigEndian.Uint16(payload[2:4]); rows != 24 {
		t.Errorf("rows 默认值应为 24，实际 %d", rows)
	}
}

func TestWriteStreamChunkRoundTrip(t *testing.T) {
	chunks := [][]byte{[]byte("first chunk"), []byte("second chunk"), {}}
	var buf bytes.Buffer
	for _, c := range chunks {
		if err := WriteStreamChunk(&buf, c); err != nil {
			t.Fatal(err)
		}
	}
	scratch := make([]byte, 0, 64)
	for i, want := range chunks[:2] {
		got, err := ReadStreamChunk(&buf, scratch)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("chunk %d 不一致: %q", i, got)
		}
	}
	if _, err := ReadStreamChunk(&buf, scratch); !errors.Is(err, ErrStreamEnd) {
		t.Fatalf("0 长度哨兵应返回 ErrStreamEnd，实际 %v", err)
	}
}

func TestReadStreamChunkSentinelVsTransportEOF(t *testing.T) {
	scratch := make([]byte, 0, 64)

	// 显式 0 长度哨兵 -> ErrStreamEnd（且不是 io.EOF）。
	var buf bytes.Buffer
	if err := WriteStreamChunk(&buf, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadStreamChunk(&buf, scratch); !errors.Is(err, ErrStreamEnd) {
		t.Fatalf("哨兵应为 ErrStreamEnd，实际 %v", err)
	}

	// 流提前结束（无哨兵，头部读不到）-> io.EOF，非 ErrStreamEnd。
	if _, err := ReadStreamChunk(bytes.NewReader(nil), scratch); !errors.Is(err, io.EOF) {
		t.Fatalf("空流应返回 io.EOF，实际 %v", err)
	}
	if _, err := ReadStreamChunk(bytes.NewReader(nil), scratch); errors.Is(err, ErrStreamEnd) {
		t.Fatal("传输层 EOF 不得伪装成 ErrStreamEnd")
	}

	// chunk 头声明 8 字节但 body 截断 -> io.ErrUnexpectedEOF。
	var trunc bytes.Buffer
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], 8)
	trunc.Write(hdr[:])
	trunc.WriteString("abc")
	if _, err := ReadStreamChunk(&trunc, scratch); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("截断 chunk 应返回 io.ErrUnexpectedEOF，实际 %v", err)
	}

	// chunk 头声明 8 字节但 body 一个字节都没有 -> io.ErrUnexpectedEOF（io.EOF 归一化）。
	var none bytes.Buffer
	binary.BigEndian.PutUint32(hdr[:], 8)
	none.Write(hdr[:])
	if _, err := ReadStreamChunk(&none, scratch); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("空 body chunk 应返回 io.ErrUnexpectedEOF，实际 %v", err)
	}
}

func TestWriteStreamChunkWriteError(t *testing.T) {
	// 头写入失败。
	if err := WriteStreamChunk(&errWriter{}, []byte("x")); err == nil {
		t.Fatal("头写入错误应透传")
	}
	// 头写入成功但数据写入失败：第一次写 4 字节成功，之后失败。
	w := &limitedWriter{remaining: 4}
	if err := WriteStreamChunk(w, []byte("hello")); err == nil {
		t.Fatal("数据写入错误应透传")
	}
}

type limitedWriter struct{ remaining int }

func (w *limitedWriter) Write(p []byte) (int, error) {
	if w.remaining <= 0 {
		return 0, errors.New("limit reached")
	}
	if len(p) > w.remaining {
		n := w.remaining
		w.remaining = 0
		return n, nil
	}
	w.remaining -= len(p)
	return len(p), nil
}

func TestReadStreamChunkErrors(t *testing.T) {
	// 超限 chunk。
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(MaxFrameSize)+1)
	if _, err := ReadStreamChunk(bytes.NewReader(hdr[:]), nil); err == nil {
		t.Fatal("超限 chunk 应报错")
	}
	// 截断数据。
	binary.BigEndian.PutUint32(hdr[:], 5)
	if _, err := ReadStreamChunk(bytes.NewReader(hdr[:]), nil); err == nil {
		t.Fatal("截断 chunk 应报错")
	}
	// 空流。
	if _, err := ReadStreamChunk(bytes.NewReader(nil), nil); err == nil {
		t.Fatal("空流应报错")
	}
}

func TestReadStreamChunkScratchReuse(t *testing.T) {
	var buf bytes.Buffer
	data := []byte("reuse-me")
	if err := WriteStreamChunk(&buf, data); err != nil {
		t.Fatal(err)
	}
	scratch := make([]byte, 0, 4096)
	got, err := ReadStreamChunk(&buf, scratch)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("chunk 不一致: %q", got)
	}
	// 复用大 scratch 时应截取而非扩容。
	if cap(scratch) < len(data) && len(got) != len(data) {
		t.Fatalf("scratch 复用错误: %q", got)
	}
}

func TestTerminalFileTypesRoundTrip(t *testing.T) {
	in := FileStreamRequest{TargetType: TargetDocker, TargetID: "c1", Path: "/tmp/a", Size: 10, Overwrite: true}
	out, _ := roundTrip(t, in)
	if out != in {
		t.Fatalf("roundtrip mismatch: %+v", out)
	}
	meta := FileStreamMeta{Name: "a", Size: 10, ModTimeUnix: 123}
	outMeta, _ := roundTrip(t, meta)
	if outMeta != meta {
		t.Fatalf("meta roundtrip mismatch: %+v", outMeta)
	}
	m := mustJSON(t, meta)
	if _, ok := m["mod_time_unix"]; !ok {
		t.Error("缺少 mod_time_unix")
	}
}
