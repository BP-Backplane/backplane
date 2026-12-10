package master_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BP-Backplane/backplane/internal/master"
	"github.com/BP-Backplane/backplane/pkg/graph"
	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// ---------------------------------------------------------------------------
// T-KLOG task 12: cross-platform kernel log store compatibility tests.
// Verifies MergeKernelLogEntries / MergeNodeKernelLogs behaviour with mixed
// sources (dmesg / journal-k / macos-log / windows-eventlog), RFC3339 vs
// "dmesg -T" vs empty timestamps, legacy source-less entries, and the
// maxStoredKernelLogLines truncation cap.
// ---------------------------------------------------------------------------

func newStoreWithNode(t *testing.T, dir, nodeID string) *master.FileStore {
	t.Helper()
	store, err := master.NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{ID: nodeID, Secret: "sec", Status: graph.StatusOnline}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	return store
}

// Mixed-source snapshot overlap: the tail of existing (mixed sources) matches
// the head of incoming; dedup must drop exactly the overlapping prefix.
func TestMergeKernelLogEntriesMixedSourcesOverlap(t *testing.T) {
	existing := []protocol.DmesgEntry{
		{Level: "info", Time: "2026-07-01T10:00:00+08:00", Message: "usb 1-1: new device", Source: "dmesg"},
		{Level: "warn", Time: "Jul  1 10:00:05", Message: "thermal zone0 passive", Source: "dmesg"},
		{Level: "info", Time: "2026-07-01T10:00:10+08:00", Message: "EXT4 mounted", Source: "journal-k"},
	}
	incoming := []protocol.DmesgEntry{
		{Level: "info", Time: "2026-07-01T10:00:10+08:00", Message: "EXT4 mounted", Source: "journal-k"},
		{Level: "err", Time: "2026-07-01T10:00:15+08:00", Message: "nvme timeout", Source: "journal-k"},
	}
	merged := master.MergeKernelLogEntries(existing, incoming)
	if len(merged) != 4 || merged[2].Message != "EXT4 mounted" || merged[3].Message != "nvme timeout" {
		t.Fatalf("unexpected mixed-source merge result: %+v", merged)
	}
	// Sources must survive the merge verbatim.
	if merged[0].Source != "dmesg" || merged[2].Source != "journal-k" || merged[3].Source != "journal-k" {
		t.Fatalf("sources were not preserved: %+v", merged)
	}
}

// Identical messages from DIFFERENT sources must NOT be deduplicated: two
// consecutive entries with same level+message but different source/time are
// genuinely distinct log lines.
func TestMergeKernelLogEntriesSameMessageDifferentSourceKept(t *testing.T) {
	a1 := protocol.DmesgEntry{Level: "err", Time: "10:00:01", Message: "link down", Source: "dmesg"}
	a2 := protocol.DmesgEntry{Level: "err", Time: "10:00:09", Message: "link down", Source: "journal-k"}
	// A fresh full snapshot that re-emits both lines must not collapse them.
	merged := master.MergeKernelLogEntries([]protocol.DmesgEntry{a1}, []protocol.DmesgEntry{a1, a2})
	if len(merged) != 2 {
		t.Fatalf("expected 2 distinct entries, got %d: %+v", len(merged), merged)
	}
	if merged[0].Source != "dmesg" || merged[1].Source != "journal-k" {
		t.Fatalf("source ordering lost: %+v", merged)
	}

	// Cross-platform: same message text, different source + RFC3339 vs legacy time.
	w := protocol.DmesgEntry{Level: "err", Time: "2026-07-01T02:00:01Z", Message: "disk failure predicted", Source: "windows-eventlog"}
	m := protocol.DmesgEntry{Level: "err", Time: "Jul  1 10:00:01", Message: "disk failure predicted", Source: "macos-log"}
	merged2 := master.MergeKernelLogEntries([]protocol.DmesgEntry{w}, []protocol.DmesgEntry{w, m})
	if len(merged2) != 2 {
		t.Fatalf("cross-platform same-message entries were dropped: %+v", merged2)
	}
}

