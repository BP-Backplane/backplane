package agent

// Platform-independent kernel/system-log parsers (T-KLOG). None of these
// functions depend on build tags, so macOS ndjson / Windows Get-WinEvent JSON
// payloads can be unit-tested on any GOOS (CI runs on Linux).

import (
	"bufio"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// Source values agreed with the master (frozen contract): Linux "dmesg"/"journal-k",
// macOS "macos-log", Windows "windows-eventlog".
const (
	klogSourceDmesg      = "dmesg"
	klogSourceJournalK   = "journal-k"
	klogSourceMacOSLog   = "macos-log"
	klogSourceWindowsEvt = "windows-eventlog"
)

// darwinLevelMap maps `log show --style ndjson` messageType to syslog levels.
var darwinLevelMap = map[string]string{
	"Fault":   "crit",
	"Error":   "err",
	"Default": "info",
	"Debug":   "debug",
}

// windowsLevelMap maps Get-WinEvent LevelDisplayName to syslog levels.
var windowsLevelMap = map[string]string{
	"Critical":      "crit",
	"Error":         "err",
	"Warning":       "warn",
	"Information":   "info",
	"Verbose":       "debug",
	"SuccessAudit":  "info",
	"Audit Failure": "err",
}

// windowsLevelByNumber maps the numeric Level (1=Critical … 5=Verbose).
var windowsLevelByNumber = map[string]string{
	"1": "crit",
	"2": "err",
	"3": "warn",
	"4": "info",
	"5": "debug",
}

// ParseDarwinLogNDJSON parses the NDJSON produced by
// `log show --style ndjson` and returns up to limit trailing entries in
// chronological order. Unparseable lines are skipped; Source is always "macos-log".
func ParseDarwinLogNDJSON(raw string, limit int) []protocol.DmesgEntry {
	var out []protocol.DmesgEntry
	for _, rawLine := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(line), &doc); err != nil {
			continue
		}
		msg := strings.TrimSpace(darwinString(doc["eventMessage"]))
		if msg == "" {
			continue
		}
		lvl := darwinLevelMap[strings.TrimSpace(darwinString(doc["messageType"]))]
		if lvl == "" {
			lvl = "info"
		}
		fac := darwinString(doc["subsystem"])
		if fac == "" {
			fac = darwinString(doc["category"])
		}
		if fac == "" {
			// Fall back to the emitting binary's file name (senderImagePath).
			fac = lastPathElem(darwinString(doc["senderImagePath"]))
		}
		if fac == "" {
			fac = "kernel"
		}
		out = append(out, protocol.DmesgEntry{
			Facility: fac,
			Level:    lvl,
			Time:     normalizeDarwinTimestamp(darwinString(doc["timestamp"])),
			Message:  msg,
			Source:   klogSourceMacOSLog,
		})
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// ParseWindowsKernelEventsJSON parses Get-WinEvent output (JSON array, NDJSON
// array, or a single object / NDJSON line) and returns up to limit trailing
// entries. Source is always "windows-eventlog".
func ParseWindowsKernelEventsJSON(raw string, limit int) []protocol.DmesgEntry {
	raw = strings.TrimSpace(strings.ReplaceAll(raw, "\r\n", "\n"))
	if raw == "" {
		return nil
	}
	// Whole array / single object first (brackets intact).
	var arr []map[string]any
	if err := json.Unmarshal([]byte(raw), &arr); err == nil {
		return windowsEventsToEntries(arr, limit)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err == nil && obj != nil {
		return windowsEventsToEntries([]map[string]any{obj}, limit)
	}
	// NDJSON fallback: one object per line.
	var lines []map[string]any
	for _, rawLine := range strings.Split(raw, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(line), &doc); err == nil && doc != nil {
			lines = append(lines, doc)
		}
	}
	return windowsEventsToEntries(lines, limit)
}

func windowsEventsToEntries(arr []map[string]any, limit int) []protocol.DmesgEntry {
	var out []protocol.DmesgEntry
	for _, doc := range arr {
		msg := strings.TrimSpace(windowsString(doc["Message"]))
		if msg == "" {
			continue
		}
		lvl := ""
		if name, _ := doc["LevelDisplayName"].(string); name != "" {
			lvl = windowsLevelMap[strings.TrimSpace(name)]
		}
		if lvl == "" {
			lvl = windowsLevelByNumber[windowsString(doc["Level"])]
		}
		if lvl == "" {
			lvl = "info"
		}
		fac := windowsString(doc["ProviderName"])
		if id := strings.TrimSpace(windowsString(doc["Id"])); id != "" && fac != "" {
			fac = fac + "#" + id
		}
		out = append(out, protocol.DmesgEntry{
			Facility: fac,
			Level:    lvl,
			Time:     normalizeWindowsTimestamp(windowsString(doc["TimeCreated"])),
			Message:  msg,
			Source:   klogSourceWindowsEvt,
		})
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// ParseJournalKernelOutput parses `journalctl -k --no-pager -o short-iso` output
// (the fallback used when dmesg is unavailable). Source is always "journal-k".
// Timestamps are normalized to "2006-01-02 15:04:05" so they stay sortable and
// anchor-matchable like dmesg wall-clock times.
func ParseJournalKernelOutput(raw string, limit int) []protocol.DmesgEntry {
	var out []protocol.DmesgEntry
	for _, rawLine := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "-- ") || strings.HasPrefix(line, "Hints: ") {
			continue
		}
		// Format: "2026-07-01T10:22:33+08:00 hostname kernel: message" (or the
		// space-separated "2026-07-01 10:22:33" variant seen on some systems).
		rest := line
		ts := ""
		if c := strings.IndexByte(rest, ' '); c > 0 && !strings.Contains(rest[:c], "T") {
			// Date-only first token: try parsing "<date> <time>" together.
			if c2 := strings.IndexByte(rest[c+1:], ' '); c2 > 0 {
				if cand := strings.TrimSpace(rest[:c+1+c2]); strings.HasSuffix(cand, ":00") || strings.HasSuffix(cand, ":05") || len(cand) == 19 {
					if t, ok := parseFlexibleTimestamp(cand); ok {
						ts = t
						rest = strings.TrimSpace(rest[c+1+c2+1:])
					}
				}
			}
		}
		if ts == "" {
			if c := strings.IndexByte(rest, ' '); c > 0 {
				if t, ok := parseFlexibleTimestamp(rest[:c]); ok {
					ts = t
					rest = strings.TrimSpace(rest[c+1:])
					// Skip the optional hostname field (short-iso emits it by default).
					// c2 >= 0: a space at index 0 means rest is empty after TrimSpace.
					if c2 := strings.IndexByte(rest, ' '); c2 >= 0 {
						rest = strings.TrimSpace(rest[c2+1:])
					}
				}
			}
		}
		fac := "kernel"
		if len(rest) >= len("kernel:") && strings.EqualFold(rest[:len("kernel:")], "kernel:") {
			rest = strings.TrimSpace(rest[len("kernel:"):])
		}
		out = append(out, protocol.DmesgEntry{
			Facility: fac,
			Level:    "unknown", // short-iso carries no priority field; don't guess from keywords.
			Time:     ts,
			Message:  rest,
			Source:   klogSourceJournalK,
		})
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// parseFlexibleTimestamp tries the timestamp layouts we may receive and returns
// the normalized "2006-01-02 15:04:05" form.
func parseFlexibleTimestamp(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.000000Z0700",
		"2006-01-02 15:04:05.000000-0700",
		"2006-01-02 15:04:05.000000-07:00",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Format("2006-01-02 15:04:05"), true
		}
	}
	return "", false
}

// normalizeDarwinTimestamp converts `log show` timestamps ("2026-07-01 10:22:33.123456+0800",
// or epoch seconds) to the sortable "2006-01-02 15:04:05" form.
func normalizeDarwinTimestamp(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	// Older `log show` emits "2006-01-02 15:04:05.123456+0800" (space + no colon
	// in the zone); insert the colon so the RFC3339-style layouts match.
	if len(s) >= 5 && (s[len(s)-5] == '+' || s[len(s)-5] == '-') && strings.IndexByte(s[:len(s)-5], ' ') > 0 {
		s = s[:len(s)-5] + s[len(s)-5:len(s)-3] + ":" + s[len(s)-3:]
	}
	if t, ok := parseFlexibleTimestamp(s); ok {
		return t
	}
	if t, err := time.Parse("2006-01-02 15:04:05.000000 -0700", s); err == nil {
		return t.Format("2006-01-02 15:04:05")
	}
	if t, err := time.Parse("2006-01-02 15:04:05.000000 -0700 MST", s); err == nil {
		return t.Format("2006-01-02 15:04:05")
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return time.Unix(int64(f), 0).Format("2006-01-02 15:04:05")
	}
	return s
}

// normalizeWindowsTimestamp converts Get-WinEvent TimeCreated to RFC3339 so it
// is sortable and stable for incremental anchor matching.
func normalizeWindowsTimestamp(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.Format(time.RFC3339)
	}
	if t, err := time.Parse("2006-01-02T15:04:05.000000Z", s); err == nil {
		return t.Format(time.RFC3339)
	}
	if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
		return t.Format(time.RFC3339)
	}
	return s
}

