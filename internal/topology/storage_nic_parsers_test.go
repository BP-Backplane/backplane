package topology

import (
	"testing"
)

func TestParseSSOutputEdgeCases(t *testing.T) {
	out := `tcp LISTEN 0 4096 [::]:22 [::]:* users:(("sshd",pid=1,fd=3))
tcp ESTAB 0 0 10.0.0.2:4444 10.0.0.3:80
tcp LISTEN 0 128 127.0.0.1:8080 0.0.0.0:* users:(("caddy",pid=9,fd=5))
udp UNCONN 0 0 0.0.0.0:5353 0.0.0.0:* users:(("avahi",pid=500,fd=12))
tcp LISTEN 0 4096 [::]:22 [::]:* users:(("sshd",pid=1,fd=3))
bad line
tcp LISTEN 0 64 *:* *:*`
	got := ParseSSOutput(out)
	if len(got) != 3 {
		t.Fatalf("expected 3 bindings (dup + non-listen + malformed skipped), got %+v", got)
	}
	if got[0].Port != 22 || got[0].Process != "sshd" || got[0].Address != "::" {
		t.Fatalf("unexpected first binding: %+v", got[0])
	}
	if got[1].Port != 5353 || got[1].Proto != "udp" || got[1].Process != "avahi" {
		t.Fatalf("unexpected udp binding: %+v", got[1])
	}
	if got[2].Port != 8080 || got[2].Process != "caddy" {
		t.Fatalf("unexpected third binding: %+v", got[2])
	}
}

func TestSplitHostPort(t *testing.T) {
	cases := []struct {
		in       string
		wantHost string
		wantPort int
	}{
		{"0.0.0.0:22", "0.0.0.0", 22},
		{"[::]:443", "::", 443},
		{"*:*", "*:*", 0},
		{"noport", "noport", 0},
		{"[fe80::1%lo]:80", "fe80::1%lo", 80},
		{":22", ":22", 0},
	}
	for _, tc := range cases {
		host, port := splitHostPort(tc.in)
		if host != tc.wantHost || port != tc.wantPort {
			t.Fatalf("splitHostPort(%q) = %q,%d want %q,%d", tc.in, host, port, tc.wantHost, tc.wantPort)
		}
	}
}

func TestIsVirtualBlockName(t *testing.T) {
	for _, name := range []string{"zram0", "nbd0", "rbd0", "loop0", "sr0", "fd0", "drbd0", "dm-0", " DM-1 "} {
		if !isVirtualBlockName(name) {
			t.Fatalf("expected %q to be virtual", name)
		}
	}
	for _, name := range []string{"sda", "nvme0n1", "mmcblk0", ""} {
		if isVirtualBlockName(name) {
			t.Fatalf("expected %q not virtual", name)
		}
	}
}
