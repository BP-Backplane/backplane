// Darwin (launchd) plist / launchctl / `log show` output parsing plus policy
// guards. The parsers are intentionally untagged (pure string/JSON logic with
// no platform APIs) so they compile and unit-test on every GOOS; only
// service_darwin.go / command_service_darwin.go carry //go:build darwin.

package agent

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// LaunchdInfo is one parsed launchd job from `launchctl list` (user or system domain).
// Status/LastExitStatus are kept as raw strings: "-" means "never run / no
// data" and negative numbers are meaningful, so int parsing would lose signal.
type LaunchdInfo struct {
	Label            string   `json:"label"`
	PID              string   `json:"pid,omitempty"`
	Status           string   `json:"status,omitempty"`
	LastExitStatus   string   `json:"last_exit_status,omitempty"`
	ProgramArguments []string `json:"program_arguments,omitempty"`
}

// LaunchdJobDetail is one parsed launchd plist exported via
// `plutil -convert json -o - <path>`.
type LaunchdJobDetail struct {
	Label             string   `json:"label,omitempty"`
	ProgramArguments  []string `json:"program_arguments,omitempty"`
	Program           string   `json:"program,omitempty"`
	Disabled          bool     `json:"disabled,omitempty"`
	RunAtLoad         bool     `json:"run_at_load,omitempty"`
	KeepAlive         bool     `json:"keep_alive,omitempty"`
	StandardOutPath   string   `json:"standard_out_path,omitempty"`
	StandardErrorPath string   `json:"standard_error_path,omitempty"`
}

// coreLaunchdLabels lists the labels Backplane itself must never stop/disable.
var coreLaunchdLabels = map[string]bool{ //nolint:unused // 仅 darwin 构建（service_darwin.go / service_darwin_test.go）使用
	"cn.itouc.backplane.bp-agent": true,
	"bp-agent":                    true,
}

// isCoreBackplaneLabel reports whether label runs Backplane itself.
func isCoreBackplaneLabel(label string) bool { //nolint:unused // 仅 darwin 构建（service_darwin.go / service_darwin_test.go）使用
	return coreLaunchdLabels[strings.TrimSpace(label)]
}

// checkLaunchdControlPolicy mirrors checkServiceControlPolicy for launchd
// labels: the core agent label may be restarted (kickstart -k) but never
// stopped (bootout) or disabled. Returns asyncRestart so the caller can answer
// before the agent process itself is restarted.
func checkLaunchdControlPolicy(label, op string) (asyncRestart bool, errMsg string) { //nolint:unused // 仅 darwin 构建（service_darwin.go / service_darwin_test.go）使用
	if !isCoreBackplaneLabel(label) {
		return false, ""
	}
	switch op {
	case "stop", "disable":
		return false, fmt.Sprintf("禁止停止或禁用 Backplane 核心服务 (%s)，仅允许重启", label)
	case "restart":
		return true, ""
	default:
		return false, ""
	}
}

// isSystemLibraryPath reports whether path lives under a SIP-protected area
// (read-only on any modern macOS), so launchd plists there must never be
// rewritten.
func isSystemLibraryPath(path string) bool { //nolint:unused // 仅 darwin 构建（service_darwin.go / service_darwin_test.go）使用
	p := path
	if i := strings.Index(p, "?in="); i >= 0 {
		// plutil may emit `?in=` paths for universal binaries; strip the suffix.
		p = p[:i]
	}
	return strings.HasPrefix(p, "/System/")
}

// checkLaunchdPlistPathPolicy rejects writes targeting SIP-protected locations
// (/System/...) or read-only LaunchServices databases.
func checkLaunchdPlistPathPolicy(path string) error { //nolint:unused // 仅 darwin 构建（service_darwin.go / service_darwin_test.go）使用
	p := strings.TrimSpace(path)
	if p == "" {
		return fmt.Errorf("请指定 plist 文件路径")
	}
	if !strings.HasPrefix(p, "/") {
		return fmt.Errorf("plist 路径必须是绝对路径: %q", p)
	}
	if isSystemLibraryPath(p) {
		return fmt.Errorf("SIP 保护路径禁止改写: %s", p)
	}
	if strings.HasPrefix(p, "/Library/Preferences/com.apple.LaunchServices/") {
		return fmt.Errorf("LaunchServices 数据库禁止直接改写: %s", p) //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}
	if strings.HasSuffix(p, ".plist") {
		return nil
	}
	return fmt.Errorf("仅支持 .plist 文件: %q", p)
}

// launchctlLabelPattern matches the third column of `launchctl list` output;
// labels may contain digits, dots, hyphens, underscores, and colons (domain
// prefixes) but no whitespace.
var launchctlLabelPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)

