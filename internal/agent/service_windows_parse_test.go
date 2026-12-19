package agent

// Tests for the untagged windows SCM parsers (service_windows_parse.go). These
// run on every GOOS (incl. linux CI) because the parser file has no build constraints.

import (
	"strings"
	"testing"
)

const winSvcCSV = "\"Name\",\"DisplayName\",\"State\",\"StartMode\",\"ProcessId\",\"Description\",\"PathName\"\n" +
	"\"bp-agent\",\"Backplane Host Agent\",\"Running\",\"Auto\",\"3499267\",\"Backplane host agent\",\"C:\\\\Program Files\\\\bp-agent\\\\bp-agent.exe\"\n" +
	"\"WinDefend\",\"Microsoft Defender Antivirus Service\",\"Stopped\",\"Auto\",\"0\",\"\",\"\"\n" +
	"\"WSearch\",\"Windows Search\",\"Paused\",\"Manual\",\"1234\",\"\"\n" +
	"\"Spooler\",\"Print Spooler\",\"Stopped\",\"Disabled\",\"0\",\"\",\"C:\\\\Windows\\\\System32\\\\spoolsv.exe\"\n" +
	"\"weird-svc\",\"Weird \"\"Quoted\"\" Svc\",\"Start Pending\",\"Auto\",\"0\",\"desc with, comma\",\"\"\n"

func TestParseWin32ServiceCSV(t *testing.T) {
	got := ParseWin32ServiceCSV(winSvcCSV)
	if len(got) != 5 {
		t.Fatalf("expected 5 services, got %d: %+v", len(got), got)
	}
	byName := map[string]WindowsService{}
	for _, s := range got {
		byName[s.Name] = s
	}
	agent, ok := byName["bp-agent"]
	if !ok {
		t.Fatalf("bp-agent missing: %+v", got)
	}
	if agent.ActiveState != "active" || agent.SubState != "running" || agent.StartMode != "auto" {
		t.Errorf("bp-agent mapping wrong: %+v", agent)
	}
	if agent.DisplayName != "Backplane Host Agent" || agent.ProcessId != 3499267 || agent.LoadState != "loaded" {
		t.Errorf("bp-agent fields wrong: %+v", agent)
	}
	if wd := byName["WinDefend"]; wd.ActiveState != "inactive" || wd.SubState != "dead" || wd.ProcessId != 0 {
		t.Errorf("WinDefend mapping wrong: %+v", wd)
	}
	if ws := byName["WSearch"]; ws.ActiveState != "active" || ws.SubState != "paused" || ws.StartMode != "manual" {
		t.Errorf("WSearch mapping wrong: %+v", ws)
	}
	if sp := byName["Spooler"]; sp.StartMode != "disabled" || sp.PathName == "" {
		t.Errorf("Spooler mapping wrong: %+v", sp)
	}
	if wq := byName["weird-svc"]; wq.ActiveState != "active" || wq.SubState != "start-pre" {
		t.Errorf("quoted/csv-embedded row wrong: %+v", wq)
	}
}

func TestParseWin32ServiceCSVEdgeCases(t *testing.T) {
	if got := ParseWin32ServiceCSV(""); got != nil {
		t.Errorf("empty input should yield nil, got %+v", got)
	}
	if got := ParseWin32ServiceCSV("not,a,csv\n"); len(got) == 0 && got != nil {
		t.Errorf("garbage input should not panic; got %+v", got)
	}
	// Rows shorter than header columns must not panic.
	got := ParseWin32ServiceCSV("\"Name\",\"DisplayName\"\n\"only-name\"\n\"full-name\",\"disp\",\"Stopped\"\n")
	for _, s := range got {
		if s.Name == "" {
			t.Fatalf("unnamed row leaked through: %+v", got)
		}
	}
}

func TestIsCoreBackplaneService(t *testing.T) {
	for _, name := range []string{"bp-agent", "BP-Agent", "bp-agent.service", "Backplaned", "bp-agent-prod", "BACKPLANE"} {
		if !isCoreBackplaneService(name) {
			t.Errorf("%q should be core backplane service", name)
		}
	}
	for _, name := range []string{"ssh-agent", "bp-agents", "backplane-ui", "WinDefend", ""} {
		if isCoreBackplaneService(name) {
			t.Errorf("%q should NOT be core backplane service", name)
		}
	}
}

