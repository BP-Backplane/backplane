package agent

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestCollectHeartbeatPayloadFields(t *testing.T) {
	client, err := NewClient(Config{
		MasterURL:    "http://127.0.0.1:1",
		StateDir:     t.TempDir(),
		AgentVersion: "9.9.9-test",
	})
	if err != nil {
		t.Fatal(err)
	}

	hb := client.collectHeartbeatPayload("node-heartbeat-1")
	if hb.NodeID != "node-heartbeat-1" {
		t.Errorf("NodeID = %q, want %q", hb.NodeID, "node-heartbeat-1")
	}
	if hb.AgentVersion != "9.9.9-test" {
		t.Errorf("AgentVersion = %q, want %q", hb.AgentVersion, "9.9.9-test")
	}
	now := time.Now().UTC().Unix()
	if hb.TimestampUnix < now-5 || hb.TimestampUnix > now+5 {
		t.Errorf("TimestampUnix = %d not near now (%d)", hb.TimestampUnix, now)
	}
	if hb.LatencyMs != 0 {
		t.Errorf("LatencyMs = %v, want 0 before any ack", hb.LatencyMs)
	}
}

func TestHeartbeatRTTTracking(t *testing.T) {
	client, err := NewClient(Config{MasterURL: "http://127.0.0.1:1", StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// Unknown seq ack is a no-op.
	client.recordHeartbeatAck(42)
	if got := client.currentLatencyMs(); got != 0 {
		t.Errorf("latency after unknown ack = %v, want 0", got)
	}

	client.markHeartbeatSent(1)
	client.markHeartbeatSent(2)
	if len(client.pendingHB) != 2 {
		t.Fatalf("pendingHB len = %d, want 2", len(client.pendingHB))
	}

	// Stale entries (older than a minute) are pruned on next send.
	stale := time.Now().Add(-2 * time.Minute)
	client.pendingHB[3] = stale
	client.markHeartbeatSent(4)
	if _, ok := client.pendingHB[3]; ok {
		t.Error("stale pending heartbeat not pruned")
	}

	// Ensure measurable elapsed time so the rounded latency is > 0.
	time.Sleep(5 * time.Millisecond)
	client.recordHeartbeatAck(2)
	if got := client.currentLatencyMs(); got <= 0 {
		t.Errorf("latency after ack = %v, want > 0", got)
	}
	if _, ok := client.pendingHB[2]; ok {
		t.Error("acked heartbeat still pending")
	}
}

func TestUpdateIntervalsClampsAndSignals(t *testing.T) {
	client, err := NewClient(Config{MasterURL: "http://127.0.0.1:1", StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	client.UpdateIntervals(7, 42)
	if got := client.hbIntervalSec.Load(); got != 7 {
		t.Errorf("hbIntervalSec = %d, want 7", got)
	}
	if got := client.topoIntervalSec.Load(); got != 42 {
		t.Errorf("topoIntervalSec = %d, want 42", got)
	}
	if got := <-client.hbReloadCh; got != 7*time.Second {
		t.Errorf("hb reload channel = %v, want 7s", got)
	}
	if got := <-client.topoReloadCh; got != 42*time.Second {
		t.Errorf("topo reload channel = %v, want 42s", got)
	}

	// Out-of-range values are ignored.
	client.UpdateIntervals(1, 1)
	if got := client.hbIntervalSec.Load(); got != 7 {
		t.Errorf("hbIntervalSec after invalid update = %d, want 7", got)
	}
	if got := client.topoIntervalSec.Load(); got != 42 {
		t.Errorf("topoIntervalSec after invalid update = %d, want 42", got)
	}
	// Boundary values are accepted.
	client.UpdateIntervals(2, 5)
	if got := client.hbIntervalSec.Load(); got != 2 {
		t.Errorf("hbIntervalSec = %d, want 2", got)
	}
	<-client.hbReloadCh
}

func TestClientFrameWriters(t *testing.T) {
	client, err := NewClient(Config{MasterURL: "http://127.0.0.1:1", StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer

	if err := client.sendHostUpdate(&buf, protocol.HostSummary{Hostname: "host-a"}); err != nil {
		t.Fatal(err)
	}
	report := protocol.NodeTopologyReport{NodeID: "node-1"}
	if err := client.writeTopologyReport(&buf, report); err != nil {
		t.Fatal(err)
	}

	frame, err := protocol.ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if frame.Type != protocol.FrameHostUpdate || frame.Seq != 1 {
		t.Errorf("first frame = (%s, seq %d), want (host_update, seq 1)", frame.Type, frame.Seq)
	}
	frame, err = protocol.ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if frame.Type != protocol.FrameTopologyReport || frame.Seq != 2 {
		t.Errorf("second frame = (%s, seq %d), want (topology_report, seq 2)", frame.Type, frame.Seq)
	}

	// writeHeartbeat records a pending heartbeat keyed by the frame seq.
	if err := client.writeHeartbeat(&buf, protocol.HeartbeatPayload{NodeID: "node-1"}); err != nil {
		t.Fatal(err)
	}
	frame, err = protocol.ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if frame.Type != protocol.FrameHeartbeat || frame.Seq != 3 {
		t.Fatalf("heartbeat frame = (%s, seq %d), want (heartbeat, seq 3)", frame.Type, frame.Seq)
	}
	if _, ok := client.pendingHB[3]; !ok {
		t.Error("heartbeat seq not recorded as pending")
	}
	client.recordHeartbeatAck(3)
	if got := client.currentLatencyMs(); got < 0 {
		t.Errorf("latency = %v, want >= 0", got)
	}
}

func TestBuildWSURLTable(t *testing.T) {
	for _, tc := range []struct {
		name      string
		masterURL string
		path      string
		want      string
		wantErr   string
	}{
		{name: "http to ws", masterURL: "http://master:8080", path: "/api/v1/agent/connect", want: "ws://master:8080/api/v1/agent/connect"},
		{name: "https to wss", masterURL: "https://master", path: "/c", want: "wss://master/c"},
		{name: "ws passthrough", masterURL: "ws://master", path: "/c", want: "ws://master/c"},
		{name: "wss passthrough", masterURL: "wss://master", path: "/c", want: "wss://master/c"},
		{name: "trailing slashes trimmed", masterURL: "http://master///", path: "/c", want: "ws://master/c"},
		{name: "unsupported scheme", masterURL: "ftp://master", wantErr: "unsupported master url scheme"},
		{name: "invalid url", masterURL: "://bad", wantErr: "invalid master url"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := buildWSURL(tc.masterURL, tc.path)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("buildWSURL(%q) err = %v, want containing %q", tc.masterURL, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("buildWSURL(%q): %v", tc.masterURL, err)
			}
			if got != tc.want {
				t.Errorf("buildWSURL(%q) = %q, want %q", tc.masterURL, got, tc.want)
			}
		})
	}
}

func TestRequestSelfRestartCancelsRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client, err := NewClient(Config{MasterURL: "http://127.0.0.1:1", StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	client.restartMu.Lock()
	client.runCancel = cancel
	client.restartMu.Unlock()

	client.requestSelfRestart(true)
	if ctx.Err() == nil {
		t.Error("run context not cancelled by restart request")
	}
	if !client.consumeRestartRequest() {
		t.Error("restart request not pending after requestSelfRestart")
	}
	if client.consumeRestartRequest() {
		t.Error("restart request should be consumed once")
	}
	// Restart request without a cancel func must not panic.
	bare := &Client{}
	bare.requestSelfRestart(false)
	if bare.consumeRestartRequest() {
		t.Error("unexpected restart request")
	}
}