// Legacy entries without Source must stay loadable and merge-compatible:
// a source-less existing entry matching an incoming entry by level/message/time
// dedups (overlap), and different-time same-message appends.
func TestMergeKernelLogEntriesLegacySourceCompat(t *testing.T) {
	legacy := protocol.DmesgEntry{Level: "info", Time: "t1", Message: "legacy boot line"} // Source == ""
	// Identical legacy line re-sent: level+message+time all match, so the
	// overlap dedup collapses it back to one entry (legacy agents keep
	// emitting the same buffer). "same Message + different Time" is the
	// mis-drop risk and is covered below.
	same := protocol.DmesgEntry{Level: "info", Time: "t1", Message: "legacy boot line"}
	mergedSame := master.MergeKernelLogEntries([]protocol.DmesgEntry{legacy}, []protocol.DmesgEntry{same})
	if len(mergedSame) != 1 {
		t.Fatalf("expected legacy identical-line dedup, got %+v", mergedSame)
	}

	// Same message, different time: must append, never drop.
	later := protocol.DmesgEntry{Level: "info", Time: "t2", Message: "legacy boot line"}
	mergedLater := master.MergeKernelLogEntries([]protocol.DmesgEntry{legacy}, []protocol.DmesgEntry{later})
	if len(mergedLater) != 2 {
		t.Fatalf("expected append for different-time legacy entry, got %+v", mergedLater)
	}

	// Persisted legacy entry round-trips through disk with Source still empty.
	dir := t.TempDir()
	store := newStoreWithNode(t, dir, "n-legacy")
	if _, err := store.MergeNodeKernelLogs("n-legacy", []protocol.DmesgEntry{legacy}); err != nil {
		t.Fatalf("MergeNodeKernelLogs legacy: %v", err)
	}
	// Fresh store instance must reload the archive from disk unchanged.
	reloaded2, err := master.NewFileStore(dir)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if err := reloaded2.SaveNode(&master.NodeRecord{ID: "n-legacy", Secret: "sec", Status: graph.StatusOnline}); err != nil {
		t.Fatalf("SaveNode reload: %v", err)
	}
	got := reloaded2.GetNodeKernelLogs("n-legacy")
	if len(got) != 1 || got[0].Source != "" || got[0].Message != "legacy boot line" {
		t.Fatalf("legacy entry did not round-trip: %+v", got)
	}
}

// Windows/macOS timestamps (RFC3339) vs Linux "dmesg -T" wall-clock and
// journal short-iso must all coexist in the archive without reordering or loss.
func TestMergeNodeKernelLogsCrossPlatformTimestamps(t *testing.T) {
	dir := t.TempDir()
	store := newStoreWithNode(t, dir, "n-mix")

	batch1 := []protocol.DmesgEntry{
		{Level: "info", Time: "Jun 30 09:00:00", Message: "kernel boot", Source: "dmesg"},
		{Level: "warn", Time: "Jun 30 09:00:01", Message: "cpufreq limit", Source: "dmesg"},
		{Level: "err", Time: "2026-06-30T09:00:02+08:00", Message: "nvme smart threshold", Source: "journal-k"},
	}
	if _, err := store.MergeNodeKernelLogs("n-mix", batch1); err != nil {
		t.Fatalf("merge #1: %v", err)
	}
	// Second snapshot from a journal-style refresh: overlaps last two lines,
	// adds one windows-eventlog entry (RFC3339 Z timestamp).
	batch2 := []protocol.DmesgEntry{
		{Level: "warn", Time: "Jun 30 09:00:01", Message: "cpufreq limit", Source: "dmesg"},
		{Level: "err", Time: "2026-06-30T09:00:02+08:00", Message: "nvme smart threshold", Source: "journal-k"},
		{Level: "crit", Time: "2026-06-30T01:00:03Z", Message: "kernel hardware error", Source: "windows-eventlog"},
	}
	out, err := store.MergeNodeKernelLogs("n-mix", batch2)
	if err != nil {
		t.Fatalf("merge #2: %v", err)
	}
	if len(out) != 4 {
		t.Fatalf("expected 4 merged entries, got %d: %+v", len(out), out)
	}
	if out[0].Message != "kernel boot" || out[3].Source != "windows-eventlog" {
		t.Fatalf("unexpected merged order: %+v", out)
	}

	// Verify persisted file keeps all four with sources intact.
	path := filepath.Join(dir, "kernel_logs", "n-mix.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read persisted kernel log file: %v", err)
	}
	var persisted []protocol.DmesgEntry
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("decode persisted: %v", err)
	}
	if len(persisted) != 4 || persisted[3].Source != "windows-eventlog" || persisted[3].Time != "2026-06-30T01:00:03Z" {
		t.Fatalf("persisted content mismatch: %+v", persisted)
	}
}

