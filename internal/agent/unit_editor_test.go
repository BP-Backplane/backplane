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
