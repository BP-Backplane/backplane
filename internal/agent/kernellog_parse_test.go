package agent

import (
	"sort"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// --- macOS `log show --style ndjson` parsing ---

func TestParseDarwinLogNDJSON(t *testing.T) {
	raw := "header noise line, not JSON\n" +
		`{"timestamp":"2026-07-01T10:22:33.123456+0800","messageType":"Fault","subsystem":"com.apple.kepler.gpus","eventMessage":"GPU Restart: GPU1","senderImagePath":"/System/Library/Extensions/IOGPUFamily.kext/Contents/MacOS/IOGPUFamily"}` + "\n" +
		`{"timestamp":"2026-07-01 10:22:34.000000+0800","messageType":"Error","category":"Network","eventMessage":"en0: link down","senderImagePath":"/System/Library/Frameworks/CoreNetworking.framework/Versions/A/CoreNetworking"}` + "\n" +
		`{"timestamp":"2026-07-01 10:22:35.000000+0800","messageType":"Default","subsystem":"com.apple.kernel","eventMessage":"kernel: uptime check ok"}` + "\n" +
		`{"timestamp":"2026-07-01 10:22:36.000000+0800","messageType":"Debug","subsystem":"com.apple.kernel","eventMessage":"kernel: debug trace"}` + "\n" +
		`{"timestamp":"2026-07-01 10:22:37.000000+0800","messageType":"Fault","eventMessage":"无 subsystem 时应回退"}` + "\n" +
		"{not json at all\n"

	entries := ParseDarwinLogNDJSON(raw, 0)
	if len(entries) != 5 {
		t.Fatalf("expected 5 entries (noise/invalid skipped), got %d: %+v", len(entries), entries)
	}
	if entries[0].Level != "crit" || entries[0].Facility != "com.apple.kepler.gpus" || entries[0].Source != "macos-log" {
		t.Fatalf("unexpected fault entry: %+v", entries[0])
	}
	// Timestamp must be normalized to the sortable "2006-01-02 15:04:05" form.
	if entries[0].Time != "2026-07-01 10:22:33" {
		t.Fatalf("timestamp not normalized: %q", entries[0].Time)
	}
	// category fallback + senderImagePath fallback to binary name.
	if entries[1].Level != "err" || entries[1].Facility != "Network" {
		t.Fatalf("unexpected error entry: %+v", entries[1])
	}
	if entries[2].Level != "info" || entries[3].Level != "debug" {
		t.Fatalf("unexpected default/debug levels: %+v %+v", entries[2], entries[3])
	}
	// No subsystem/category → facility falls back to senderImagePath basename, then "kernel".
	if entries[4].Level != "crit" || entries[4].Facility != "kernel" || entries[4].Message != "无 subsystem 时应回退" {
		t.Fatalf("unexpected fallback entry: %+v", entries[4])
	}
	for _, e := range entries {
		if e.Source != "macos-log" {
			t.Fatalf("all darwin entries must carry source macos-log, got %+v", e)
		}
	}

	limited := ParseDarwinLogNDJSON(raw, 2)
	if len(limited) != 2 || limited[1].Level != "crit" || limited[1].Message != "无 subsystem 时应回退" {
		t.Fatalf("expected trailing 2 entries, got %+v", limited)
	}

	if empty := ParseDarwinLogNDJSON("", 0); len(empty) != 0 {
		t.Fatalf("expected 0 entries for empty input, got %+v", empty)
	}
}

// --- Windows Get-WinEvent JSON parsing ---

func TestParseWindowsKernelEventsJSON(t *testing.T) {
	// JSON array form (Get-WinEvent events emitted as one JSON object per line via
	// ConvertTo-Json -Compress; this test exercises the wrapped-array variant).
	// Note: Windows paths use \\ in JSON string literals (escaped backslashes).
	arrRaw := `[` +
		`{"TimeCreated":"2026-07-01T10:22:33Z","Level":1,"LevelDisplayName":"错误","ProviderName":"disk","Id":7,"Message":"The device, \\device\\raidport1, has a bad block."},` +
		`{"TimeCreated":"2026-07-01T10:23:00Z","Level":2,"LevelDisplayName":"警告","ProviderName":"Ntfs","Id":55,"Message":"文件系统结构已损坏。 在卷 C: 上。\nCHKDSK 正在扫描...  第二行中文消息"},` +
		`{"TimeCreated":"2026-07-01T10:24:00Z","Level":3,"LevelDisplayName":"信息","ProviderName":"Tcpip","Id":4226,"Message":"TCP/IP failed"}` +
		`]`

	entries := ParseWindowsKernelEventsJSON(arrRaw, 0)
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries, got %d: %+v", len(entries), entries)
	}
	// Chinese LevelDisplayName is not in the English map → numeric Level governs (1→crit).
	if entries[0].Level != "crit" || entries[0].Facility != "disk#7" || entries[0].Source != "windows-eventlog" {
		t.Fatalf("unexpected first event: %+v", entries[0])
	}
	// Multi-line Chinese message must survive intact.
	if entries[1].Level != "err" || entries[1].Facility != "Ntfs#55" {
		t.Fatalf("unexpected second event: %+v", entries[1])
	}
	if entries[1].Message != "文件系统结构已损坏。 在卷 C: 上。\nCHKDSK 正在扫描...  第二行中文消息" {
		t.Fatalf("multi-line message mangled: %q", entries[1].Message)
	}
	if entries[2].Level != "warn" || entries[2].Facility != "Tcpip#4226" {
		t.Fatalf("unexpected third event: %+v", entries[2])
	}
	// TimeCreated must be RFC3339 for sortable anchor matching.
	if entries[0].Time != "2026-07-01T10:22:33Z" {
		t.Fatalf("timestamp not RFC3339: %q", entries[0].Time)
	}

	// LevelDisplayName mapping when present (English names).
	enRaw := `[{"TimeCreated":"2026-07-01T10:22:33+08:00","Level":1,"LevelDisplayName":"Critical","ProviderName":"WHEA-Logger","Id":17,"Message":"WHEA error"},{"TimeCreated":"2026-07-01T11:22:33+08:00","Level":5,"LevelDisplayName":"Verbose","ProviderName":"ACPI","Id":1,"Message":"verbose line"}]`
	en := ParseWindowsKernelEventsJSON(enRaw, 0)
	if len(en) != 2 || en[0].Level != "crit" || en[1].Level != "debug" {
		t.Fatalf("unexpected level mapping: %+v", en)
	}
	if en[0].Time != "2026-07-01T10:22:33+08:00" {
		t.Fatalf("offset timestamps must normalize to RFC3339, got %q", en[0].Time)
	}

	// Single object (not wrapped in array).
	single := `{"TimeCreated":"2026-07-01T10:22:33Z","Level":2,"LevelDisplayName":"Error","ProviderName":"volmgr","Id":161,"Message":"Dump file creation failed"}`
	se := ParseWindowsKernelEventsJSON(single, 0)
	if len(se) != 1 || se[0].Level != "err" || se[0].Facility != "volmgr#161" {
		t.Fatalf("unexpected single-object parse: %+v", se)
	}

	// NDJSON object-per-line (PowerShell loop output).
	nd := `{"TimeCreated":"2026-07-01T10:22:33Z","Level":1,"LevelDisplayName":"错误","ProviderName":"disk","Id":7,"Message":"bad block"}
{"TimeCreated":"2026-07-01T10:23:00Z","Level":2,"LevelDisplayName":"错误","ProviderName":"Ntfs","Id":98,"Message":"cache write failure"}`
	ne := ParseWindowsKernelEventsJSON(nd, 0)
	if len(ne) != 2 || ne[0].Level != "crit" || ne[1].Level != "err" {
		t.Fatalf("unexpected NDJSON parse: %+v", ne)
	}

	// limit keeps the trailing entries.
	limited := ParseWindowsKernelEventsJSON(arrRaw, 1)
	if len(limited) != 1 || limited[0].Facility != "Tcpip#4226" {
		t.Fatalf("expected trailing 1 entry, got %+v", limited)
	}

	// Empty / garbage input yields nothing.
	if empty := ParseWindowsKernelEventsJSON("   ", 0); len(empty) != 0 {
		t.Fatalf("expected 0 entries for empty input, got %+v", empty)
	}
	if empty := ParseWindowsKernelEventsJSON("not json", 0); len(empty) != 0 {
		t.Fatalf("expected 0 entries for garbage input, got %+v", empty)
	}

	// Events without a Message are skipped.
	skip := `[{"TimeCreated":"2026-07-01T10:22:33Z","Level":1,"LevelDisplayName":"错误","ProviderName":"disk","Id":7,"Message":""}]`
	if se := ParseWindowsKernelEventsJSON(skip, 0); len(se) != 0 {
		t.Fatalf("message-less events must be skipped, got %+v", se)
	}
}

