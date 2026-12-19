package agent

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// WindowsService is one SCM service mapped onto the cross-platform ServiceUnit
// compatibility shape (Name/LoadState/ActiveState/SubState plus the frozen
// display_name / start_mode fields from web/src/types/backplane.ts).
type WindowsService struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Description string `json:"description,omitempty"`
	LoadState   string `json:"load_state"`
	ActiveState string `json:"active_state"`
	SubState    string `json:"sub_state"`
	StartMode   string `json:"start_mode"`
	ProcessId   int    `json:"main_pid,omitempty"`
	PathName    string `json:"path_name,omitempty"`
	TCPConns    int    `json:"tcp_conns,omitempty"`
}

// winSvcHeader is the canonical ConvertTo-Csv header emitted by the collector
// PowerShell command; rows are matched to columns by this header, so a
// reordered Select-Object list still parses correctly.
var winSvcHeader = []string{"Name", "DisplayName", "State", "StartMode", "ProcessId", "Description", "PathName"}

// winStateMap maps Win32_Service State values to systemd-like active/sub states
// (the web UI keys its status badges off load_state/active_state).
var winStateMap = map[string]struct{ active, sub string }{
	"ok":               {"active", "running"},
	"running":          {"active", "running"},
	"stopped":          {"inactive", "dead"},
	"paused":           {"active", "paused"},
	"start pending":    {"active", "start-pre"},
	"stop pending":     {"inactive", "stop-pre"},
	"continue pending": {"active", "continue-pre"},
	"unknown":          {"unknown", "unknown"},
}

// winStartModeMap maps Win32_Service StartMode values to the frozen start_mode
// vocabulary ("auto"|"manual"|"disabled"). SCM has no distinct "enabled"/"static"
// notion, so enabled services surface as "auto".
var winStartModeMap = map[string]string{
	"auto":     "auto",
	"manual":   "manual",
	"disabled": "disabled",
}

// Sentinel errors keep normalizeAndValidateServiceName allocation-free and give
// tests stable match targets.
var (
	errWinServiceNameRequired = errors.New("请指定服务名称")
	errWinServiceNameTooLong  = errors.New("服务名称过长")
	errWinServiceNameInvalid  = errors.New("无效的服务名称")
	errWinBadHostPort         = errors.New("无效的监听地址")
)

// ParseWin32ServiceCSV parses the ConvertTo-Csv output of Win32_Service.
// Blank, short, or headerless rows are skipped; missing fields fall back to
// "unknown" so the UI never renders an empty state column.
func ParseWin32ServiceCSV(raw string) []WindowsService {
	r := csv.NewReader(strings.NewReader(strings.ReplaceAll(raw, "\r\n", "\n")))
	r.FieldsPerRecord = -1 // PowerShell may emit ragged rows on quoting edge cases
	rows, err := r.ReadAll()
	if err != nil {
		return nil
	}
	// Columns are matched by header name (case-insensitive). If the first row
	// is not the canonical header, it is treated as data and the canonical
	// column order is assumed.
	header := winSvcHeader
	if len(rows) > 0 && len(rows[0]) > 0 && strings.EqualFold(strings.TrimSpace(rows[0][0]), winSvcHeader[0]) {
		header = rows[0]
	}
	var out []WindowsService
	for _, row := range rows {
		if len(row) == 0 {
			continue
		}
		get := func(name string) string {
			for j, h := range header {
				if strings.EqualFold(strings.TrimSpace(h), name) && j < len(row) {
					return strings.TrimSpace(row[j])
				}
			}
			return ""
		}
		name := get("Name")
		if name == "" || strings.EqualFold(name, "Name") {
			continue // header row (or unnamed row) — never a service
		}
		state := strings.ToLower(get("State"))
		mapped, ok := winStateMap[state]
		if !ok {
			mapped = struct{ active, sub string }{"unknown", "unknown"}
		}
		startModeRaw := strings.ToLower(strings.TrimSpace(get("StartMode")))
		startMode, ok2 := winStartModeMap[startModeRaw]
		if !ok2 {
			startMode = startModeRaw
		}
		pid, _ := strconv.Atoi(get("ProcessId"))
		out = append(out, WindowsService{
			Name:        name,
			DisplayName: get("DisplayName"),
			Description: get("Description"),
			LoadState:   "loaded",
			ActiveState: mapped.active,
			SubState:    mapped.sub,
			StartMode:   startMode,
			ProcessId:   pid,
			PathName:    get("PathName"),
		})
	}
	return out
}

// isCoreBackplaneService reports whether a Windows service name hosts
// Backplane itself (and must therefore be protected from stop/disable).
// Matching is case-insensitive and tolerates both the ".service"-style suffix
// used by Linux deployments (for uniform master UI) and plain SCM names.
func isCoreBackplaneService(name string) bool {
	base := strings.ToLower(strings.TrimSpace(name))
	base = strings.TrimSuffix(base, ".service")
	switch base {
	case "bp-agent", "backplaned", "bp-agent-prod", "backplane":
		return true
	}
	return false
}