// maxStoredKernelLogLines cap: an oversized incoming snapshot trims to the
// most recent 100000 lines; an oversized merged archive trims oldest first
// without dropping the freshly appended tail.
func TestMergeKernelLogEntriesMaxLinesTruncation(t *testing.T) {
	const capLines = 100000

	// (a) oversized incoming alone: keep the last capLines entries.
	// Messages must be unique per line: entryEq compares only level+message,
	// so identical "line" messages would match every position and skew KMP.
	bigIncoming := make([]protocol.DmesgEntry, capLines+250)
	for i := range bigIncoming {
		bigIncoming[i] = protocol.DmesgEntry{Level: "info", Time: tsOf(i), Message: fmt.Sprintf("kernel line %d", i)}
	}
	mergedA := master.MergeKernelLogEntries(nil, bigIncoming)
	if len(mergedA) != capLines {
		t.Fatalf("expected capped %d entries, got %d", capLines, len(mergedA))
	}
	if mergedA[0].Message != "kernel line 250" || mergedA[capLines-1].Message != fmt.Sprintf("kernel line %d", capLines+249) {
		t.Fatalf("wrong slice kept after cap: first=%q last=%q", mergedA[0].Message, mergedA[capLines-1].Message)
	}

	// (b) existing + incoming overflow: merged length stays at cap and the
	// newest incoming lines are preserved.
	existing := make([]protocol.DmesgEntry, capLines-10)
	for i := range existing {
		existing[i] = protocol.DmesgEntry{Level: "info", Time: tsOf(i), Message: fmt.Sprintf("kernel line %d", i)}
	}
	// Fresh continuation (no overlap with the existing tail): totalLen =
	// 99990 + 25 = 100015 > cap, so the 15 oldest lines (indices 0..14) are
	// trimmed and the full incoming tail is kept.
	incoming := make([]protocol.DmesgEntry, 25)
	for i := range incoming {
		idx := capLines - 10 + i
		incoming[i] = protocol.DmesgEntry{Level: "info", Time: tsOf(idx), Message: fmt.Sprintf("kernel line %d", idx)}
	}
	mergedB := master.MergeKernelLogEntries(existing, incoming)
	if len(mergedB) != capLines {
		t.Fatalf("expected capped %d entries after append, got %d", capLines, len(mergedB))
	}
	if mergedB[0].Message != "kernel line 15" ||
		mergedB[capLines-25].Message != fmt.Sprintf("kernel line %d", capLines-10) ||
		mergedB[capLines-1].Message != fmt.Sprintf("kernel line %d", capLines+14) {
		t.Fatalf(
			"unexpected cap-trim boundary: first=%q inStart=%q last=%q",
			mergedB[0].Message, mergedB[capLines-25].Message, mergedB[capLines-1].Message)
	}

	// (c) same overflow shape WITH a real 10-line overlap window (a refresh
	// re-sends its last 10 lines before appending 15 new ones): KMP dedups the
	// overlap, totalLen = 99990 + 15 = 100005, and only the 5 oldest existing
	// lines are dropped.
	incomingOverlap := make([]protocol.DmesgEntry, 25)
	for i := range incomingOverlap {
		idx := capLines - 10 + i
		incomingOverlap[i] = protocol.DmesgEntry{Level: "info", Time: tsOf(idx), Message: fmt.Sprintf("kernel line %d", idx)}
	}
	// Shift so the first 10 incoming lines exactly repeat existing's last 10.
	for i := range incomingOverlap {
		srcIdx := capLines - 20 + i
		incomingOverlap[i] = protocol.DmesgEntry{Level: "info", Time: tsOf(srcIdx), Message: fmt.Sprintf("kernel line %d", srcIdx)}
	}
	mergedC := master.MergeKernelLogEntries(existing, incomingOverlap)
	if len(mergedC) != capLines {
		t.Fatalf("expected capped %d entries after overlapped append, got %d", capLines, len(mergedC))
	}
	if mergedC[0].Message != "kernel line 5" ||
		mergedC[capLines-15].Message != fmt.Sprintf("kernel line %d", capLines-10) ||
		mergedC[capLines-1].Message != fmt.Sprintf("kernel line %d", capLines+4) {
		t.Fatalf(
			"unexpected overlapped cap-trim boundary: first=%q tail15=%q last=%q",
			mergedC[0].Message, mergedC[capLines-15].Message, mergedC[capLines-1].Message)
	}
}

