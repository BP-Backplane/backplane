//go:build linux

// Linux-only tests for the perf deep-snapshot sampler/handler layer (P2 task
// 2). The parser logic itself is covered build-tag-free in perf_parse_test.go
// so it also runs on macOS/Windows.

package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// Compile-time assertions that both platform handlers satisfy CommandHandler
// and that the registration contract holds.
var (
	_ CommandHandler = handlePerfDeepSnapshot
)

func TestHandlePerfDeepSnapshotRegistered(t *testing.T) {
	if _, ok := lookupCommand(protocol.ActionPerfDeepSnapshot); !ok {
		t.Fatal("perf_deep_snapshot must be registered by command_perf.go init()")
	}
	if d := commandTimeoutFor(protocol.ActionPerfDeepSnapshot); d != 20*time.Second {
		t.Fatalf("expected 20s timeout, got %v", d)
	}
	actions := registeredActions()
	found := false
	for _, a := range actions {
		if a == protocol.ActionPerfDeepSnapshot {
			found = true
		}
	}
	if !found {
		t.Fatal("perf_deep_snapshot missing from registeredActions()")
	}
}

func TestHandlePerfDeepSnapshotRealProcfs(t *testing.T) {
	// Reset the sampler so this test primes fresh state even when other tests
	// already ran a collection.
	perfDeepSampler = &perfSampler{}
	t.Cleanup(func() { perfDeepSampler = &perfSampler{} })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	resp := handlePerfDeepSnapshot(ctx, protocol.CommandRequest{Action: protocol.ActionPerfDeepSnapshot}, nil)
	if !resp.OK {
		t.Fatalf("handler failed on a real Linux host: %s", resp.Error)
	}
	snap, ok := resp.Data["snapshot"].(protocol.PerfSnapshot)
	if !ok {
		t.Fatalf("Data must carry a protocol.PerfSnapshot under key 'snapshot', got %T", resp.Data["snapshot"])
	}
	if !snap.PlatformSupported {
		t.Fatalf("Linux handler must report PlatformSupported=true, reason=%q", snap.UnavailableReason)
	}
	// First call primes with a 200ms sample so CPU percentages are real.
	if snap.AggregateCPU == nil {
		t.Fatal("expected aggregate CPU from the priming 200ms sample")
	}
	if snap.AggregateCPU.CoreID != "cpu" {
		t.Fatalf("aggregate core id wrong: %q", snap.AggregateCPU.CoreID)
	}
	if snap.AggregateCPU.BusyPct < 0 || snap.AggregateCPU.BusyPct > 100 {
		t.Fatalf("busy pct out of range: %v", snap.AggregateCPU.BusyPct)
	}
	if len(snap.PerCoreCPU) == 0 {
		t.Fatal("expected at least one per-core entry on any SMP host")
	}
	for _, c := range snap.PerCoreCPU {
		if c.CoreID == "cpu" {
			t.Fatal("per-core list must not contain the aggregate line")
		}
	}
	// Non-fatal sections must at least be present (possibly empty, never nil-fabricated).
	if snap.Disks == nil || snap.DStateProcesses == nil ||
		snap.TopCPUProcesses == nil || snap.TopIOProcesses == nil {
		t.Fatal("list fields must be initialized (empty allowed, nil not)")
	}
	// PSI availability is host-dependent; when unavailable, pointers must stay nil.
	if !snap.PSI.Available {
		if snap.PSI.CPUSome != nil || snap.PSI.IOFull != nil {
			t.Fatal("PSI unavailable but pointers fabricated")
		}
	} else if snap.PSI.CPUSome == nil || snap.PSI.CPUSome.TotalUs < 0 {
		t.Fatalf("PSI available but cpu_some broken: %+v", snap.PSI)
	}
}

func TestHandlePerfDeepSnapshotSecondCallHasRates(t *testing.T) {
	perfDeepSampler = &perfSampler{}
	t.Cleanup(func() { perfDeepSampler = &perfSampler{} })
	ctx := context.Background()

	// First call primes (200ms); sleep to widen the real interval.
	if resp := handlePerfDeepSnapshot(ctx, protocol.CommandRequest{}, nil); !resp.OK {
		t.Fatalf("first call failed: %s", resp.Error)
	}
	time.Sleep(300 * time.Millisecond)

	resp := handlePerfDeepSnapshot(ctx, protocol.CommandRequest{}, nil)
	if !resp.OK {
		t.Fatalf("second call failed: %s", resp.Error)
	}
	snap := resp.Data["snapshot"].(protocol.PerfSnapshot)
	// On any live Linux host, /proc/stat advances and /proc/meminfo exists, so
	// memory pressure and proc counters must be present on the second call.
	if snap.MemoryPressure == nil {
		t.Fatal("expected MemoryPressure on the second call")
	}
	if snap.ProcCounters == nil {
		t.Fatal("expected ProcCounters on the second call")
	}
	if snap.ProcCounters.ProcsRunning < 1 {
		t.Fatalf("procs_running should be >= 1 on a live host, got %d", snap.ProcCounters.ProcsRunning)
	}
	// Memory figures must be plausible (non-zero on any host with RAM).
	if snap.MemoryPressure.MemTotalBytes == 0 || snap.MemoryPressure.MemUsedPct <= 0 {
		t.Fatalf("memory pressure implausible: %+v", snap.MemoryPressure)
	}
}

func TestHandlePerfDeepSnapshotCancelledContext(t *testing.T) {
	perfDeepSampler = &perfSampler{}
	t.Cleanup(func() { perfDeepSampler = &perfSampler{} })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	resp := handlePerfDeepSnapshot(ctx, protocol.CommandRequest{}, nil)
	if resp.OK {
		t.Fatal("expected failure for already-cancelled context")
	}
}

func TestPerfScanProcessesReadsRealProcfs(t *testing.T) {
	snaps, _ := perfScanProcesses(time.Now())
	if len(snaps) == 0 {
		t.Fatal("expected at least PID 1 on a live Linux host")
	}
	self, ok := snaps[1] // PID 1 always exists
	if !ok {
		t.Fatal("PID 1 missing from scan")
	}
	if self.command == "" || self.command == "unknown" {
		// PID 1 in a container may be a bare binary; cmdline fallback covers it,
		// but it must still be non-empty.
		t.Fatalf("PID 1 command unresolved: %q", self.command)
	}
}

func TestReadPerfFileMissingAndPresent(t *testing.T) {
	if _, ok := readPerfFile("/proc/definitely-not-a-real-file"); ok {
		t.Fatal("missing file must report ok=false (never fabricate)")
	}
	content, ok := readPerfFile("/proc/stat")
	if !ok || content == "" {
		t.Fatal("/proc/stat must be readable on Linux")
	}
}

func TestSplitPSILines(t *testing.T) {
	some, full := splitPSILines("some avg10=1 total=2\nfull avg10=3 total=4\n")
	if some == "" || !strings.Contains(some, "total=2") {
		t.Fatalf("some line wrong: %q", some)
	}
	if full == "" || !strings.Contains(full, "total=4") {
		t.Fatalf("full line wrong: %q", full)
	}
	if s, f := splitPSILines("garbage\n"); s != "" || f != "" {
		t.Fatal("unrecognized content must yield empty strings")
	}
}
