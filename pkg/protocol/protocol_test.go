package protocol

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	hb := HeartbeatPayload{
		NodeID:        "node-123",
		TimestampUnix: 1733550000,
		UptimeSec:     3600,
		MemUsedBytes:  1024 * 1024,
		Load1:         0.42,
	}
	frame, err := NewFrame(FrameHeartbeat, 7, hb)
	if err != nil {
		t.Fatalf("NewFrame failed: %v", err)
	}

	var buf bytes.Buffer
	if err := WriteFrame(&buf, frame); err != nil {
		t.Fatalf("WriteFrame failed: %v", err)
	}

	got, err := ReadFrame(&buf)
	if err != nil {
		t.Fatalf("ReadFrame failed: %v", err)
	}
	if got.Type != FrameHeartbeat || got.Seq != 7 {
		t.Fatalf("unexpected frame header: %+v", got)
	}

	var decoded HeartbeatPayload
	if err := json.Unmarshal(got.Payload, &decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if decoded.NodeID != hb.NodeID || decoded.Load1 != hb.Load1 {
		t.Fatalf("decoded payload mismatch: got %+v want %+v", decoded, hb)
	}
}