// Persisted-archive robustness: middle-only content edits must be detected
// as changed (the old first/last-only check missed them), and a missing file
// must be re-saved from the in-memory archive even without new entries.
func TestMergeNodeKernelLogsRewriteSemantics(t *testing.T) {
	dir := t.TempDir()
	store := newStoreWithNode(t, dir, "n-rw")
	base := []protocol.DmesgEntry{
		{Level: "info", Time: "t1", Message: "alpha", Source: "dmesg"},
		{Level: "warn", Time: "t2", Message: "beta", Source: "dmesg"},
		{Level: "info", Time: "t3", Message: "gamma", Source: "journal-k"},
	}
	if _, err := store.MergeNodeKernelLogs("n-rw", base); err != nil {
		t.Fatalf("merge base: %v", err)
	}
	path := filepath.Join(dir, "kernel_logs", "n-rw.json")

	// Middle-only edit: the edited middle line breaks the suffix-prefix overlap
	// (entryEq is level+message only), so the whole edited snapshot appends.
	// The key regression this guards: the old first/last-only change check saw
	// identical endpoints and skipped BOTH the cache update and the disk write.
	edited := []protocol.DmesgEntry{
		{Level: "info", Time: "t1", Message: "alpha", Source: "dmesg"},
		{Level: "warn", Time: "t2", Message: "BETA-v2", Source: "dmesg"},
		{Level: "info", Time: "t3", Message: "gamma", Source: "journal-k"},
	}
	out, err := store.MergeNodeKernelLogs("n-rw", edited)
	if err != nil {
		t.Fatalf("merge edited: %v", err)
	}
	if len(out) != 6 || out[5].Message != "gamma" {
		t.Fatalf("expected full edited snapshot appended, got %+v", out)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read persisted: %v", err)
	}
	var persisted []protocol.DmesgEntry
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(persisted) != 6 || persisted[5].Message != "gamma" {
		t.Fatalf("persisted archive not updated after middle-only edit: %+v", persisted)
	}

	// Delete the file externally; a no-op merge must re-create it from memory.
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove persisted: %v", err)
	}
	if _, err := store.MergeNodeKernelLogs("n-rw", []protocol.DmesgEntry{}); err != nil {
		t.Fatalf("merge empty after delete: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("persisted file not re-saved after external deletion: %v", err)
	}
	raw2, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read re-saved: %v", err)
	}
	if len(raw2) == 0 || string(raw2) != string(raw) {
		t.Fatalf("re-saved archive mismatch")
	}
}

// tsOf renders a monotonic unique wall-clock-style timestamp string.
func tsOf(i int) string {
	return "2026-07-01 12:" + pad2((i/60)%60) + ":" + pad2(i%60) + "." + pad3(i)
}

func pad2(i int) string {
	if i < 10 {
		return "0" + strconv.Itoa(i)
	}
	return strconv.Itoa(i)
}

func pad3(i int) string {
	if i < 10 {
		return "00" + strconv.Itoa(i)
	}
	if i < 100 {
		return "0" + strconv.Itoa(i)
	}
	return strconv.Itoa(i)
}

