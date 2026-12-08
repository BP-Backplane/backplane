package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseOSReleaseForAptAndDetectArch(t *testing.T) {
	tmp := t.TempDir()
	osRel := filepath.Join(tmp, "os-release")
	if err := os.WriteFile(osRel, []byte(`PRETTY_NAME="Ubuntu 24.04.1 LTS"
NAME="Ubuntu"
VERSION_ID="24.04"
VERSION_CODENAME=noble
ID=ubuntu
ID_LIKE=debian
`), 0o644); err != nil {
		t.Fatal(err)
	}
	env := aptEnv{
		aptDir:        filepath.Join(tmp, "apt"),
		osReleasePath: osRel,
		dpkgArch:      "arm64",
		goos:          "linux",
		goarch:        "arm64",
	}
	info := detectAptOS(env)
	if info.ID != "ubuntu" || info.Codename != "noble" || !info.HasUbuntuPorts {
		t.Fatalf("unexpected ubuntu arm64 detection: %+v", info)
	}
}

func TestParseAptListAndDeb822(t *testing.T) {
	listRaw := `# Main comment should be ignored
deb [signed-by=/usr/share/keyrings/debian.gpg arch=amd64] https://deb.debian.org/debian bookworm main contrib
# deb-src https://deb.debian.org/debian bookworm main
`
	entries := ParseAptListContent(listRaw)
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d: %+v", len(entries), entries)
	}
	if !entries[0].Enabled || entries[0].Types[0] != "deb" || entries[0].SignedBy != "/usr/share/keyrings/debian.gpg" {
		t.Fatalf("unexpected entry 0: %+v", entries[0])
	}
	if entries[1].Enabled || entries[1].Types[0] != "deb-src" {
		t.Fatalf("unexpected entry 1: %+v", entries[1])
	}

	deb822Raw := `Types: deb
URIs: http://archive.ubuntu.com/ubuntu/
Suites: noble noble-updates
Components: main restricted universe multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg

Types: deb
URIs: http://security.ubuntu.com/ubuntu/
Suites: noble-security
Components: main restricted universe multiverse
Enabled: no
`
	sEntries := ParseDeb822SourcesContent(deb822Raw)
	if len(sEntries) != 2 {
		t.Fatalf("expected 2 deb822 entries, got %d: %+v", len(sEntries), sEntries)
	}
	if !sEntries[0].Enabled || sEntries[0].URIs[0] != "http://archive.ubuntu.com/ubuntu/" || len(sEntries[0].Suites) != 2 {
		t.Fatalf("unexpected deb822 entry 0: %+v", sEntries[0])
	}
	if sEntries[1].Enabled {
		t.Fatalf("expected second deb822 stanza to be disabled: %+v", sEntries[1])
	}
}

func TestValidateAptSourcePathAndContent(t *testing.T) {
	aptDir := "/etc/apt"
	if p, fmtName, err := ValidateAptSourcePath(aptDir, "/etc/apt/sources.list", true); err != nil || p != "/etc/apt/sources.list" || fmtName != "list" {
		t.Fatalf("expected valid main path, got p=%s fmt=%s err=%v", p, fmtName, err)
	}
	if _, _, err := ValidateAptSourcePath(aptDir, "/etc/apt/sources.list", false); err == nil {
		t.Fatalf("expected error deleting main sources.list")
	}
	if _, _, err := ValidateAptSourcePath(aptDir, "/etc/apt/sources.list.d/../passwd", true); err == nil {
		t.Fatalf("expected path traversal rejection")
	}
	if _, _, err := ValidateAptSourcePath(aptDir, "/etc/apt/sources.list.d/bad.txt", true); err == nil {
		t.Fatalf("expected invalid extension rejection")
	}
	if p, fmtName, err := ValidateAptSourcePath(aptDir, "/etc/apt/sources.list.d/ubuntu.sources", true); err != nil || fmtName != "sources" || !strings.HasSuffix(p, "ubuntu.sources") {
		t.Fatalf("expected valid .sources path, got p=%s fmt=%s err=%v", p, fmtName, err)
	}

	if diags := ValidateAptSourceContent("list", "deb https://deb.debian.org/debian bookworm main\n# comment\n"); len(diags) != 0 {
		t.Fatalf("expected valid list content, got %+v", diags)
	}
	if diags := ValidateAptSourceContent("list", "invalid line here\n"); len(diags) == 0 {
		t.Fatalf("expected diagnostic for invalid .list line")
	}
	if diags := ValidateAptSourceContent("sources", "Types: deb\nURIs: https://mirrors.tuna.tsinghua.edu.cn/ubuntu/\nSuites: noble\nComponents: main\n"); len(diags) != 0 {
		t.Fatalf("expected valid deb822 content, got %+v", diags)
	}
	if diags := ValidateAptSourceContent("sources", "Types: deb\nSuites: noble\n"); len(diags) == 0 {
		t.Fatalf("expected diagnostic for deb822 missing URIs")
	}
}