// normalizeAndValidateServiceName trims and validates an SCM service name
// coming from a master command. The exact (trimmed) name is the execution
// identity: P1-10 keeps the lossy protocol.NormalizeServiceUnitForOS folding
// (lowercase + repeated ".service" stripping) for scheduler lock keys only —
// here "Acme.Service" must stay "Acme.Service" so it never collapses onto a
// different SCM service ("Acme") that merely shares the normalized form.
// Names are matched against the real SCM inventory at runtime (see
// resolveWinSCMName), so the local charset check is lenient.
func normalizeAndValidateServiceName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errWinServiceNameRequired
	}
	if len(name) > 200 {
		return "", errWinServiceNameTooLong
	}
	if strings.ContainsAny(name, "\t\r\n") {
		return "", errWinServiceNameInvalid
	}
	return name, nil
}

// trimServiceSuffixFold removes a trailing ".service" suffix case-insensitively
// (handles ".service", ".Service", ".SERVICE", ...). R6-P2-03: the display-suffix
// fallback must match the case-insensitive exact matching above.
func trimServiceSuffixFold(s string) string {
	const suffix = ".service"
	if len(s) > len(suffix) && strings.EqualFold(s[len(s)-len(suffix):], suffix) {
		return s[:len(s)-len(suffix)]
	}
	return s
}

// resolveWinSCMName resolves a requested service name against the discovered
// SCM inventory (P1-10): an exact case-insensitive match wins and the
// inventory's spelling is preserved. If the name is not found and carries a
// ".service" display suffix (any case, R6-P2-03), the suffix-stripped variant
// (repeatedly stripped until stable, case-insensitively) is matched the same
// way. Unresolvable names are returned unchanged so sc.exe reports the
// authoritative error.
func resolveWinSCMName(name string, inventory []string) string {
	for _, n := range inventory {
		if strings.EqualFold(n, name) {
			return n
		}
	}
	candidate := name
	for {
		stripped := trimServiceSuffixFold(candidate)
		if strings.EqualFold(stripped, candidate) {
			break
		}
		candidate = stripped
		for _, n := range inventory {
			if strings.EqualFold(n, candidate) {
				return n
			}
		}
	}
	return name
}

// checkWinServiceControlPolicy enforces the core-service protection: bp-agent
// itself may only be restarted (async so the Yamux response frame is written
// before the service actually goes down); stop/disable are refused outright.
func checkWinServiceControlPolicy(name, op string) (asyncRestart bool, errMsg string) {
	if !isCoreBackplaneService(name) {
		return false, ""
	}
	switch op {
	case "stop", "disable":
		return false, "禁止停止或禁用 Backplane 核心服务 (" + name + ")，仅允许重启"
	case "restart":
		return true, ""
	default:
		return false, ""
	}
}

// ParseNetstatAnoOutput parses `netstat -ano -p tcp` / `netstat -ano -p udp`
// output into PortBinding entries. Column layouts are fixed per protocol:
// tcp rows are "TCP <local> <foreign> <state> <pid>", udp rows are
// "UDP <local> <foreign> <pid>". Non-LISTENING tcp states are included —
// callers filter as needed.
func ParseNetstatAnoOutput(raw string, proto string) []protocol.PortBinding {
	var out []protocol.PortBinding
	for _, rawLine := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		fields := strings.Fields(rawLine)
		if len(fields) == 0 || !strings.EqualFold(fields[0], proto) {
			continue
		}
		var local, pidStr string
		if proto == "udp" {
			// udp rows: "UDP <local> <foreign> <pid>"
			if len(fields) != 4 {
				continue
			}
			local, pidStr = fields[1], fields[3]
		} else {
			// tcp rows carry a State column when listening/established
			// ("TCP <local> <foreign> <state> <pid>"), but transient states
			// like TIME_WAIT/CLOSE_WAIT omit it ("TCP <local> <foreign> <pid").
			// Strip the optional state token, then require <proto> <local> <foreign> <pid>.
			if len(fields) == 5 && isWinTCPState(fields[3]) {
				fields = []string{fields[0], fields[1], fields[2], fields[4]}
			}
			if len(fields) != 4 {
				continue
			}
			local, pidStr = fields[1], fields[3]
		}
		addr, port, err := splitWindowsHostPort(local)
		if err != nil || port <= 0 || port > 65535 {
			continue
		}
		pid, _ := strconv.Atoi(pidStr)
		out = append(out, protocol.PortBinding{
			Proto:   proto,
			Address: addr,
			Port:    port,
			PID:     pid,
		})
	}
	return out
}