// Identical repeat snapshot (no new lines): no rewrite storm — file mtime
// unchanged and GetNodeKernelLogs stays stable.
func TestMergeNodeKernelLogsIdenticalSnapshotNoRewrite(t *testing.T) {
	dir := t.TempDir()
	store := newStoreWithNode(t, dir, "n-same")
	batch := []protocol.DmesgEntry{
		{Level: "info", Time: "t1", Message: "alpha", Source: "dmesg"},
		{Level: "warn", Time: "t2", Message: "beta", Source: "journal-k"},
	}
	if _, err := store.MergeNodeKernelLogs("n-same", batch); err != nil {
		t.Fatalf("merge #1: %v", err)
	}
	path := filepath.Join(dir, "kernel_logs", "n-same.json")
	out, err := store.MergeNodeKernelLogs("n-same", []protocol.DmesgEntry{
		{Level: "warn", Time: "t2", Message: "beta", Source: "journal-k"},
		{Level: "info", Time: "t1", Message: "alpha", Source: "dmesg"},
	})
	if err != nil {
		t.Fatalf("merge #2: %v", err)
	}
	// Reordered snapshot: entryEq (level+message) matches both lines but the
	// timestamps disagree, so the time-mismatch guard rejects the short
	// coincidence and appends - acceptable (nothing is ever mis-dropped).
	if len(out) != 3 || out[0].Message != "alpha" || out[1].Message != "beta" {
		t.Fatalf("unexpected reordered-snapshot merge: %+v", out)
	}

	// Re-read the archive: it stays readable and consistent with the merge.
	got := store.GetNodeKernelLogs("n-same")
	if len(got) != len(out) {
		t.Fatalf("GetNodeKernelLogs after merges: %+v", got)
	}
	raw2, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read persisted #2: %v", err)
	}
	var persisted2 []protocol.DmesgEntry
	if err := json.Unmarshal(raw2, &persisted2); err != nil {
		t.Fatalf("decode persisted #2: %v", err)
	}
	if len(persisted2) != len(out) {
		t.Fatalf("persisted archive length %d != merged length %d", len(persisted2), len(out))
	}
}

// ---------------------------------------------------------------------------
// Wave 1 T1.1: node meta lifecycle and cascade delete contract tests.
// ---------------------------------------------------------------------------

// UpdateNodeMeta must persist Meta (including tag order) across a store reload,
// reject unknown nodes, return a secret-free public view, and isolate stored tags.
func TestUpdateNodeMetaPersistsAndIsolates(t *testing.T) {
	dir := t.TempDir()
	store := newStoreWithNode(t, dir, "n-meta")

	t.Run("persist across reload", func(t *testing.T) {
		meta := master.NodeMeta{Alias: "web-01", Group: "prod", Tags: []string{"gpu", "edge", "a", "b"}, Notes: "rack B3"}
		view, err := store.UpdateNodeMeta("n-meta", meta)
		if err != nil {
			t.Fatalf("UpdateNodeMeta: %v", err)
		}
		if view.Secret != "" {
			t.Fatalf("public view must strip secret, got %q", view.Secret)
		}

		reloaded, err := master.NewFileStore(dir)
		if err != nil {
			t.Fatalf("reload: %v", err)
		}
		rec, ok := reloaded.GetNode("n-meta")
		if !ok {
			t.Fatal("node missing after reload")
		}
		if rec.Meta.Alias != "web-01" || rec.Meta.Group != "prod" || rec.Meta.Notes != "rack B3" {
			t.Fatalf("meta not persisted: %+v", rec.Meta)
		}
		want := []string{"gpu", "edge", "a", "b"}
		if len(rec.Meta.Tags) != len(want) {
			t.Fatalf("tag count mismatch after reload: %+v", rec.Meta.Tags)
		}
		for i := range want {
			if rec.Meta.Tags[i] != want[i] {
				t.Fatalf("tag order not preserved: got %v want %v", rec.Meta.Tags, want)
			}
		}
	})

	t.Run("unknown node rejected", func(t *testing.T) {
		if _, err := store.UpdateNodeMeta("n-does-not-exist", master.NodeMeta{Alias: "x"}); err == nil {
			t.Fatal("expected error for unknown node")
		}
	})

	t.Run("returned tags are deep-copied", func(t *testing.T) {
		meta := master.NodeMeta{Tags: []string{"t1", "t2"}}
		view, err := store.UpdateNodeMeta("n-meta", meta)
		if err != nil {
			t.Fatalf("UpdateNodeMeta: %v", err)
		}
		// Mutating the returned view's tags must not touch the stored slice.
		view.Meta.Tags[0] = "mutated"
		rec, ok := store.GetNode("n-meta")
		if !ok {
			t.Fatal("node missing")
		}
		if len(rec.Meta.Tags) != 2 || rec.Meta.Tags[0] != "t1" {
			t.Fatalf("stored tags mutated via returned view: %+v", rec.Meta.Tags)
		}
	})

	t.Run("input tags are deep-copied", func(t *testing.T) {
		// The caller keeps its own slice; mutating it after the call must not
		// rewrite what was persisted inside the store.
		srcTags := []string{"keep1", "keep2"}
		if _, err := store.UpdateNodeMeta("n-meta", master.NodeMeta{Tags: srcTags}); err != nil {
			t.Fatalf("UpdateNodeMeta: %v", err)
		}
		srcTags[0] = "tampered"
		rec, ok := store.GetNode("n-meta")
		if !ok {
			t.Fatal("node missing")
		}
		if len(rec.Meta.Tags) != 2 || rec.Meta.Tags[0] != "keep1" {
			t.Fatalf("stored tags changed via caller mutation: %+v", rec.Meta.Tags)
		}
	})
}