// --- journalctl -k short-iso fallback parsing ---

func TestParseJournalKernelOutput(t *testing.T) {
	raw := "-- No entries --\n" +
		"2026-07-01T10:22:33+08:00 node01 kernel: Linux version 6.8.0\n" +
		"2026-07-01T10:22:34+08:00 node01 kernel: nvme nvme0: I/O error\n" +
		"2026-07-01T10:22:35+08:00 node01 kernel: [UFW BLOCK] IN=eth0\n" +
		"2026-07-01 10:22:36 node02 KERNEL: 无时区短格式\n"

	entries := ParseJournalKernelOutput(raw, 0)
	if len(entries) != 4 {
		t.Fatalf("expected 4 entries (banner skipped), got %d: %+v", len(entries), entries)
	}
	if entries[0].Time != "2026-07-01 10:22:33" || entries[0].Source != "journal-k" || entries[0].Level != "unknown" || entries[0].Facility != "kernel" {
		t.Fatalf("unexpected first journal entry: %+v", entries[0])
	}
	if entries[1].Message != "nvme nvme0: I/O error" || entries[1].Time != "2026-07-01 10:22:34" {
		t.Fatalf("unexpected second journal entry: %+v", entries[1])
	}
	// "KERNEL:" prefix (uppercase) also stripped; space-separated timestamp normalized.
	if entries[3].Time != "2026-07-01 10:22:36" || entries[3].Message != "node02 KERNEL: 无时区短格式" {
		t.Fatalf("unexpected uppercase/naive entry: %+v", entries[3])
	}
	for _, e := range entries {
		if e.Source != "journal-k" {
			t.Fatalf("all journal entries must carry source journal-k, got %+v", e)
		}
	}
	limited := ParseJournalKernelOutput(raw, 2)
	if len(limited) != 2 || limited[1].Message != "node02 KERNEL: 无时区短格式" {
		t.Fatalf("expected trailing 2 entries, got %+v", limited)
	}
}