// ParseLaunchctlList parses the whitespace table of `launchctl list` into a
// map keyed by label. Both PID and LastExitStatus print "-" when unavailable.
func ParseLaunchctlList(output string) map[string]LaunchdInfo {
	out := make(map[string]LaunchdInfo)
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		fields := strings.Fields(strings.TrimSpace(rawLine))
		if len(fields) != 3 {
			continue
		}
		label := fields[2]
		if label == "" || label == "-" || !launchctlLabelPattern.MatchString(label) {
			continue
		}
		out[label] = LaunchdInfo{
			Label:          label,
			PID:            fields[0],
			Status:         fields[1],
			LastExitStatus: "-",
		}
	}
	return out
}

// mergeLaunchctlStatus merges `launchctl print <domain>/<label>` status fields
// (state, "last exit code = N") into the parsed `launchctl list` table. It is
// called by the snapshot path (service_darwin.go) for jobs whose `launchctl
// list` second column is a signal number: the authoritative LastExitStatus
// then comes from `launchctl print` instead of the signal column.
func mergeLaunchctlStatus(infos map[string]LaunchdInfo, printOut string) { //nolint:unused // 仅 darwin 构建（service_darwin.go / service_darwin_test.go）使用
	for _, block := range strings.Split(strings.ReplaceAll(printOut, "\r\n", "\n"), "\n\n") {
		label := ""
		state := ""
		lastExit := ""
		for _, rawLine := range strings.Split(block, "\n") {
			k, v, ok := strings.Cut(strings.TrimSpace(rawLine), "=")
			if !ok {
				continue
			}
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			switch k {
			case "path":
				if seg, ok := lastPathSegment(v); ok {
					label = seg
				}
			case "state":
				state = v
			case "last exit code":
				if v != "" {
					lastExit = v
				}
			}
		}
		if label == "" {
			continue
		}
		if info, ok := infos[label]; ok {
			if state != "" {
				info.Status = state
			}
			if lastExit != "" {
				info.LastExitStatus = lastExit
			}
			infos[label] = info
		}
	}
}

func lastPathSegment(v string) (string, bool) { //nolint:unused // 仅 darwin 构建（service_darwin.go / service_darwin_test.go）使用
	i := strings.LastIndexByte(v, '/')
	if i < 0 || i+1 >= len(v) {
		return "", false
	}
	return v[i+1:], true
}

// ParseLaunchdPlistJSON parses plist JSON exported by `plutil -convert json`.
// Plutil maps plist keys to JSON objects and values keep their plist type;
// KeepAlive may be a bool, number, dict, or array — any non-empty form means
// "restart on exit".
func ParseLaunchdPlistJSON(data string) (*LaunchdJobDetail, error) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(data), &doc); err != nil {
		return nil, fmt.Errorf("解析 plist JSON 失败: %w", err)
	}
	if len(doc) == 0 {
		return nil, fmt.Errorf("plist 内容为空或缺少根对象")
	}
	detail := &LaunchdJobDetail{}
	if s, ok := doc["Label"].(string); ok {
		detail.Label = s
	}
	detail.ProgramArguments = plistStringArray(doc["ProgramArguments"])
	if s, ok := doc["Program"].(string); ok {
		detail.Program = s
	}
	if b, ok := doc["Disabled"].(bool); ok {
		detail.Disabled = b
	}
	if b, ok := doc["RunAtLoad"].(bool); ok {
		detail.RunAtLoad = b
	}
	detail.KeepAlive = plistTruthy(doc["KeepAlive"])
	if s, ok := doc["StandardOutPath"].(string); ok {
		detail.StandardOutPath = s
	}
	if s, ok := doc["StandardErrorPath"].(string); ok {
		detail.StandardErrorPath = s
	}
	return detail, nil
}