func TestNormalizeAndValidateServiceName(t *testing.T) {
	// P1-10：执行身份保留精确 SCM 名（仅 trim/校验，绝不小写化/去后缀）。
	name, err := normalizeAndValidateServiceName("  bp-agent.service ")
	if err != nil || name != "bp-agent.service" {
		t.Fatalf("expected bp-agent.service, got %q err=%v", name, err)
	}
	name, err = normalizeAndValidateServiceName("  Acme.Service.service ")
	if err != nil || name != "Acme.Service.service" {
		t.Fatalf("expected Acme.Service.service, got %q err=%v", name, err)
	}
	if name, err := normalizeAndValidateServiceName("Acme.Service"); err != nil || name != "Acme.Service" {
		t.Fatalf("expected Acme.Service, got %q err=%v", name, err)
	}
	if _, err := normalizeAndValidateServiceName("   "); err == nil {
		t.Fatal("expected error for empty name")
	}
	if _, err := normalizeAndValidateServiceName(strings.Repeat("x", 201)); err == nil {
		t.Fatal("expected error for oversized name")
	}
	if _, err := normalizeAndValidateServiceName("bad\nname"); err == nil {
		t.Fatal("expected error for embedded newline")
	}
}

// TestResolveWinSCMName 验证 P1-10：执行身份解析回真实 SCM 清单——精确
// 大小写不敏感匹配优先；仅未命中且带 .service 后缀时才尝试去后缀变体；
// "Acme" 与 "Acme.Service" 共存时绝不互相顶替。
func TestResolveWinSCMName(t *testing.T) {
	inventory := []string{"Acme", "Acme.Service", "bp-agent", "Spooler"}
	if got := resolveWinSCMName("Acme.Service", inventory); got != "Acme.Service" {
		t.Fatalf("exact match must win: %q", got)
	}
	if got := resolveWinSCMName("acme.service", inventory); got != "Acme.Service" {
		t.Fatalf("case-insensitive exact match must win: %q", got)
	}
	if got := resolveWinSCMName("Acme", inventory); got != "Acme" {
		t.Fatalf("plain name must match itself: %q", got)
	}
	// 清单只有 Acme.Service 时，"Acme.Service.service" 去后缀命中。
	if got := resolveWinSCMName("Acme.Service.service", []string{"Acme.Service"}); got != "Acme.Service" {
		t.Fatalf("suffix-stripped variant must resolve: %q", got)
	}
	// R6-P2-03：去后缀回退大小写不敏感（.service / .Service / .SERVICE 同义）。
	if inv := []string{"Acme"}; true {
		for _, req := range []string{"Acme.service", "Acme.Service", "Acme.SERVICE", "Acme.SeRvIcE"} {
			if got := resolveWinSCMName(req, inv); got != "Acme" {
				t.Fatalf("case-insensitive suffix fallback must resolve %q to Acme, got %q", req, got)
			}
		}
	}
	// 无法解析时原样返回（sc.exe 报权威错误）。
	if got := resolveWinSCMName("Missing.Service", inventory); got != "Missing.Service" {
		t.Fatalf("unresolvable name must pass through: %q", got)
	}
	if got := resolveWinSCMName("Whatever", nil); got != "Whatever" {
		t.Fatalf("empty inventory must pass through: %q", got)
	}
}

func TestCheckWinServiceControlPolicy(t *testing.T) {
	for _, name := range []string{"bp-agent", "bp-agent.service", "BP-AGENT"} {
		for _, op := range []string{"stop", "disable"} {
			if async, errMsg := checkWinServiceControlPolicy(name, op); async || errMsg == "" {
				t.Fatalf("expected %s %s blocked, got async=%v err=%q", name, op, async, errMsg)
			}
		}
		if async, errMsg := checkWinServiceControlPolicy(name, "restart"); !async || errMsg != "" {
			t.Fatalf("expected %s restart async+allowed, got async=%v err=%q", name, async, errMsg)
		}
	}
	// Non-core services are unrestricted.
	for _, op := range []string{"start", "stop", "restart", "enable", "disable"} {
		if async, errMsg := checkWinServiceControlPolicy("Spooler", op); async || errMsg != "" {
			t.Fatalf("Spooler %s should be unrestricted, got async=%v err=%q", op, async, errMsg)
		}
	}
}

const winNetstatTCP = "Active Connections\n\n  Proto  Local Address          Foreign Address        State           PID\n  TCP    0.0.0.0:135            0.0.0.0:0              LISTENING       1080\n  TCP    127.0.0.1:8080         0.0.0.0:0              LISTENING       3499267\n  TCP    [::]:445               [::]:0                 LISTENING       4\n  TCP    192.168.1.5:49152     10.0.0.1:443          ESTABLISHED     3499267\n  TCP    [::1]:49153     [::1]:49152         TIME_WAIT       0\n"

const winNetstatUDP = "Active Connections\n\n  Proto  Local Address          Foreign Address        PID\n  UDP    0.0.0.0:500            *:*                    84\n  UDP    [::]:123              *:*                    1180\n"