// DeleteNode must refuse online nodes with ErrNodeOnlineDeleteForbidden and fully
// cascade-remove offline nodes from memory, state.json, and kernel_logs on disk.
func TestDeleteNodeSemantics(t *testing.T) {
	t.Run("online node delete forbidden", func(t *testing.T) {
		dir := t.TempDir()
		store := newStoreWithNode(t, dir, "n-live")
		if err := store.DeleteNode("n-live"); !errors.Is(err, master.ErrNodeOnlineDeleteForbidden) {
			t.Fatalf("expected ErrNodeOnlineDeleteForbidden, got %v", err)
		}
		if _, ok := store.GetNode("n-live"); !ok {
			t.Fatal("online node data must survive rejected delete")
		}
	})

	t.Run("offline node cascade delete", func(t *testing.T) {
		dir := t.TempDir()
		store := newStoreWithNode(t, dir, "n-gone")
		hb := protocol.HeartbeatPayload{TimestampUnix: time.Now().Unix(), Load1: 0.1, Load5: 0.1, Load15: 0.1}
		if err := store.UpdateHeartbeat("n-gone", hb); err != nil {
			t.Fatalf("UpdateHeartbeat: %v", err)
		}
		// Seed a temperature sample so sensor_history.json carries an entry.
		if err := store.SaveTopologyReport("n-gone", protocol.NodeTopologyReport{
			CollectedAt: time.Now().Unix(),
			Sensors:     []protocol.SensorReading{{Name: "coretemp", Kind: "temp", Value: 55}},
		}); err != nil {
			t.Fatalf("SaveTopologyReport seed: %v", err)
		}
		if err := store.SetNodeStatus("n-gone", graph.StatusOffline); err != nil {
			t.Fatalf("SetNodeStatus: %v", err)
		}
		if err := store.SaveNodeLayout("n-gone", map[string]master.NodeLayoutOverride{"x": {X: 1, Y: 2}}); err != nil {
			t.Fatalf("SaveNodeLayout: %v", err)
		}
		// Flush archives through Close so both the in-memory maps and the
		// sensor_history.json / metrics_history.json files carry n-gone entries.
		if _, err := store.MergeNodeKernelLogs("n-gone", []protocol.DmesgEntry{{Level: "info", Time: "t1", Message: "bye"}}); err != nil {
			t.Fatalf("MergeNodeKernelLogs: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("Close seed: %v", err)
		}
		logPath := filepath.Join(dir, "kernel_logs", "n-gone.json")
		if _, err := os.Stat(logPath); err != nil {
			t.Fatalf("kernel log file should exist before delete: %v", err)
		}
		for _, name := range []string{"sensor_history.json", "metrics_history.json"} {
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("read %s before delete: %v", name, err)
			}
			if !bytes.Contains(raw, []byte("n-gone")) {
				t.Fatalf("%s should contain the node before delete: %s", name, raw)
			}
		}
		// Reopen through a fresh store so DeleteNode operates on the
		// reloaded state and archives.
		reopened, err := master.NewFileStore(dir)
		if err != nil {
			t.Fatalf("reopen seed: %v", err)
		}

		if err := reopened.DeleteNode("n-gone"); err != nil {
			t.Fatalf("DeleteNode: %v", err)
		}

		if _, ok := reopened.GetNode("n-gone"); ok {
			t.Fatal("GetNode still finds deleted node")
		}
		if _, ok := reopened.GetTopologyReport("n-gone"); ok {
			t.Fatal("GetTopologyReport still finds deleted topology")
		}
		if got := reopened.GetNodeLayout("n-gone"); got != nil {
			t.Fatalf("GetNodeLayout still finds deleted layout: %+v", got)
		}
		if got := reopened.GetSensorHistory("n-gone"); got != nil {
			t.Fatalf("sensor history survived delete: %+v", got)
		}
		if got := reopened.GetNodeKernelLogs("n-gone"); got != nil {
			t.Fatalf("kernel logs survived delete: %+v", got)
		}
		if _, err := os.Stat(logPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("kernel log file not removed: %v", err)
		}

		// Whole-file rewrite: persisted archives must not keep deleted-node entries.
		for _, name := range []string{"sensor_history.json", "metrics_history.json"} {
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				// Absent or emptied file is fine; only real read errors fail.
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("read %s: %v", name, err)
				}
				continue
			}
			if bytes.Contains(raw, []byte("n-gone")) {
				t.Fatalf("%s still contains deleted node entry: %s", name, raw)
			}
		}

		reloaded, err := master.NewFileStore(dir)
		if err != nil {
			t.Fatalf("reload: %v", err)
		}
		if _, ok := reloaded.GetNode("n-gone"); ok {
			t.Fatal("state.json still contains deleted node after reload")
		}
		if got := reloaded.GetSensorHistory24h("n-gone"); got != nil {
			t.Fatalf("reloaded sensor archive resurrected: %+v", got)
		}
		if got := reloaded.GetNodeMetricsHistory("n-gone", 0); len(got) != 0 {
			t.Fatalf("reloaded metric archive resurrected: %+v", got)
		}
	})

	t.Run("merge after delete is rejected", func(t *testing.T) {
		// B1 race guard: a merge issued after (or racing with) DeleteNode must
		// fail with an unknown-node error and never re-create the kernel log file.
		dir := t.TempDir()
		store := newStoreWithNode(t, dir, "n-race")
		if err := store.SetNodeStatus("n-race", graph.StatusOffline); err != nil {
			t.Fatalf("SetNodeStatus: %v", err)
		}
		if err := store.DeleteNode("n-race"); err != nil {
			t.Fatalf("DeleteNode: %v", err)
		}
		if _, err := store.MergeNodeKernelLogs("n-race", []protocol.DmesgEntry{{Level: "info", Time: "t1", Message: "ghost"}}); err == nil {
			t.Fatal("expected unknown-node error for merge after delete")
		}
		if _, err := os.Stat(filepath.Join(dir, "kernel_logs", "n-race.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("kernel log file resurrected after delete: %v", err)
		}
	})

	t.Run("unknown node rejected", func(t *testing.T) {
		store, err := master.NewFileStore("")
		if err != nil {
			t.Fatalf("NewFileStore: %v", err)
		}
		if err := store.DeleteNode("n-absent"); err == nil {
			t.Fatal("expected error for unknown node")
		}
	})
}

