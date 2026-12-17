package master

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// ---------------------------------------------------------------------------
// P1-07: lock-order deadlock between persistMetrics and state mutations.
//
// persistMetrics takes persistMu then s.mu (RLock). State mutations take s.mu
// then persistMu. Holding s.mu across the persistMu acquisition while a metrics
// flush parks on s.mu deadlocked the whole store. The fix gives every path one
// global order (persistMu before s.mu) and snapshots inside persistMu.
//
// Each subtest forces the worst-case interleaving: the metrics flush holds
// persistMu and is parked on s.mu.RLock while a state mutation owns s.mu and is
// parked on persistMu. Under the old order this deadlocks; under the fixed order
// both complete. A 10s timeout turns any regression into a deterministic failure.
// ---------------------------------------------------------------------------

func TestPersistMetricsOverlapsStateMutations(t *testing.T) {
	ops := []struct {
		name string
		run  func(*FileStore) error
	}{
		{"CreateToken", func(fs *FileStore) error { _, err := fs.CreateToken(true, 0); return err }},
		{"EnsureInitialToken", func(fs *FileStore) error { _, err := fs.EnsureInitialToken("", true); return err }},
		{"SaveNodeLayout", func(fs *FileStore) error {
			return fs.SaveNodeLayout("n1", map[string]NodeLayoutOverride{"a": {X: 1, Y: 2}})
		}},
		{"SaveNode", func(fs *FileStore) error {
			return fs.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline})
		}},
	}
	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			dir := t.TempDir()
			fs, err := NewFileStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := fs.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline}); err != nil {
				t.Fatal(err)
			}

			// Own s.mu so persistMetrics (persistMu -> s.mu.RLock) parks on the
			// read lock after grabbing persistMu.
			fs.mu.Lock()
			metricsDone := make(chan struct{})
			go func() {
				_ = fs.persistMetrics()
				close(metricsDone)
			}()
			// Let the flush grab persistMu and park on s.mu.RLock.
			time.Sleep(100 * time.Millisecond)

			opDone := make(chan error, 1)
			go func() { opDone <- op.run(fs) }()
			fs.mu.Unlock()

			select {
			case err := <-opDone:
				if err != nil {
					t.Fatalf("state mutation: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("state mutation deadlocked against persistMetrics")
			}
			select {
			case <-metricsDone:
			case <-time.After(10 * time.Second):
				t.Fatal("persistMetrics deadlocked against state mutation")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// P1-08: stale snapshot overwrites newer committed state.
//
// persistLocked snapshots inside persistMu, so the last writer to acquire
// persistMu publishes the newest snapshot. Force a reversed write completion:
// an old snapshot is committed first, a newer one last; reopening must show the
// newer state.
// ---------------------------------------------------------------------------

func TestPersistLockedStaleSnapshotDoesNotOverwrite(t *testing.T) {
	dir := t.TempDir()
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.SaveNode(&NodeRecord{ID: "n1", Meta: NodeMeta{Alias: "old"}}); err != nil {
		t.Fatal(err)
	}

	// A grabs persistMu and snapshots the old state (snapshot taken inside the
	// file lock, so it reflects the state at acquisition time).
	fs.persistMu.Lock()
	fs.mu.RLock()
	oldSnap, err := marshalStateForTest(fs)
	if err != nil {
		t.Fatal(err)
	}
	fs.mu.RUnlock()

	// B mutates to new in memory while A holds persistMu.
	fs.mu.Lock()
	fs.state.Nodes["n1"].Meta.Alias = "new"
	fs.mu.Unlock()

	// B's persistLocked parks on persistMu (A holds). A commits the old
	// snapshot, releases; B then snapshots new and commits last.
	bDone := make(chan error, 1)
	go func() { bDone <- fs.persistLocked() }()
	if err := writeStoreFile(fs.filePath, oldSnap); err != nil {
		t.Fatal(err)
	}
	fs.persistMu.Unlock()
	if err := <-bDone; err != nil {
		t.Fatal(err)
	}

	reloaded, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rec, ok := reloaded.GetNode("n1")
	if !ok {
		t.Fatal("node missing after reload")
	}
	if rec.Meta.Alias != "new" {
		t.Fatalf("stale snapshot overwrote newer state: alias=%q", rec.Meta.Alias)
	}
}

func marshalStateForTest(fs *FileStore) ([]byte, error) {
	if fs.filePath == "" {
		return nil, nil
	}
	return json.Marshal(fs.state)
}

// ---------------------------------------------------------------------------
// P1-08: concurrent kernel-log merges for one node must not corrupt the
// archive, and reopening must yield a valid, non-empty log.
// ---------------------------------------------------------------------------

func TestConcurrentKernelLogMerges(t *testing.T) {
	dir := t.TempDir()
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline}); err != nil {
		t.Fatal(err)
	}
	const n = 16
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			batch := []protocol.DmesgEntry{
				{Level: "info", Time: fmt.Sprintf("t%d", i), Message: fmt.Sprintf("line-%d", i), Source: "dmesg"},
				{Level: "info", Time: fmt.Sprintf("t%d-b", i), Message: fmt.Sprintf("line-%d-b", i), Source: "dmesg"},
			}
			if _, err := fs.MergeNodeKernelLogs("n1", batch); err != nil {
				t.Errorf("merge %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	if len(fs.GetNodeKernelLogs("n1")) == 0 {
		t.Fatal("in-memory kernel log empty after concurrent merges")
	}
	reloaded, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := reloaded.GetNodeKernelLogs("n1")
	if len(got) == 0 {
		t.Fatal("reopened kernel log empty after concurrent merges")
	}
}

// ---------------------------------------------------------------------------
// P1-08: deletion racing a persistence flush must not resurrect the node, its
// kernel logs, or its metrics. Reopening reproduces the newest accepted state.
// ---------------------------------------------------------------------------

func TestDeleteDuringPersistenceNoResurrect(t *testing.T) {
	for iter := 0; iter < 50; iter++ {
		dir := t.TempDir()
		fs, err := NewFileStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := fs.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOffline}); err != nil {
			t.Fatal(err)
		}
		if _, err := fs.MergeNodeKernelLogs("n1", []protocol.DmesgEntry{
			{Level: "info", Time: "t1", Message: "boot", Source: "dmesg"},
		}); err != nil {
			t.Fatal(err)
		}
		if err := fs.UpdateHeartbeat("n1", protocol.HeartbeatPayload{
			TimestampUnix: time.Now().Unix(), MemUsedBytes: 1 << 30,
		}); err != nil {
			t.Fatal(err)
		}
		// UpdateHeartbeat flips the node online; force it offline so DeleteNode
		// is not rejected by the online-delete guard.
		if err := fs.SetNodeStatus("n1", graph.StatusOffline); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() { defer wg.Done(); _ = fs.Close() }()
		wg.Add(1)
		go func() { defer wg.Done(); _ = fs.DeleteNode("n1") }()
		wg.Wait()

		// Drain any in-flight merge writer so the disk settles before reload.
		deadline := time.Now().Add(5 * time.Second)
		for {
			_, err := fs.MergeNodeKernelLogs("n1", nil)
			if err != nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("iter %d: merge drain timed out", iter)
			}
			time.Sleep(time.Millisecond)
		}

		reloaded, err := NewFileStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := reloaded.GetNode("n1"); ok {
			t.Fatalf("iter %d: node resurrected in state.json", iter)
		}
		if got := reloaded.GetNodeKernelLogs("n1"); len(got) != 0 {
			t.Fatalf("iter %d: kernel logs resurrected: %+v", iter, got)
		}
		if _, err := os.Stat(filepath.Join(dir, "kernel_logs", "n1.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("iter %d: kernel log file resurrected: %v", iter, err)
		}
		if got := reloaded.GetNodeMetricsHistory("n1", 0); len(got) != 0 {
			t.Fatalf("iter %d: metrics resurrected: %+v", iter, got)
		}
	}
}
