package agent

import "testing"

func TestParseDmesgOutput(t *testing.T) {
	raw := `kern  :info  : [Mon Dec  7 22:00:01 2026] Linux version 6.8.0
kern  :warn  : [Mon Dec  7 22:00:02 2026] nvme0: temperature threshold approaching
kern  :err   : [Mon Dec  7 22:00:03 2026] NVRM: Xid (PCI:0000:1c:00): 79, GPU fallen off the bus
daemon:notice: [Mon Dec  7 22:00:04 2026] systemd-udevd[123]: renamed eth0`

	entries := ParseDmesgOutput(raw, true, 10)
	if len(entries) != 4 {
		t.Fatalf("expected 4 entries, got %d", len(entries))
	}
	if entries[0].Level != "info" || entries[0].Facility != "kern" || entries[0].Time != "Mon Dec  7 22:00:01 2026" {
		t.Fatalf("unexpected first entry: %+v", entries[0])
	}
	if entries[2].Level != "err" || entries[2].Message != "NVRM: Xid (PCI:0000:1c:00): 79, GPU fallen off the bus" {
		t.Fatalf("unexpected err entry: %+v", entries[2])
	}
	if entries[3].Facility != "daemon" || entries[3].Level != "notice" {
		t.Fatalf("unexpected daemon entry: %+v", entries[3])
	}

	limited := ParseDmesgOutput(raw, true, 2)
	if len(limited) != 2 || limited[0].Level != "err" {
		t.Fatalf("expected last 2 entries, got %+v", limited)
	}

	unlimited := ParseDmesgOutput(raw, true, 0)
	if len(unlimited) != 4 {
		t.Fatalf("expected all 4 entries when limit=0, got %d", len(unlimited))
	}

	delta, matched := SliceDmesgAfterAnchor(unlimited, unlimited[1].Level, unlimited[1].Time, unlimited[1].Message)
	if !matched || len(delta) != 2 || delta[0].Level != "err" {
		t.Fatalf("expected 2 incremental delta entries after index 1, got matched=%v delta=%+v", matched, delta)
	}
	emptyDelta, matchedEnd := SliceDmesgAfterAnchor(unlimited, unlimited[3].Level, unlimited[3].Time, unlimited[3].Message)
	if !matchedEnd || len(emptyDelta) != 0 {
		t.Fatalf("expected 0 delta entries at tail, got matched=%v len=%d", matchedEnd, len(emptyDelta))
	}
}

func TestParseDmesgRawPriority(t *testing.T) {
	raw := "<3>[   12.345678] nvme nvme0: I/O error\n<6>[   13.000000] usb 1-1: 0 errors detected\nplain line without prefix\n"
	entries := ParseDmesgOutput(raw, false, 0)
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(entries))
	}
	if entries[0].Level != "err" || entries[0].Facility != "kern" || entries[0].Time != "12.345678" || entries[0].Message != "nvme nvme0: I/O error" {
		t.Fatalf("unexpected raw entry 0: %+v", entries[0])
	}
	if entries[1].Level != "info" {
		t.Fatalf("'0 errors' line must keep its real info level, got %+v", entries[1])
	}
	if entries[2].Level != "unknown" {
		t.Fatalf("line without priority must be unknown, got %+v", entries[2])
	}
}