// --- SliceDmesgAfterAnchor across platform parsers ---

func TestSliceDmesgAfterAnchorCrossPlatform(t *testing.T) {
	// macOS ndjson: anchor on the middle entry returns the trailing delta.
	darwinRaw := `{"timestamp":"2026-07-01 10:22:33.000000+0800","messageType":"Default","subsystem":"k","eventMessage":"one"}` + "\n" +
		`{"timestamp":"2026-07-01 10:22:34.000000+0800","messageType":"Error","subsystem":"k","eventMessage":"two"}` + "\n" +
		`{"timestamp":"2026-07-01 10:22:35.000000+0800","messageType":"Fault","subsystem":"k","eventMessage":"three"}`
	entries := ParseDarwinLogNDJSON(darwinRaw, 0)
	delta, matched := SliceDmesgAfterAnchor(entries, entries[1].Level, entries[1].Time, entries[1].Message)
	if !matched || len(delta) != 1 || delta[0].Message != "three" {
		t.Fatalf("darwin anchor slicing failed: matched=%v delta=%+v", matched, delta)
	}
	emptyDelta, matchedTail := SliceDmesgAfterAnchor(entries, entries[2].Level, entries[2].Time, entries[2].Message)
	if !matchedTail || len(emptyDelta) != 0 {
		t.Fatalf("darwin tail anchor should yield empty delta: matched=%v len=%d", matchedTail, len(emptyDelta))
	}

	// Windows JSON: anchor by RFC3339 time string.
	winRaw := `[{"TimeCreated":"2026-07-01T10:22:33Z","Level":4,"ProviderName":"disk","Id":1,"Message":"a"},{"TimeCreated":"2026-07-01T10:22:34Z","Level":2,"ProviderName":"Ntfs","Id":2,"Message":"b"},{"TimeCreated":"2026-07-01T10:22:35Z","Level":1,"ProviderName":"WHEA-Logger","Id":3,"Message":"c"}]`
	wEntries := ParseWindowsKernelEventsJSON(winRaw, 0)
	wDelta, wMatched := SliceDmesgAfterAnchor(wEntries, wEntries[0].Level, wEntries[0].Time, wEntries[0].Message)
	if !wMatched || len(wDelta) != 2 {
		t.Fatalf("windows anchor slicing failed: matched=%v delta=%+v", wMatched, wDelta)
	}
	// Missing/unknown anchor → no match, caller falls back to full list.
	if _, ok := SliceDmesgAfterAnchor(wEntries, "info", "1999-01-01T00:00:00Z", "a"); ok {
		t.Fatalf("unknown anchor must not match")
	}

	// journal-k entries: anchor matching with normalized timestamps.
	jRaw := "2026-07-01T10:22:33+08:00 node01 kernel: boot ok\n2026-07-01T10:22:34+08:00 node01 kernel: disk error\n"
	jEntries := ParseJournalKernelOutput(jRaw, 0)
	jDelta, jMatched := SliceDmesgAfterAnchor(jEntries, jEntries[0].Level, jEntries[0].Time, jEntries[0].Message)
	if !jMatched || len(jDelta) != 1 || jDelta[0].Message != "disk error" {
		t.Fatalf("journal anchor slicing failed: matched=%v delta=%+v", jMatched, jDelta)
	}
}

