package agent

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestPkgCommandRegistryAndTimeouts(t *testing.T) {
	want := map[string]time.Duration{
		"pkg_sources_list":   15 * time.Second,
		"pkg_sources_save":   120 * time.Second,
		"pkg_sources_delete": 15 * time.Second,
		"pkg_mirror_preview": 15 * time.Second,
		"pkg_mirror_apply":   120 * time.Second,
		"pkg_update":         120 * time.Second,
	}
	for action, wantTimeout := range want {
		if _, ok := lookupCommand(action); !ok {
			t.Errorf("unified pkg action %q not registered", action)
		}
		if got := commandTimeoutFor(action); got != wantTimeout {
			t.Errorf("unified pkg action %q timeout = %v, want %v", action, got, wantTimeout)
		}
	}

	for _, id := range []string{"apt", "dnf", "pacman", "apk", "zypper", "brew"} {
		if b, ok := getPkgManager(id); !ok || b.ID() != id {
			t.Errorf("package manager %q not registered", id)
		}
	}
}

func TestPreferredManagerForOS(t *testing.T) {
	all := []string{"apt", "dnf", "pacman", "apk", "zypper"}
	cases := []struct {
		id     string
		idLike string
		want   string
	}{
		{id: "debian", want: "apt"},
		{id: "ubuntu", idLike: "debian", want: "apt"},
		{id: "rocky", idLike: "rhel centos fedora", want: "dnf"},
		{id: "almalinux", idLike: "rhel centos fedora", want: "dnf"},
		{id: "openeuler", want: "dnf"},
		{id: "arch", want: "pacman"},
		{id: "manjaro", idLike: "arch", want: "pacman"},
		{id: "alpine", want: "apk"},
		{id: "opensuse-leap", idLike: "suse opensuse", want: "zypper"},
	}
	for _, tc := range cases {
		got := preferredManagerForOS(PkgOSInfo{ID: tc.id, IDLike: tc.idLike}, all)
		if got != tc.want {
			t.Errorf("preferredManagerForOS(%q, %q) = %q, want %q", tc.id, tc.idLike, got, tc.want)
		}
	}
}

func TestPkgUnknownManagerRejected(t *testing.T) {
	c := &Client{}
	resp := c.executeCommand(context.Background(), protocol.CommandRequest{
		Action: "pkg_sources_list",
		Params: map[string]any{"manager": "bogus_pkg"},
	}, nil, nil, &sync.Mutex{})
	if !resp.OK {
		t.Fatalf("pkg_sources_list returns snapshot with Supported=false on unknown manager, got %+v", resp)
	}
	snap, ok := resp.Data["snapshot"].(PkgSourcesSnapshot)
	if !ok || snap.Supported || !strings.Contains(snap.UnsupportedMsg, "不支持的包管理器类型") {
		t.Fatalf("unexpected snapshot for unknown manager: %+v", resp.Data["snapshot"])
	}

	respSave := c.executeCommand(context.Background(), protocol.CommandRequest{
		Action: "pkg_sources_save",
		Params: map[string]any{"manager": "bogus_pkg", "path": "/tmp/a", "content": ""},
	}, nil, nil, &sync.Mutex{})
	if respSave.OK || !strings.Contains(respSave.Error, "不支持的包管理器类型") {
		t.Fatalf("expected error for unknown manager save, got %+v", respSave)
	}
}

func TestConvertAptSnapshotCapabilities(t *testing.T) {
	snap := convertAptSnapshot(AptSourcesSnapshot{
		Supported: true,
		OS: AptOSInfo{
			ID:       "debian",
			Codename: "bookworm",
			Arch:     "amd64",
			IsPVE:    true,
		},
		Files: []AptSourceFile{
			{Path: "/etc/apt/sources.list", Name: "sources.list", Format: "list", IsMain: true, Exists: true},
			{Path: "/etc/apt/sources.list.d/pve.list", Name: "pve.list", Format: "list", IsMain: false, Exists: true},
		},
	})
	if snap.Manager != "apt" || !snap.Capabilities.CanCreateFile || !snap.Capabilities.SupportsEnterprise {
		t.Fatalf("unexpected converted apt snapshot: %+v", snap)
	}
	if snap.Files[0].CanDelete || !snap.Files[1].CanDelete {
		t.Fatalf("expected main sources.list non-deletable and drop-in deletable: %+v", snap.Files)
	}
}
