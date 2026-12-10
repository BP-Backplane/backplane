//go:build linux

package hostinfo

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// These tests cover Linux-only helpers that do not require real hardware or
// external commands: file readers, IPMI state persistence, and smoke tests for
// the runtime collectors against the live host's /proc and /sys.

func TestReadTrimmed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "value")
	if err := os.WriteFile(path, []byte("  hello world  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readTrimmed(path); got != "hello world" {
		t.Errorf("readTrimmed() = %q, want %q", got, "hello world")
	}
	if got := readTrimmed(filepath.Join(dir, "missing")); got != "" {
		t.Errorf("readTrimmed(missing) = %q, want empty", got)
	}
}

func TestRunHostCmd(t *testing.T) {
	out, err := runHostCmd(10*time.Second, "sh", "-c", "printf hello-from-sh")
	if err != nil {
		t.Fatalf("runHostCmd failed: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != "hello-from-sh" {
		t.Errorf("runHostCmd output = %q, want %q", got, "hello-from-sh")
	}
	if _, err := runHostCmd(2*time.Second, "backplane-no-such-binary-xyz"); err == nil {
		t.Error("expected error for missing command")
	}
}

func TestIPMIStatePath(t *testing.T) {
	if got := ipmiStatePath(""); got != "" {
		t.Errorf("ipmiStatePath(\"\") = %q, want empty", got)
	}
	if got := ipmiStatePath("  \t "); got != "" {
		t.Errorf("ipmiStatePath(blank) = %q, want empty", got)
	}
	want := filepath.Join("/var/lib/backplane", "ipmi_probe_state.json")
	if got := ipmiStatePath("/var/lib/backplane"); got != want {
		t.Errorf("ipmiStatePath() = %q, want %q", got, want)
	}
}

func TestIPMIStateSaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := ipmiProbeState{
		Checked: true,
		HasBMC:  true,
		BMC: protocol.BMCInfo{
			IP:              "10.20.30.40",
			MAC:             "aa:bb:cc:dd:ee:ff",
			Channel:         1,
			Source:          "ipmitool",
			FirmwareVersion: "7.87",
		},
	}
	saveIPMIState(dir, want)
	got, ok := loadIPMIState(dir)
	if !ok || got != want {
		t.Fatalf("round trip = (%+v, %v), want (%+v, true)", got, ok, want)
	}
	if _, err := os.Stat(ipmiStatePath(dir)); err != nil {
		t.Fatalf("state file not written: %v", err)
	}

	// Missing file.
	if _, ok := loadIPMIState(filepath.Join(dir, "missing")); ok {
		t.Error("expected failure loading from missing file")
	}

	// Corrupt JSON.
	bad := filepath.Join(dir, "bad")
	if err := os.MkdirAll(bad, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ipmiStatePath(bad), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadIPMIState(bad); ok {
		t.Error("expected failure loading corrupt state file")
	}

	// Empty state dir is a no-op, never an error.
	saveIPMIState("", ipmiProbeState{Checked: true})
	if _, ok := loadIPMIState(""); ok {
		t.Error("expected failure loading with empty state dir")
	}
}

func TestSampleCPUUsagePctCorners(t *testing.T) {
	sampleMu.Lock()
	origHas, origTotal, origIdle := hasPrevCPU, prevCPUTotal, prevCPUIdle
	sampleMu.Unlock()
	t.Cleanup(func() {
		sampleMu.Lock()
		hasPrevCPU, prevCPUTotal, prevCPUIdle = origHas, origTotal, origIdle
		sampleMu.Unlock()
	})

	// First sample establishes the baseline and reports 0.
	sampleMu.Lock()
	hasPrevCPU, prevCPUTotal, prevCPUIdle = false, 0, 0
	sampleMu.Unlock()
	if got := sampleCPUUsagePct(); got != 0 {
		t.Fatalf("first CPU sample must report 0, got %v", got)
	}

	// Second sample must stay within [0, 100] regardless of host activity.
	if got := sampleCPUUsagePct(); got < 0 || got > 100 {
		t.Fatalf("CPU usage out of range: %v", got)
	}

	// Regressed counters (prev ahead of actual) report 0.
	sampleMu.Lock()
	hasPrevCPU = true
	prevCPUTotal, prevCPUIdle = ^uint64(0), ^uint64(0)
	sampleMu.Unlock()
	if got := sampleCPUUsagePct(); got != 0 {
		t.Fatalf("expected 0 for regressed counters, got %v", got)
	}
}

func TestCollectIfaceIPv4Map(t *testing.T) {
	ips, up := collectIfaceIPv4Map()
	if _, ok := ips["lo"]; ok {
		t.Error("loopback must be excluded from the interface IP map")
	}
	for name, list := range ips {
		if name == "" {
			t.Fatal("empty interface name in map")
		}
		for _, ip := range list {
			if !strings.Contains(ip, ".") {
				t.Errorf("expected IPv4 address, got %q on %q", ip, name)
			}
		}
	}
	for name := range up {
		if name == "" {
			t.Fatal("empty interface name in up map")
		}
	}
}

func TestSampleNetThroughputBpsCorners(t *testing.T) {
	sampleMu.Lock()
	origHas, origAt, origPer := hasPrevNet, prevNetAt, prevNetPerIface
	sampleMu.Unlock()
	t.Cleanup(func() {
		sampleMu.Lock()
		hasPrevNet, prevNetAt, prevNetPerIface = origHas, origAt, origPer
		sampleMu.Unlock()
	})

	// First call records the baseline and reports zeros.
	sampleMu.Lock()
	hasPrevNet, prevNetAt, prevNetPerIface = false, time.Time{}, nil
	sampleMu.Unlock()
	rx, tx, per := sampleNetThroughputBps()
	if rx != 0 || tx != 0 || per != nil {
		t.Fatalf("first net sample must report zeros, got rx=%v tx=%v per=%+v", rx, tx, per)
	}

	// A sample immediately afterwards falls inside the 100ms guard window.
	rx, tx, per = sampleNetThroughputBps()
	if rx != 0 || tx != 0 || per != nil {
		t.Fatalf("sample inside guard window must report zeros, got rx=%v tx=%v per=%+v", rx, tx, per)
	}

	// Older baseline with zeroed counters exercises the delta path.
	raw, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		t.Skipf("cannot read /proc/net/dev: %v", err)
	}
	prev := make(map[string][2]uint64)
	for iface := range ParseProcNetDev(string(raw)) {
		prev[iface] = [2]uint64{0, 0}
	}
	sampleMu.Lock()
	hasPrevNet = true
	prevNetAt = time.Now().Add(-5 * time.Second)
	prevNetPerIface = prev
	sampleMu.Unlock()

	rx, tx, per = sampleNetThroughputBps()
	if rx < 0 || tx < 0 {
		t.Fatalf("negative throughput: rx=%v tx=%v", rx, tx)
	}
	var sumRx, sumTx float64
	for i, it := range per {
		if it.Name == "" {
			t.Fatal("per-interface entry with empty name")
		}
		if it.RxBps < 0 || it.TxBps < 0 {
			t.Fatalf("negative per-interface throughput: %+v", it)
		}
		if i > 0 && len(per[i-1].IPs) == 0 && len(it.IPs) > 0 {
			t.Fatalf("interfaces with IPs must sort before those without: %+v", per)
		}
		sumRx += it.RxBps
		sumTx += it.TxBps
	}
	// Skipped entries always contribute zero, so aggregates equal the sums.
	if math.Abs(rx-sumRx) > 1e-6 || math.Abs(tx-sumTx) > 1e-6 {
		t.Fatalf("aggregates (%v/%v) must equal per-interface sums (%v/%v)", rx, tx, sumRx, sumTx)
	}
}