// darwinString / windowsString coerce JSON scalars (string, number, bool) to string.
func darwinString(v any) string  { return jsonScalarString(v) }
func windowsString(v any) string { return jsonScalarString(v) }

func jsonScalarString(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(val)
	default:
		return ""
	}
}

// lastPathElem returns the final path element ("/usr/lib/libkern.dylib" -> "libkern.dylib").
func lastPathElem(s string) string {
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// readLastLines streams lines from r and returns at most maxLines trailing lines
// without buffering unbounded output in memory (returns all non-empty lines if maxLines <= 0).
func readLastLines(r io.Reader, maxLines int) ([]string, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	if maxLines <= 0 {
		var all []string
		for scanner.Scan() {
			if line := strings.TrimSpace(scanner.Text()); line != "" {
				all = append(all, line)
			}
		}
		return all, scanner.Err()
	}

	ring := make([]string, maxLines)
	count := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		ring[count%maxLines] = line
		count++
	}
	if err := scanner.Err(); err != nil && count == 0 {
		return nil, err
	}
	if count == 0 {
		return nil, nil
	}
	if count <= maxLines {
		out := make([]string, count)
		copy(out, ring[:count])
		return out, scanner.Err()
	}
	start := count % maxLines
	out := make([]string, 0, maxLines)
	out = append(out, ring[start:]...)
	out = append(out, ring[:start]...)
	return out, scanner.Err()
}
