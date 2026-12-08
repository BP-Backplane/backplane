package agent

import "testing"

func TestDetermineUnitEditTarget(t *testing.T) {
	mode, target := DetermineUnitEditTarget("bp-agent.service", "/etc/systemd/system/bp-agent.service")
	if mode != "direct" || target != "/etc/systemd/system/bp-agent.service" {
		t.Fatalf("expected direct /etc path, got mode=%s target=%s", mode, target)
	}

	mode, target = DetermineUnitEditTarget("ssh.service", "/lib/systemd/system/ssh.service")
	if mode != "dropin" || target != "/etc/systemd/system/ssh.service.d/override.conf" {
		t.Fatalf("expected dropin override.conf path, got mode=%s target=%s", mode, target)
	}
}

func TestCheckUnitSaveContentPolicy(t *testing.T) {
	if err := checkUnitSaveContentPolicy("foo.service", "direct", "   \n"); err == nil {
		t.Fatalf("expected empty content error")
	}
	if err := checkUnitSaveContentPolicy("bp-agent.service", "direct", "[Unit]\nDescription=Broken\n[Service]\nRestart=always\n"); err == nil {
		t.Fatalf("expected error when removing ExecStart= from bp-agent.service")
	}
	if err := checkUnitSaveContentPolicy("backplaned.service", "direct", "[Unit]\n[Service]\nExecStart=/usr/local/bin/backplaned\n"); err != nil {
		t.Fatalf("unexpected error for valid backplaned.service: %v", err)
	}
}

func TestParseSystemdAnalyzeOutput(t *testing.T) {
	target := "/tmp/bp-verify-123/ssh.service.d/override.conf"
	raw := `/usr/lib/systemd/system/dbus.socket:5: ListenStream= references legacy /var/run/
Configuration file /etc/systemd/system/docker.service is marked executable.
/tmp/bp-verify-123/ssh.service.d/override.conf:3: Unknown key name 'BogusKey' in section 'Service', ignoring.
/tmp/bp-verify-123/ssh.service.d/override.conf:4: Standard output type syslog is obsolete, automatically updating to journal.
ssh.service: Command 'man sshd(8)' failed with code 16
`
	diags := ParseSystemdAnalyzeOutput(raw, target)
	if len(diags) != 2 {
		t.Fatalf("expected 2 filtered diagnostics for target file, got %d: %+v", len(diags), diags)
	}
	if diags[0].Line != 3 || diags[0].Severity != "error" {
		t.Fatalf("unexpected diag 0: %+v", diags[0])
	}
	if diags[1].Line != 4 || diags[1].Severity != "warning" {
		t.Fatalf("unexpected diag 1: %+v", diags[1])
	}
}

func TestCheckUnitSaveContentPolicyDropIn(t *testing.T) {
	if err := checkUnitSaveContentPolicy("bp-agent.service", "dropin", "[Service]\nExecStart=\n"); err == nil {
		t.Fatalf("expected error when drop-in resets ExecStart= of core unit without replacement")
	}
	if err := checkUnitSaveContentPolicy("bp-agent.service", "dropin", "[Service]\nExecStart=\nExecStart=/bin/false\n"); err == nil {
		t.Fatalf("expected error when drop-in replaces core ExecStart with /bin/false")
	}
	if err := checkUnitSaveContentPolicy("bp-agent.service", "dropin", "[Service]\nExecStart=\nExecStart=/usr/local/bin/bp-agent --debug\n"); err != nil {
		t.Fatalf("unexpected error for valid core drop-in: %v", err)
	}
	if err := checkUnitSaveContentPolicy("bp-agent.service", "dropin", "[Service]\nEnvironment=FOO=1\n"); err != nil {
		t.Fatalf("unexpected error for env-only drop-in: %v", err)
	}
	if err := checkUnitSaveContentPolicy("nginx.service", "dropin", "[Service]\nExecStart=\n"); err != nil {
		t.Fatalf("non-core units must not be restricted: %v", err)
	}
}

func TestParseSystemdAnalyzeUnitLevel(t *testing.T) {
	raw := `foo.service: Service lacks both ExecStart= and ExecStop= setting. Refusing.
foo.service: Command 'man foo(8)' failed with code 16
bar.service: Unrelated failure
/tmp/bp-verify-1/foo.service:3: Unknown key name 'X' in section 'Service', ignoring.
`
	diags := ParseSystemdAnalyzeUnitLevel(raw, "foo.service", []string{"/tmp/bp-verify-1/foo.service"})
	if len(diags) != 1 || diags[0].Severity != "error" || diags[0].Line != 0 {
		t.Fatalf("expected exactly one unit-level error, got %+v", diags)
	}
}