// RenderLaunchdDisabledJSON rewrites the Disabled key of a plutil-exported plist
// JSON document, preserving every other key and its plist value type. Returns
// valid JSON to feed back through `plutil -convert xml1 -o <path> -`.
func RenderLaunchdDisabledJSON(data string, disabled bool) (string, error) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(data), &doc); err != nil {
		return "", fmt.Errorf("解析 plist JSON 失败: %w", err)
	}
	if len(doc) == 0 {
		return "", fmt.Errorf("plist 内容为空或缺少根对象")
	}
	if disabled {
		doc["Disabled"] = true
	} else {
		delete(doc, "Disabled")
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("序列化 plist JSON 失败: %w", err)
	}
	return string(out), nil
}

func plistStringArray(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func plistTruthy(v any) bool {
	switch val := v.(type) {
	case nil:
		return false
	case bool:
		return val
	case float64:
		return val != 0
	case string:
		return true
	case map[string]any:
		return len(val) > 0
	case []any:
		return true
	default:
		return true
	}
}

// ParseLaunchdLogShowNDJSON parses NDJSON lines produced by
// `log show --style ndjson`. Log-level mapping uses messageType (debug 16 /
// info 2 / default 0) plus the message text as a heuristic; entries whose
// sender matches `wantIdentifier` (case-insensitive substring) are preferred —
// pass "" to keep everything.
func ParseLaunchdLogShowNDJSON(output string, wantIdentifier string, limit int) []ServiceLogEntry {
	var entries []ServiceLogEntry
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(line), &doc); err != nil {
			continue
		}
		msg, _ := doc["eventMessage"].(string)
		msg = strings.TrimRight(strings.TrimSpace(msg), "\n")
		if msg == "" {
			continue
		}
		ident, _ := doc["sender"].(string)
		if wantIdentifier != "" && !strings.Contains(strings.ToLower(ident), strings.ToLower(wantIdentifier)) {
			continue
		}
		ts := ""
		if rawTS, ok := doc["timestamp"].(string); ok && rawTS != "" {
			if t, err := parseDarwinTimestamp(rawTS); err == nil {
				ts = t.Local().Format("2006-01-02 15:04:05")
			}
		}
		pid := ""
		switch p := doc["processID"].(type) {
		case float64:
			if p > 0 {
				pid = strconv.Itoa(int(p))
			}
		case string:
			pid = p
		}
		level := launchdLogLevel(doc["messageType"], msg)
		entries = append(entries, ServiceLogEntry{
			Time:       ts,
			Level:      level,
			PID:        pid,
			Identifier: ident,
			Message:    msg,
		})
	}
	if limit > 0 && len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	return entries
}

// parseDarwinTimestamp accepts the two `log show --style ndjson` timestamp
// shapes: "2026-02-14 10:01:02.123456+0800" and ISO-8601.
func parseDarwinTimestamp(s string) (time.Time, error) {
	formats := []string{"2006-01-02 15:04:05.000000-0700", time.RFC3339Nano}
	for _, f := range formats {
		if t, err := time.Parse(f, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized timestamp %q", s)
}

func launchdLogLevel(messageType any, msg string) string {
	if n, ok := messageType.(float64); ok && n == 16 {
		return "debug"
	}
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "fault"), strings.Contains(low, "crash"),
		strings.Contains(low, "error"), strings.Contains(low, "fail"),
		strings.Contains(low, "denied"):
		return "err"
	case strings.Contains(low, "warn"):
		return "warn"
	default:
		return "info"
	}
}

// OpenRC pure parsing/policy logic (ParseOpenrcStatusLine, ParseOpenrcStatusList,
// parseOpenrcBootDefault, mergeOpenrcServices, normalizeOpenrcServiceName,
// checkOpenrcControlPolicy) and the capability tables / SortLaunchdServices
// live in service_openrc_parse.go (untagged, cross-platform testable); only
// launchd plist/launchctl/`log show` parsing stays in this file.