// TestParseDarwinLogNDJSONOldestFirst pins the ordering contract: `log show --style ndjson`
// emits oldest-first and the parser must preserve it, so the tail is always the newest
// (SliceDmesgAfterAnchor, limit slicing and dmesg_errors tail all rely on this).
func TestParseDarwinLogNDJSONOldestFirst(t *testing.T) {
	raw := `{"timestamp":"2026-07-01T10:22:35.000000+0800","messageType":"Fault","subsystem":"k","eventMessage":"newest"}` + "\n" +
		`{"timestamp":"2026-07-01T10:22:33.000000+0800","messageType":"Default","subsystem":"k","eventMessage":"oldest"}` + "\n" +
		`{"timestamp":"2026-07-01T10:22:34.000000+0800","messageType":"Error","subsystem":"k","eventMessage":"middle"}` + "\n"

	entries := ParseDarwinLogNDJSON(raw, 0)
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(entries))
	}
	// Order is preserved as emitted (oldest-first); a stable timestamp sort (as the
	// darwin handler applies) must yield ascending time with newest at the tail.
	if entries[0].Message != "newest" || entries[1].Message != "oldest" || entries[2].Message != "middle" {
		t.Fatalf("parser must preserve emitted order, got %+v", entries)
	}
	sorted := append([]protocol.DmesgEntry(nil), entries...)
	sort.SliceStable(sorted, func(i, j int) bool {
		ti, tj := sorted[i].Time, sorted[j].Time
		if ti == "" || tj == "" {
			return false
		}
		return ti < tj
	})
	if sorted[0].Message != "oldest" || sorted[1].Message != "middle" || sorted[2].Message != "newest" {
		t.Fatalf("stable sort must yield oldest-first with newest at tail, got %+v", sorted)
	}
	// Tail = newest: limit keeps the last N (newest) and anchor slicing works on sorted order.
	limited := ParseDarwinLogNDJSON(strings.Join([]string{
		`{"timestamp":"2026-07-01T10:22:33.000000+0800","messageType":"Default","subsystem":"k","eventMessage":"oldest"}`,
		`{"timestamp":"2026-07-01T10:22:34.000000+0800","messageType":"Error","subsystem":"k","eventMessage":"middle"}`,
		`{"timestamp":"2026-07-01T10:22:35.000000+0800","messageType":"Fault","subsystem":"k","eventMessage":"newest"}`,
	}, "\n"), 2)
	if len(limited) != 2 || limited[0].Message != "middle" || limited[1].Message != "newest" {
		t.Fatalf("limit must keep the newest trailing entries, got %+v", limited)
	}
	delta, matched := SliceDmesgAfterAnchor(sorted, sorted[0].Level, sorted[0].Time, sorted[0].Message)
	if !matched || len(delta) != 2 || delta[0].Message != "middle" || delta[1].Message != "newest" {
		t.Fatalf("anchor delta after oldest must be the two newest, got matched=%v delta=%+v", matched, delta)
	}
}

