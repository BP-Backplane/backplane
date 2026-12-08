package agent

import (
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"testing"
)

func TestNormalizeAndValidateUnitName(t *testing.T) {
	u, err := normalizeAndValidateUnitName("bp-agent")
	if err != nil || u != "bp-agent.service" {
		t.Fatalf("expected bp-agent.service, got %q err=%v", u, err)
	}
	u, err = normalizeAndValidateUnitName("getty@tty1.service")
	if err != nil || u != "getty@tty1.service" {
		t.Fatalf("expected getty@tty1.service, got %q err=%v", u, err)
	}
	for _, bad := range []string{"", "-v", "../etc/passwd", "foo.socket", "bad unit.service", "foo;rm"} {
		if _, err := normalizeAndValidateUnitName(bad); err == nil {
			t.Fatalf("expected error for invalid unit %q", bad)
		}
	}

	for _, unit := range []string{"bp-agent.service", "backplaned.service"} {
		for _, op := range []string{"stop", "disable"} {
			if _, errMsg := checkServiceControlPolicy(unit, op); errMsg == "" {
				t.Fatalf("expected %s %s to be blocked by policy", unit, op)
			}
		}
		if async, errMsg := checkServiceControlPolicy(unit, "restart"); !async || errMsg != "" {
			t.Fatalf("expected %s restart to be async & allowed, got async=%v err=%q", unit, async, errMsg)
		}
	}
}

func TestParseSystemctlAndMerge(t *testing.T) {
	showOut := `Id=bp-agent.service
Description=Backplane Host Agent
LoadState=loaded
ActiveState=active
SubState=running
UnitFileState=enabled
MainPID=3499267
MemoryCurrent=16560128
CPUUsageNSec=228652722000
NRestarts=0
ActiveEnterTimestamp=Tue 2026-12-08 00:46:12 CST

Id=apparmor.service
Description=apparmor.service
LoadState=not-found
ActiveState=inactive
SubState=dead
UnitFileState=

Id=broken.service
Description=Broken Daemon
LoadState=loaded
ActiveState=failed
SubState=failed
UnitFileState=enabled
MainPID=0
MemoryCurrent=[not set]
CPUUsageNSec=18446744073709551615
NRestarts=3
`
	loaded := ParseSystemctlShow(showOut)
	if len(loaded) != 2 {
		t.Fatalf("expected 2 loaded units (not-found filtered), got %d", len(loaded))
	}
	unitFiles := ParseSystemctlUnitFiles(`bp-agent.service enabled enabled
unused.service disabled disabled
masked-app.service masked -
foo@.service static -
`)
	merged := MergeSystemdServices(loaded, unitFiles)
	if len(merged) != 4 {
		t.Fatalf("expected 4 merged services, got %d", len(merged))
	}
	// Failed unit sorts first
	if merged[0].Name != "broken.service" || merged[0].MemoryBytes != 0 || merged[0].CPUUsageNSec != 0 || merged[0].Restarts != 3 {
		t.Fatalf("unexpected first unit: %+v", merged[0])
	}
	if merged[1].Name != "bp-agent.service" || merged[1].MainPID != 3499267 || merged[1].MemoryBytes != 16560128 {
		t.Fatalf("unexpected second unit: %+v", merged[1])
	}
	byName := map[string]ServiceUnit{}
	for _, u := range merged {
		byName[u.Name] = u
	}
	if byName["unused.service"].LoadState != "unloaded" || byName["unused.service"].UnitFileState != "disabled" {
		t.Fatalf("unexpected unused unit: %+v", byName["unused.service"])
	}
	if byName["masked-app.service"].LoadState != "masked" {
		t.Fatalf("expected masked unit LoadState=masked, got %+v", byName["masked-app.service"])
	}
}

