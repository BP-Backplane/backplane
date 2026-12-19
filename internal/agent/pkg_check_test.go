package agent

import (
	"context"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestParseAptUpgradable(t *testing.T) {
	out := "Listing...\nlinux-libc-dev/noble-updates 6.8.0-25.30 [upgradable from: 6.8.0-25.29]\ncurl/stable 8.5.0 [upgradable from: 8.4.0]\n"
	items := parseAptUpgradable(out)
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d: %+v", len(items), items)
	}
	if items[0].Name != "linux-libc-dev" || items[0].Version != "noble-updates" || items[0].New != "6.8.0-25.30" {
		t.Fatalf("bad item: %+v", items)
	}
}

func TestParseDnfCheckUpdate(t *testing.T) {
	// dnf check-update 输出：元数据行 + 空行 + 包行（name version repo）。
	out := "Last metadata expiration check: 1:23:45 ago.\n\nfirewall 1.2-1 fedora\nkernel 6.8.0 updates\n"
	items := parseDnfCheckUpdate(out)
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d: %+v", len(items), items)
	}
	if items[0].Name != "firewall" || items[0].New != "1.2-1" || items[1].Name != "kernel" {
		t.Fatalf("bad items: %+v", items)
	}
}

func TestParsePacmanQu(t *testing.T) {
	items := parsePacmanQu("[sync] database is up to date\nlinux 6.8.1-1 -> 6.8.2-1\n")
	if len(items) != 1 || items[0].Name != "linux" || items[0].Version != "6.8.1-1" || items[0].New != "6.8.2-1" {
		t.Fatalf("bad items: %+v", items)
	}
}

func TestParseApkOlder(t *testing.T) {
	items := parseApkOlder("musl-1.2.4-r2 < 1.2.5-r0\nopenssl3-3.1.4-r5 < 3.2.0-r0\n")
	if len(items) != 2 || items[0].Name != "musl-1.2.4-r2" || items[1].New != "3.2.0-r0" {
		t.Fatalf("bad items: %+v", items)
	}
}

func TestParseZypperListUpdates(t *testing.T) {
	out := "| S | Name     | Type    | Version | Arch    | Repository |\n" +
		"|   | kernel   | package | 6.8.0   | x86_64  | SLE-Repo   |\n" +
		"|   | zsh      | package | 5.9     | x86_64  | SLE-Repo   |\n"
	items := parseZypperListUpdates(out)
	if len(items) != 2 || items[0].Name != "kernel" || items[0].New != "6.8.0" {
		t.Fatalf("bad items: %+v", items)
	}
}

func TestParseBrewOutdated(t *testing.T) {
	out := `{"formulae":[{"name":"wget","installed_versions":["1.21.3"],"current_version":"1.22.0"}],"casks":[{"name":"firefox","installed_versions":["120.0"],"current_version":"121.0"}]}`
	items := parseBrewOutdated(out)
	if len(items) != 2 || items[0].Name != "wget" || items[0].New != "1.22.0" || items[1].Name != "firefox" {
		t.Fatalf("bad items: %+v", items)
	}
}

func TestRunPkgUpdateCheckDnfExit100IsUpdates(t *testing.T) {
	orig := pkgCheckRunner
	t.Cleanup(func() { pkgCheckRunner = orig })
	pkgCheckRunner = func(_ context.Context, name string, args []string, _ ...string) (string, int, int64, error) {
		if name != "dnf" {
			t.Fatalf("unexpected command %q", name)
		}
		return "Last metadata expiration check: now.\n\nnginx 1.24.0-1 bookworm\n", 100, 12, nil
	}
	res, err := runPkgUpdateCheck(context.Background(), "dnf")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Supported || len(res.Packages) != 1 || res.Packages[0].Name != "nginx" {
		t.Fatalf("bad result: %+v", res)
	}
}

func TestRunPkgUpdateCheckDnfOtherExitIsError(t *testing.T) {
	orig := pkgCheckRunner
	t.Cleanup(func() { pkgCheckRunner = orig })
	pkgCheckRunner = func(_ context.Context, _ string, _ []string, _ ...string) (string, int, int64, error) {
		return "boom\n", 1, 3, nil
	}
	if _, err := runPkgUpdateCheck(context.Background(), "dnf"); err == nil {
		t.Fatal("expected error for dnf exit 1")
	}
}

func TestHandlePkgCheckUpdatesUnsupportedManager(t *testing.T) {
	resp := handlePkgCheckUpdates(context.Background(), protocol.CommandRequest{
		Action: protocol.ActionPkgCheckUpdates,
		Params: map[string]any{"manager": "nosuchmanager"},
	}, nil)
	if !resp.OK {
		t.Fatalf("expected OK unsupported result: %+v", resp)
	}
	raw, ok := resp.Data["pkg_check"].(protocol.PackageUpdateCheck)
	if !ok {
		t.Fatalf("missing pkg_check data: %+v", resp.Data)
	}
	if raw.Supported || !strings.Contains(raw.UnavailableReason, "不支持") {
		t.Fatalf("bad unsupported result: %+v", raw)
	}
}