// TestParseWindowsKernelEventsJSONLocalizedLevel pins the real PowerShell script
// output shape: zh-CN LevelDisplayName（错误/警告/信息/严重）is not in the English
// map, so the explicit numeric Level must decide crit/err/warn/info.
func TestParseWindowsKernelEventsJSONLocalizedLevel(t *testing.T) {
	raw := `$ErrorActionPreference = 'Stop'; 的说明行不是 JSON
` +
		`{"TimeCreated":"2026-07-01T18:22:33.1234567+08:00","Level":1,"LevelDisplayName":"严重","ProviderName":"WHEA-Logger","Id":17,"Message":"硬件错误"}` + "\n" +
		`{"TimeCreated":"2026-07-01T18:23:00.0000000+08:00","Level":2,"LevelDisplayName":"错误","ProviderName":"disk","Id":7,"Message":"坏块"}` + "\n" +
		`{"TimeCreated":"2026-07-01T18:24:00.0000000+08:00","Level":3,"LevelDisplayName":"警告","ProviderName":"Ntfs","Id":98,"Message":"缓存写入失败"}` + "\n" +
		`{"TimeCreated":"2026-07-01T18:25:00.0000000+08:00","Level":4,"LevelDisplayName":"信息","ProviderName":"Tcpip","Id":4226,"Message":"正常"}`

	entries := ParseWindowsKernelEventsJSON(raw, 0)
	if len(entries) != 4 {
		t.Fatalf("expected 4 entries (preamble skipped), got %d: %+v", len(entries), entries)
	}
	wantLevels := []string{"crit", "err", "warn", "info"}
	for i, want := range wantLevels {
		if entries[i].Level != want {
			t.Fatalf("entry %d level = %q, want %q (localized display name must fall back to numeric Level): %+v", i, entries[i].Level, want, entries[i])
		}
		if entries[i].Source != klogSourceWindowsEvt || entries[i].Facility == "" {
			t.Fatalf("entry %d missing source/facility: %+v", i, entries[i])
		}
	}
	// .NET 'o' round-trip format with +08:00 offset must normalize to RFC3339.
	if entries[0].Time != "2026-07-01T18:22:33.1234567+08:00" && !strings.HasPrefix(entries[0].Time, "2026-07-01T18:22:33") {
		t.Fatalf("unexpected normalized time: %q", entries[0].Time)
	}
	// English display names still map directly.
	enRaw := `[{"TimeCreated":"2026-07-01T10:22:33Z","Level":1,"LevelDisplayName":"Critical","ProviderName":"WHEA-Logger","Id":17,"Message":"hw"},{"TimeCreated":"2026-07-01T10:23:00Z","Level":3,"LevelDisplayName":"Warning","ProviderName":"ACPI","Id":1,"Message":"warn"}]`
	en := ParseWindowsKernelEventsJSON(enRaw, 0)
	if len(en) != 2 || en[0].Level != "crit" || en[1].Level != "warn" {
		t.Fatalf("unexpected english level mapping: %+v", en)
	}
}

// TestParseJournalKernelOutputNoHost pins lines without a hostname field (some
// journalctl configurations) so the optional-host skip does not eat the message.
func TestParseJournalKernelOutputNoHost(t *testing.T) {
	raw := "2026-07-01T10:22:33+08:00 kernel: boot ok\n2026-07-01T10:22:34+08:00 kernel: disk error\n"
	entries := ParseJournalKernelOutput(raw, 0)
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d: %+v", len(entries), entries)
	}
	if entries[0].Message != "boot ok" || entries[0].Time != "2026-07-01 10:22:33" {
		t.Fatalf("hostless line must keep its message: %+v", entries[0])
	}
	if entries[1].Message != "disk error" {
		t.Fatalf("unexpected second hostless entry: %+v", entries[1])
	}
}

func TestReadLastLines(t *testing.T) {
	raw := "line1\n\nline2\nline3\nline4\nline5\n"
	lines, err := readLastLines(strings.NewReader(raw), 3)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(lines) != 3 || lines[0] != "line3" || lines[1] != "line4" || lines[2] != "line5" {
		t.Fatalf("unexpected tail ring lines: %+v", lines)
	}

	all, err := readLastLines(strings.NewReader("a\nb\n"), 5)
	if err != nil || len(all) != 2 || all[0] != "a" || all[1] != "b" {
		t.Fatalf("unexpected short input lines: %+v (err=%v)", all, err)
	}
}