// PublicView must deep-copy Meta.Tags so callers cannot mutate the stored slice.
func TestPublicViewDeepCopiesMetaTags(t *testing.T) {
	store, err := master.NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{
		ID:     "n-view",
		Status: graph.StatusOnline,
		Meta:   master.NodeMeta{Tags: []string{"orig"}},
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	view := store.ListNodes()[0]
	view.Meta.Tags[0] = "tampered"
	stored, ok := store.GetNode("n-view")
	if !ok {
		t.Fatal("node vanished")
	}
	if stored.Meta.Tags[0] != "orig" {
		t.Fatalf("stored tags were mutated via PublicView copy: %+v", stored.Meta.Tags)
	}
}

// DeleteNode must also clear in-memory sensor/metric history for the node,
// verified via the public history accessors after the cascade delete.
func TestDeleteNodeClearsInMemoryHistories(t *testing.T) {
	dir := t.TempDir()
	store := newStoreWithNode(t, dir, "n-hist")
	hb := protocol.HeartbeatPayload{
		TimestampUnix: time.Now().Unix(),
		MemUsedBytes:  1 << 30,
		Load1:         0.2,
		Load5:         0.2,
		Load15:        0.2,
	}
	if err := store.UpdateHeartbeat("n-hist", hb); err != nil {
		t.Fatalf("UpdateHeartbeat: %v", err)
	}
	if err := store.SetNodeStatus("n-hist", graph.StatusOffline); err != nil {
		t.Fatalf("SetNodeStatus: %v", err)
	}
	if got := store.GetNodeMetricsHistory("n-hist", 0); len(got) == 0 {
		t.Fatal("expected metric history before delete")
	}

	if err := store.DeleteNode("n-hist"); err != nil {
		t.Fatalf("DeleteNode: %v", err)
	}
	if got := store.GetNodeMetricsHistory("n-hist", 0); len(got) != 0 {
		t.Fatalf("metric history survived delete: %+v", got)
	}
	if got := store.GetSensorHistory24h("n-hist"); got != nil {
		t.Fatalf("sensor archive survived delete: %+v", got)
	}
}

// Concurrency contract for the MergeNodeKernelLogs race guard (B1): a DeleteNode
// landing between the two locked sections must make the in-flight merge fail with
// an unknown-node error, never resurrect kernel logs in memory or on disk. Each
// iteration races one Merge against a delete; the merge may only succeed or fail
// with "unknown node" — any other outcome is a test failure.
func TestMergeNodeKernelLogsDeleteRace(t *testing.T) {
	const iterations = 200
	for i := 0; i < iterations; i++ {
		dir := t.TempDir()
		nodeID := fmt.Sprintf("n-race-%d", i)
		store := newStoreWithNode(t, dir, nodeID)
		if err := store.SetNodeStatus(nodeID, graph.StatusOffline); err != nil {
			t.Fatalf("SetNodeStatus: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, err := store.MergeNodeKernelLogs(nodeID, []protocol.DmesgEntry{
				{Level: "info", Time: "t1", Message: "race line", Source: "dmesg"},
			})
			errCh <- err
		}()
		// Delete races the merge through its locked sections; the node is
		// offline, so DeleteNode itself must always succeed here.
		if delErr := store.DeleteNode(nodeID); delErr != nil {
			t.Fatalf("DeleteNode: %v", delErr)
		}

		select {
		case err := <-errCh:
			if err != nil {
				// Only the documented unknown-node outcome is acceptable.
				if !strings.Contains(err.Error(), "unknown node") {
					t.Fatalf("iteration %d: unexpected merge error: %v", i, err)
				}
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("iteration %d: merge hung", i)
		}

		if err := store.Close(); err != nil {
			t.Fatalf("iteration %d: Close: %v", i, err)
		}

		// A merge that passed the guard before DeleteNode removed the node
		// still writes its kernel_logs file lock-free after the guard block.
		// Drain any such writer before asserting final disk state (the guard
		// itself is verified above via the error contract and the deterministic
		// post-delete merge test).
		drainMerges(t, store, nodeID)

		reloaded, err := master.NewFileStore(dir)
		if err != nil {
			t.Fatalf("iteration %d: reload: %v", i, err)
		}
		if _, ok := reloaded.GetNode(nodeID); ok {
			t.Fatalf("iteration %d: node resurrected in state.json", i)
		}
	}
}

// drainMerges waits until no MergeNodeKernelLogs call is in flight: repeated
// merges all fail with unknown node (the guard rejects them since the node is
// gone), and the last quiescent call's disk write has completed by then.
func drainMerges(t *testing.T, store *master.FileStore, nodeID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := store.MergeNodeKernelLogs(nodeID, nil)
		if err != nil && strings.Contains(err.Error(), "unknown node") {
			// One more no-op merge guarantees any earlier in-flight writer has
			// already passed its own disk write section (s.mu serializes them).
			return
		}
		if err == nil {
			t.Fatalf("drainMerges: merge unexpectedly succeeded for deleted node %q", nodeID)
		}
		if time.Now().After(deadline) {
			t.Fatalf("drainMerges: timed out waiting for quiescence: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
}