func TestBuildMirrorPlanRewriteDebianAndThirdPartyUntouched(t *testing.T) {
	tmp := t.TempDir()
	aptDir := filepath.Join(tmp, "apt")
	dropDir := filepath.Join(aptDir, "sources.list.d")
	if err := os.MkdirAll(dropDir, 0o755); err != nil {
		t.Fatal(err)
	}
	osRel := filepath.Join(tmp, "os-release")
	_ = os.WriteFile(osRel, []byte("ID=debian\nVERSION_CODENAME=bookworm\nPRETTY_NAME=\"Debian 12\"\n"), 0o644)

	mainList := `deb http://deb.debian.org/debian bookworm main contrib non-free non-free-firmware
# deb-src http://deb.debian.org/debian bookworm main
deb http://security.debian.org/debian-security bookworm-security main contrib
`
	dockerList := `deb [arch=amd64 signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/debian bookworm stable
`
	pveEnt := `deb https://enterprise.proxmox.com/debian/pve bookworm pve-enterprise
`
	pveNoSub := `deb http://download.proxmox.com/debian/pve bookworm pve-no-subscription
`
	_ = os.WriteFile(filepath.Join(aptDir, "sources.list"), []byte(mainList), 0o644)
	_ = os.WriteFile(filepath.Join(dropDir, "docker.list"), []byte(dockerList), 0o644)
	_ = os.WriteFile(filepath.Join(dropDir, "pve-enterprise.list"), []byte(pveEnt), 0o644)
	_ = os.WriteFile(filepath.Join(dropDir, "pve-no-subscription.list"), []byte(pveNoSub), 0o644)

	env := aptEnv{
		aptDir:        aptDir,
		osReleasePath: osRel,
		hasAptGet:     true,
		dpkgArch:      "amd64",
		goos:          "linux",
		goarch:        "amd64",
	}
	snap := collectAptSourcesSnapshotWithEnv(context.Background(), env)
	if !snap.Supported || !snap.OS.IsPVE {
		t.Fatalf("expected supported PVE debian snapshot, got %+v", snap)
	}

	plan, err := BuildMirrorPlan(snap, AptMirrorRequest{
		PresetID:          "tuna",
		Protocol:          "https",
		IncludeSecurity:   true,
		IncludeDebSrc:     false,
		DisableEnterprise: true,
		Mode:              "rewrite",
	}, aptDir)
	if err != nil {
		t.Fatalf("BuildMirrorPlan: %v", err)
	}

	byName := make(map[string]AptPlannedFileChange)
	for _, ch := range plan.Changes {
		byName[filepath.Base(ch.Path)] = ch
	}

	if _, touched := byName["docker.list"]; touched {
		t.Fatalf("third-party docker.list must NOT be touched")
	}
	mainChange, ok := byName["sources.list"]
	if !ok || !strings.Contains(mainChange.AfterContent, "https://mirrors.tuna.tsinghua.edu.cn/debian bookworm") ||
		!strings.Contains(mainChange.AfterContent, "https://mirrors.tuna.tsinghua.edu.cn/debian-security bookworm-security") {
		t.Fatalf("unexpected sources.list rewrite: %+v", mainChange)
	}
	pveEntChange, ok := byName["pve-enterprise.list"]
	if !ok || !strings.HasPrefix(strings.TrimSpace(pveEntChange.AfterContent), "# ") {
		t.Fatalf("expected pve-enterprise.list to be commented out: %+v", pveEntChange)
	}
	pveNoSubChange, ok := byName["pve-no-subscription.list"]
	if !ok || !strings.Contains(pveNoSubChange.AfterContent, "https://mirrors.tuna.tsinghua.edu.cn/proxmox/debian/pve") {
		t.Fatalf("expected pve-no-subscription.list rewritten to tuna: %+v", pveNoSubChange)
	}
}

