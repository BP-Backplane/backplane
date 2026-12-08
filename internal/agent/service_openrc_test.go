package agent

import (
	"testing"
)

func TestOpenrcParsingAndPolicy(t *testing.T) {
	name, level, running := ParseOpenrcStatusLine("* crond | default | running")
	if name != "crond" || level != "default" || !running {
		t.Fatalf("unexpected status line parse: %q %q %v", name, level, running)
	}
	name, _, running = ParseOpenrcStatusLine("- sshd | default | stopped")
	if name != "sshd" || running {
		t.Fatalf("unexpected stopped parse: %q %v", name, running)
	}

	status := ParseOpenrcStatusList("* crond | default | running\n- sshd | default | stopped\nSysinit | sysinit | running\n")
	if len(status) != 2 || !status["crond"] || status["sshd"] {
		t.Fatalf("unexpected status map: %+v", status)
	}

	if ok := parseOpenrcBootDefault("     default:  boot\n"); !ok {
		t.Fatalf("expected boot default enabled")
	}
	if ok := parseOpenrcBootDefault("     default:  none\n"); ok {
		t.Fatalf("expected none default disabled")
	}
	if ok := parseOpenrcBootDefault("     default:  nonetwork\n"); !ok {
		t.Fatalf("expected nonetwork default enabled")
	}

	if _, err := normalizeOpenrcServiceName("bp-agent"); err != nil {
		t.Fatalf("unexpected rejection: %v", err)
	}
	for _, bad := range []string{"", "foo/bar", "foo bar", "a.b", "x;rm -rf"} {
		if _, err := normalizeOpenrcServiceName(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
	for _, op := range []string{"stop", "disable"} {
		if _, errMsg := checkOpenrcControlPolicy("bp-agent", op); errMsg == "" {
			t.Fatalf("expected openrc %s blocked for core service", op)
		}
	}
	if async, errMsg := checkOpenrcControlPolicy("bp-agent", "restart"); !async || errMsg != "" {
		t.Fatalf("expected openrc restart async+allowed")
	}
	if async, _ := checkOpenrcControlPolicy("sshd", "stop"); async {
		t.Fatalf("non-core stop must not be async")
	}
}

func TestMergeOpenrcServices(t *testing.T) {
	status := map[string]bool{"crond": true, "sshd": false}
	merged := mergeOpenrcServices(status, false, []string{"crond", "sshd", "ntpd"})
	if len(merged) != 3 {
		t.Fatalf("expected 3 services, got %d", len(merged))
	}
	if merged[0].Name != "crond" {
		t.Fatalf("expected name-sorted first service, got %+v", merged[0])
	}
	if merged[0].ActiveState != "active" || merged[0].SubState != "running" || merged[0].DisplayName != "crond" ||
		merged[0].DisplayStartMode != "disabled" {
		t.Fatalf("unexpected crond: %+v", merged[0])
	}
	if merged[1].Name != "ntpd" || merged[1].ActiveState != "inactive" {
		t.Fatalf("unexpected ntpd: %+v", merged[1])
	}
	if merged[2].Name != "sshd" || merged[2].ActiveState != "inactive" {
		t.Fatalf("unexpected sshd: %+v", merged[2])
	}
	mergedBoot := mergeOpenrcServices(status, true, []string{"crond"})
	if mergedBoot[0].DisplayStartMode != "enabled" || mergedBoot[0].UnitFileState != "enabled" {
		t.Fatalf("boot-default merge must mark enabled: %+v", mergedBoot[0])
	}
}

func TestCapabilityTables(t *testing.T) {
	if caps := launchdCapabilities(); !caps["start_mode"] || !caps["restart"] ||
		!caps["enable_disable"] || !caps["logs"] || caps["unit_editor"] {
		t.Fatalf("unexpected launchd capabilities: %+v", caps)
	}
	if caps := openrcCapabilities(); caps["unit_editor"] || caps["logs"] || !caps["start_mode"] ||
		!caps["restart"] || !caps["enable_disable"] {
		t.Fatalf("unexpected openrc capabilities: %+v", caps)
	}
	if caps := systemdCapabilities(); !caps["unit_editor"] || !caps["logs"] {
		t.Fatalf("unexpected systemd capabilities: %+v", caps)
	}
}

func TestSortLaunchdServices(t *testing.T) {
	units := []ServiceUnit{
		{Name: "b.enabled", ActiveState: "inactive", UnitFileState: "enabled"},
		{Name: "a.failed", ActiveState: "failed"},
		{Name: "c.running", ActiveState: "active", SubState: "running"},
	}
	SortLaunchdServices(units)
	if units[0].Name != "a.failed" || units[1].Name != "c.running" || units[2].Name != "b.enabled" {
		t.Fatalf("unexpected sort order: %+v", units)
	}
}