// isWinTCPState reports whether s is a known Windows netstat TCP state token.
// Only used to disambiguate the optional State column on tcp rows.
func isWinTCPState(s string) bool {
	switch strings.ToUpper(s) {
	case "LISTENING", "ESTABLISHED", "SYN_SENT", "SYN_RECEIVED", "FIN_WAIT_1", "FIN_WAIT_2",
		"CLOSE_WAIT", "CLOSING", "TIME_WAIT", "CLOSED", "DELETE_TCB", "BOUND":
		return true
	}
	return false
}

// splitWindowsHostPort splits netstat local addresses like "0.0.0.0:445",
// "[::]:135", "192.168.1.5:8080". IPv6 brackets are stripped for display.
func splitWindowsHostPort(local string) (string, int, error) {
	i := strings.LastIndexByte(local, ':')
	if i <= 0 {
		return "", 0, errWinBadHostPort
	}
	port, err := strconv.Atoi(local[i+1:])
	if err != nil {
		return "", 0, err
	}
	addr := strings.Trim(local[:i], "[]")
	return addr, port, nil
}

// winEventJSON is one Get-WinEvent result item as emitted by ConvertTo-Json.
type winEventJSON struct {
	TimeCreated string `json:"TimeCreated"`
	Level       any    `json:"Level"`
	LevelName   string `json:"LevelDisplayName"`
	PID         any    `json:"ProcessId"`
	Provider    struct {
		MachineName string `json:"MachineName"`
		Provider    string `json:"Name"`
		Log         string `json:"Log"`
	} `json:"Provider"`
	Message string `json:"Message"`
}

// ParseWindowsEventLogJSON parses `Get-WinEvent ... | ConvertTo-Json -Depth 3`
// output (a JSON array of event objects, or a single object for one event)
// into ServiceLogEntry rows. TimeCreated arrives as "/Date(millis)/"
// (JavaScript DateTime converter) or as a plain locale string; both accepted.
func ParseWindowsEventLogJSON(raw string) []ServiceLogEntry {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var list []winEventJSON
	if err := json.Unmarshal([]byte(raw), &list); err == nil {
		return winEventsToLogEntries(list)
	}
	var one winEventJSON
	if err := json.Unmarshal([]byte(raw), &one); err != nil {
		return nil
	}
	return winEventsToLogEntries([]winEventJSON{one})
}

func winEventsToLogEntries(list []winEventJSON) []ServiceLogEntry {
	out := make([]ServiceLogEntry, 0, len(list))
	for _, ev := range list {
		if strings.TrimSpace(ev.Message) == "" {
			continue
		}
		entry := ServiceLogEntry{
			Time:       parseWinEventTime(ev.TimeCreated),
			Level:      winEventLevel(ev),
			Identifier: strings.TrimSpace(ev.Provider.Provider),
			Message:    strings.TrimSpace(ev.Message),
		}
		if pid := winEventPID(ev.PID); pid > 0 && pid <= int64(^uint(0)>>1) {
			entry.PID = strconv.Itoa(int(pid))
		}
		out = append(out, entry)
	}
	return out
}

// winEventLevelLabels maps Windows event Level values to the ServiceLogEntry
// level vocabulary shared with the journald/dmesg parsers.
var winEventLevelLabels = map[int64]string{
	1: "crit",
	2: "err",
	3: "warn",
	4: "info",
	0: "info", // informational
	5: "debug",
}

func winEventLevel(ev winEventJSON) string {
	if ev.LevelName != "" {
		return strings.ToLower(strings.TrimSpace(ev.LevelName))
	}
	switch v := ev.Level.(type) {
	case float64:
		if l, ok := winEventLevelLabels[int64(v)]; ok {
			return l
		}
		return "unknown"
	case string:
		return strings.ToLower(strings.TrimSpace(v))
	default:
		return "unknown"
	}
}

func winEventPID(v any) int64 {
	switch p := v.(type) {
	case float64:
		return int64(p)
	case string:
		n, _ := strconv.ParseInt(p, 10, 64)
		return n
	default:
		return 0
	}
}

// parseWinEventTime accepts "/Date(millis)/", "/Date(millis-0700)/", and
// "2006-01-02 15:04:05"-style strings, normalizing to local "2006-01-02 15:04:05".
func parseWinEventTime(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "/Date(") {
		end := strings.IndexByte(s, ')')
		if end > 6 {
			if millis, err := strconv.ParseInt(s[6:end], 10, 64); err == nil && millis > 0 {
				return time.UnixMilli(millis).Local().Format("2006-01-02 15:04:05")
			}
		}
		return ""
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04:05Z",
		time.RFC1123Z,
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Local().Format("2006-01-02 15:04:05")
		}
	}
	return s
}

// windowsServiceCapabilities is the frozen capability map for SCM: no unit
// file editor, but start-mode control, restart, enable/disable, and event-log
// reads are all supported.
func windowsServiceCapabilities() map[string]bool {
	return map[string]bool{
		"unit_editor":    false,
		"start_mode":     true,
		"restart":        true,
		"enable_disable": true,
		"logs":           true,
	}
}