func TestParseNetstatAnoOutput(t *testing.T) {
	tcp := ParseNetstatAnoOutput(winNetstatTCP, "tcp")
	if len(tcp) != 5 {
		t.Fatalf("expected all 5 tcp rows parsed (incl. non-listening), got %d: %+v", len(tcp), tcp)
	}
	if tcp[0].Proto != "tcp" || tcp[0].Port != 135 || tcp[0].PID != 1080 || tcp[0].Address != "0.0.0.0" {
		t.Errorf("tcp row 0 wrong: %+v", tcp[0])
	}
	if tcp[2].Address != "::" || tcp[2].Port != 445 {
		t.Errorf("ipv6 row wrong: %+v", tcp[2])
	}
	if tcp[4].Address != "::1" || tcp[4].Port != 49153 || tcp[4].PID != 0 {
		t.Errorf("TIME_WAIT row (no state column) wrong: %+v", tcp[4])
	}

	udp := ParseNetstatAnoOutput(winNetstatUDP, "udp")
	if len(udp) != 2 {
		t.Fatalf("expected 2 udp rows, got %d: %+v", len(udp), udp)
	}
	if udp[1].Address != "::" || udp[1].Port != 123 || udp[1].PID != 1180 {
		t.Errorf("udp ipv6 row wrong: %+v", udp[1])
	}
	// Wrong-proto input yields nothing (tcp rows are not udp-shaped and vice versa).
	if got := ParseNetstatAnoOutput(winNetstatTCP, "udp"); len(got) != 0 {
		t.Errorf("tcp rows must not parse as udp: %+v", got)
	}
	if got := ParseNetstatAnoOutput("", "tcp"); got != nil {
		t.Errorf("empty netstat should yield nil, got %+v", got)
	}
}

// Get-WinEvent | ConvertTo-Json -Depth 3 emits each event's metadata as a
// "Properties" array (machine, log, provider, eventID, ...) in addition to
// named fields. This fixture exercises the property-array shape.
const winEventJSONArray = `[
  {
    "MachineName": null,
    "Id": 7036,
    "Provider": {"MachineName": ".", "Log": "System", "Name": "Service Control Manager"},
    "TimeCreated": "/Date(1796661972285)/",
    "Level": 4,
    "LevelDisplayName": "Information",
    "ProcessId": 880,
    "Message": "The bp-agent service entered the running state."
  },
  {
    "Provider": {"Name": "Application Error"},
    "TimeCreated": "/Date(1796661999000-0700)/",
    "Level": 2,
    "LevelDisplayName": "Error",
    "Message": "Faulting application name: bp-agent.exe"
  },
  {
    "Provider": {"Name": "Schannel"},
    "TimeCreated": "bogus-time",
    "Level": 5,
    "Message": "   "
  }
]`

func TestParseWindowsEventLogJSON(t *testing.T) {
	got := ParseWindowsEventLogJSON(winEventJSONArray)
	if len(got) != 2 { // blank-message event skipped
		t.Fatalf("expected 2 entries, got %d: %+v", len(got), got)
	}
	e0 := got[0]
	if e0.Level != "information" || e0.Identifier != "Service Control Manager" || e0.PID != "880" {
		t.Errorf("entry 0 wrong: %+v", e0)
	}
	if e0.Time == "" {
		t.Errorf("expected parsed /Date()/ timestamp, got %+v", e0)
	}
	if !strings.Contains(e0.Message, "bp-agent") {
		t.Errorf("entry 0 message wrong: %q", e0.Message)
	}
	e1 := got[1]
	if e1.Level != "error" || e1.Identifier != "Application Error" {
		t.Errorf("entry 1 wrong: %+v", e1)
	}
}

func TestParseWindowsEventLogJSONSingleAndDegenerate(t *testing.T) {
	single := `{"Provider":{"Name":"Winlogon"},"TimeCreated":"/Date(1796661972285)/","Level":3,"Message":"single event"}`
	got := ParseWindowsEventLogJSON(single)
	if len(got) != 1 || got[0].Level != "warn" || got[0].Identifier != "Winlogon" {
		t.Fatalf("single-object parse wrong: %+v", got)
	}
	if got := ParseWindowsEventLogJSON(""); got != nil {
		t.Errorf("empty input should yield nil, got %+v", got)
	}
	if got := ParseWindowsEventLogJSON("total garbage {"); got != nil {
		t.Errorf("garbage input should yield nil, got %+v", got)
	}
}

func TestWindowsServiceCapabilities(t *testing.T) {
	caps := windowsServiceCapabilities()
	want := map[string]bool{"unit_editor": false, "start_mode": true, "restart": true, "enable_disable": true, "logs": true}
	for k, v := range want {
		if got, ok := caps[k]; !ok || got != v {
			t.Errorf("capability %q = %v (ok=%v), want %v", k, got, ok, v)
		}
	}
}