func TestParsePSAndCgroup(t *testing.T) {
	raw := `  5253       1 kvm             37.6  1.0 343180 Sl
3489202      1 bp-agent         6.2  0.0  25952 Ssl
  9999       1 python3          0.1 25.0 10485760 S
`
	procs := ParsePSOutput(raw)
	if len(procs) != 3 {
		t.Fatalf("expected 3 procs, got %d", len(procs))
	}
	top := SelectTopProcesses(procs, 2)
	if len(top) != 2 || top[0].PID != 5253 {
		t.Fatalf("unexpected top procs: %+v", top)
	}
	if unit := parseCgroupServiceUnit("0::/system.slice/docker.service\n"); unit != "docker.service" {
		t.Fatalf("expected docker.service, got %q", unit)
	}
}

func TestParseProcNetDevAndJournalctl(t *testing.T) {
	netRaw := `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 1000 10 0 0 0 0 0 0 1000 10 0 0 0 0 0 0
  eno1: 921681618460 907770204 2 5 0 0 0 0 150259926481 504916606 1 0 0 0 0 0
`
	ifaces := ParseProcNetDev(netRaw)
	if len(ifaces) != 2 || ifaces[1].Name != "eno1" || ifaces[1].RxDrop != 5 || ifaces[1].TxErrs != 1 {
		t.Fatalf("unexpected net stats: %+v", ifaces)
	}

	jOut := `{"PRIORITY":"3","__REALTIME_TIMESTAMP":"1796661972285336","_PID":"1234","SYSLOG_IDENTIFIER":"bp-agent","MESSAGE":"connection failed"}
{"PRIORITY":"6","__REALTIME_TIMESTAMP":"1796661972293056","_COMM":"systemd","MESSAGE":[104,101,108,108,111]}
`
	logs := ParseJournalctlJSONOutput(jOut)
	if len(logs) != 2 {
		t.Fatalf("expected 2 logs, got %d", len(logs))
	}
	if logs[0].Level != "err" || logs[0].PID != "1234" || logs[0].Message != "connection failed" || logs[0].Time == "" {
		t.Fatalf("unexpected log 0: %+v", logs[0])
	}
	if logs[1].Level != "info" || logs[1].Identifier != "systemd" || logs[1].Message != "hello" {
		t.Fatalf("unexpected log 1: %+v", logs[1])
	}
}

func TestServiceUnitCompatFields(t *testing.T) {
	u := ServiceUnit{Name: "bp-agent.service", DisplayStartMode: "enabled", DisplayName: "Backplane Agent"}
	data, err := json.Marshal(u)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if !strings.Contains(string(data), `"start_mode":"enabled"`) || !strings.Contains(string(data), `"display_name":"Backplane Agent"`) {
		t.Fatalf("compat fields missing from JSON: %s", data)
	}
}

func TestServiceSnapshotMetadataHelpers(t *testing.T) {
	base := serviceSnapshotBase("openrc", openrcCapabilities())
	if base["service_manager"] != "openrc" || base["platform_supported"] != true {
		t.Fatalf("unexpected base: %+v", base)
	}
	caps, ok := base["capabilities"].(map[string]bool)
	if !ok || caps["unit_editor"] || !caps["enable_disable"] {
		t.Fatalf("unexpected capabilities: %+v", base["capabilities"])
	}
	unsup := unsupportedSnapshot()
	if unsup["service_manager"] != "unsupported" || unsup["platform_supported"] != false {
		t.Fatalf("unexpected unsupported snapshot: %+v", unsup)
	}
	if svc, ok := unsup["services"].([]ServiceUnit); !ok || svc == nil || len(svc) != 0 {
		t.Fatalf("unsupported snapshot must carry a non-nil empty services slice: %+v", unsup["services"])
	}
	// On Linux the guard is open; on other GOOS every /proc helper must bail out safely.
	if runtime.GOOS == "linux" {
		if !procMetricsSupported() {
			t.Fatalf("procMetricsSupported must be true on linux")
		}
		if _, ok := readProcCPUStat(); !ok && os.Getenv("BP_TEST_NO_PROCFS") == "" {
			// host without /proc would fail; normal dev hosts have it — only assert here loosely
			t.Logf("readProcCPUStat returned ok=false (container without procfs?)")
		}
	} else if procMetricsSupported() {
		t.Fatalf("procMetricsSupported must be false on %s", runtime.GOOS)
	}
}