func TestBuildMirrorPlanUbuntuArm64Deb822(t *testing.T) {
	tmp := t.TempDir()
	aptDir := filepath.Join(tmp, "apt")
	dropDir := filepath.Join(aptDir, "sources.list.d")
	_ = os.MkdirAll(dropDir, 0o755)
	osRel := filepath.Join(tmp, "os-release")
	_ = os.WriteFile(osRel, []byte("ID=ubuntu\nVERSION_CODENAME=noble\n"), 0o644)

	ubuntuSources := `Types: deb
URIs: http://ports.ubuntu.com/ubuntu-ports/
Suites: noble noble-updates noble-backports
Components: main restricted universe multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg

Types: deb
URIs: http://ports.ubuntu.com/ubuntu-ports/
Suites: noble-security
Components: main restricted universe multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
`
	_ = os.WriteFile(filepath.Join(dropDir, "ubuntu.sources"), []byte(ubuntuSources), 0o644)

	env := aptEnv{
		aptDir:        aptDir,
		osReleasePath: osRel,
		hasAptGet:     true,
		dpkgArch:      "arm64",
		goos:          "linux",
		goarch:        "arm64",
	}
	snap := collectAptSourcesSnapshotWithEnv(context.Background(), env)
	plan, err := BuildMirrorPlan(snap, AptMirrorRequest{
		PresetID:        "aliyun",
		Protocol:        "https",
		IncludeSecurity: false,
		IncludeDebSrc:   true,
		Mode:            "rewrite",
	}, aptDir)
	if err != nil {
		t.Fatalf("BuildMirrorPlan: %v", err)
	}
	if len(plan.Changes) != 1 {
		t.Fatalf("expected 1 file change, got %d", len(plan.Changes))
	}
	after := plan.Changes[0].AfterContent
	if !strings.Contains(after, "https://mirrors.aliyun.com/ubuntu-ports/") {
		t.Fatalf("expected aliyun ubuntu-ports mirror in output:\n%s", after)
	}
	if !strings.Contains(after, "https://ports.ubuntu.com/ubuntu-ports/") {
		t.Fatalf("expected security stanza to stay on ports.ubuntu.com when IncludeSecurity=false:\n%s", after)
	}
	if !strings.Contains(after, "Types: deb deb-src") {
		t.Fatalf("expected deb-src enabled in Types:\n%s", after)
	}
}

func TestSaveAndApplyRollbackOnAptUpdateFailure(t *testing.T) {
	tmp := t.TempDir()
	aptDir := filepath.Join(tmp, "apt")
	dropDir := filepath.Join(aptDir, "sources.list.d")
	_ = os.MkdirAll(dropDir, 0o755)
	osRel := filepath.Join(tmp, "os-release")
	_ = os.WriteFile(osRel, []byte("ID=debian\nVERSION_CODENAME=bookworm\n"), 0o644)

	origContent := "deb https://deb.debian.org/debian bookworm main\n"
	mainPath := filepath.Join(aptDir, "sources.list")
	_ = os.WriteFile(mainPath, []byte(origContent), 0o644)

	env := aptEnv{
		aptDir:        aptDir,
		osReleasePath: osRel,
		hasAptGet:     true,
		dpkgArch:      "amd64",
		goos:          "linux",
		goarch:        "amd64",
		runUpdateFn: func(ctx context.Context) (string, int64, error) {
			return "E: Failed to fetch mirror", 120, fmt.Errorf("exit status 100")
		},
	}

	// Test SaveAptSourceFile rollback on update failure
	newContent := "deb https://bad.mirror.example/debian bookworm main\n"
	res, err := SaveAptSourceFile(context.Background(), env, mainPath, newContent, true, true)
	if err == nil || res["rolled_back"] != true {
		t.Fatalf("expected SaveAptSourceFile rollback on update error, got res=%+v err=%v", res, err)
	}
	diskAfter, _ := os.ReadFile(mainPath)
	if string(diskAfter) != origContent {
		t.Fatalf("expected original content restored after rollback, got:\n%s", string(diskAfter))
	}

	// Test ApplyMirrorPlan rollback on update failure
	res, err = ApplyMirrorPlan(context.Background(), env, AptMirrorRequest{
		PresetID:        "tuna",
		Protocol:        "https",
		IncludeSecurity: true,
		RunUpdate:       true,
		RollbackOnError: true,
	})
	if err == nil || res["rolled_back"] != true {
		t.Fatalf("expected ApplyMirrorPlan rollback on update error, got res=%+v err=%v", res, err)
	}
	diskAfter2, _ := os.ReadFile(mainPath)
	if string(diskAfter2) != origContent {
		t.Fatalf("expected original content restored after mirror rollback, got:\n%s", string(diskAfter2))
	}

	// Test DeleteAptSourceFile
	customDrop := filepath.Join(dropDir, "custom.list")
	_ = os.WriteFile(customDrop, []byte("deb https://example.com/repo stable main\n"), 0o644)
	if _, err := DeleteAptSourceFile(context.Background(), env, customDrop); err != nil {
		t.Fatalf("DeleteAptSourceFile: %v", err)
	}
	if _, statErr := os.Stat(customDrop); !os.IsNotExist(statErr) {
		t.Fatalf("expected custom.list to be removed")
	}
}