func TestCollectRuntimeStatsSmoke(t *testing.T) {
	stats := CollectRuntimeStats()
	if stats.UptimeSec == 0 {
		t.Error("expected positive uptime on a running host")
	}
	if stats.CPUUsagePct < 0 || stats.CPUUsagePct > 100 {
		t.Errorf("CPUUsagePct out of range: %v", stats.CPUUsagePct)
	}
	if stats.Load1 < 0 || stats.Load5 < 0 || stats.Load15 < 0 {
		t.Errorf("negative load averages: %v %v %v", stats.Load1, stats.Load5, stats.Load15)
	}
	if stats.NetRxBps < 0 || stats.NetTxBps < 0 {
		t.Errorf("negative net throughput: %v %v", stats.NetRxBps, stats.NetTxBps)
	}
	if len(stats.StoragePartitions) > 0 && stats.StorageTotalBytes == 0 {
		t.Error("partitions reported but storage total is zero")
	}
}

func TestCollectSummarySmoke(t *testing.T) {
	summary := CollectSummary()
	if summary.OS != runtime.GOOS {
		t.Errorf("OS = %q, want %q", summary.OS, runtime.GOOS)
	}
	if summary.Arch != runtime.GOARCH {
		t.Errorf("Arch = %q, want %q", summary.Arch, runtime.GOARCH)
	}
	if summary.CPUCores <= 0 {
		t.Errorf("CPUCores = %d, want > 0", summary.CPUCores)
	}
	if summary.Hostname == "" {
		t.Error("Hostname is empty")
	}
	tunnels := make(map[string]bool, len(summary.TunnelIPs))
	for _, ip := range summary.TunnelIPs {
		if ip == "" {
			t.Fatal("empty tunnel IP")
		}
		tunnels[ip] = true
	}
	for _, ip := range summary.PrimaryIPs {
		if ip == "" {
			t.Fatal("empty primary IP")
		}
		if tunnels[ip] {
			t.Errorf("IP %q classified as both primary and tunnel", ip)
		}
	}
}

func TestCollectStoragePartitionsSmoke(t *testing.T) {
	parts := CollectStoragePartitions()
	_, _, all := collectStorageUsage()
	if len(parts) != len(all) {
		t.Fatalf("CollectStoragePartitions returned %d entries, collectStorageUsage %d", len(parts), len(all))
	}
	for i, p := range parts {
		if p.Device == "" || p.MountPoint == "" {
			t.Errorf("partition %d missing device or mount point: %+v", i, p)
		}
		if p.TotalBytes < 64*1024*1024 {
			t.Errorf("partition %d below minimum size reported: %+v", i, p)
		}
		if i > 0 && parts[i-1].TotalBytes < p.TotalBytes {
			t.Errorf("partitions not sorted by size descending: %+v", parts)
		}
	}
}

func TestCachedLocalBMCDefaultsEmpty(t *testing.T) {
	// No discovery runs in this test binary, so the cache must stay empty.
	if got := CachedLocalBMC(); got != (protocol.BMCInfo{}) {
		t.Errorf("CachedLocalBMC() = %+v, want zero value", got)
	}
}
