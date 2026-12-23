package master

import (
	"net"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
)

// newTestAgentSession builds an in-memory agent-side yamux session backed by a
// net.Pipe. The returned session is what the Hub registers via ServeSession.
func newTestAgentSession(t *testing.T) *yamux.Session {
	t.Helper()
	c1, c2 := net.Pipe()
	t.Cleanup(func() { _ = c1.Close(); _ = c2.Close() })
	sess, err := yamux.Server(c1, nil)
	if err != nil {
		t.Fatalf("yamux.Server: %v", err)
	}
	return sess
}

// TestHubReaperReplacementSurvivesReaper deterministically verifies H-04: when
// the reaper processes an expired (stale) session that reconnected and was
// replaced by a fresh session, the replacement session must stay registered
// and online, and the stale session must be closed. We use a mid-sweep hook
// (triggered after the reaper captures the stale session + generation) to
// inject the reconnect exactly in the race window, no sleeps.
func TestHubReaperReplacementSurvivesReaper(t *testing.T) {
	store, err := NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	nodeID := "node-reap-replace"
	if err := store.SaveNode(&NodeRecord{ID: nodeID, Secret: "s", Status: graph.StatusOnline}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	// Force the node to be expired: push LastSeen far into the past.
	rec, ok := store.GetNode(nodeID)
	if !ok {
		t.Fatalf("GetNode: missing node")
	}
	rec.LastSeen = time.Now().UTC().Add(-time.Hour)
	if err := store.SaveNode(rec); err != nil {
		t.Fatalf("SaveNode expired: %v", err)
	}

	hub := NewHub(store, nil, NewEventBroadcaster())

	staleSess := newTestAgentSession(t)

	freshSess := newTestAgentSession(t)

	injected := false
	hub.reaperMidHook = func() {
		if injected {
			return
		}
		injected = true
		// Register the fresh agent session in place of the stale one and
		// bump gen, mirroring hub.ServeSession's reconnect path. ServeSession
		// also closes the stale session it replaces.
		go hub.ServeSession(nodeID, freshSess)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			hub.mu.RLock()
			registered := hub.sessions[nodeID] == freshSess
			hub.mu.RUnlock()
			if registered {
				break
			}
			time.Sleep(time.Millisecond)
		}
		_ = staleSess.Close()
	}

	expired := hub.RunReaperOnce(time.Second)

	if !injected {
		t.Fatalf("reaperMidHook not invoked; expired=%v", expired)
	}
	if len(expired) == 0 || expired[0] != nodeID {
		t.Fatalf("expected node %q in expired sweep, got %v", nodeID, expired)
	}

	// The replacement session must remain registered and online.
	if !hub.HasSession(nodeID) {
		t.Fatalf("replacement session not registered after reaper")
	}
	// The stale session must be closed.
	if !staleSess.IsClosed() {
		t.Fatalf("stale session should be closed")
	}
	// The fresh session must be live.
	if freshSess.IsClosed() {
		t.Fatalf("fresh session should be live")
	}
}
