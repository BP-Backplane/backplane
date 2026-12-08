package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestZypperBackendRegistrationAndMetadata(t *testing.T) {
	b, ok := getPkgManager("zypper")
	if !ok || b == nil {
		t.Fatalf("expected zypper backend to be registered")
	}
	if b.ID() != "zypper" {
		t.Fatalf("unexpected ID: %q", b.ID())
	}
	if b.Label() != "Zypper (openSUSE / SLES)" {
		t.Fatalf("unexpected Label: %q", b.Label())
	}
	if b.UpdateCmd() != "zypper --non-interactive refresh" {
		t.Fatalf("unexpected UpdateCmd: %q", b.UpdateCmd())
	}
}

func TestZypperDetectUnsupportedAndSnapshotLeapTumbleweed(t *testing.T) {
	tmp := t.TempDir()
	reposDir := filepath.Join(tmp, "repos.d")
	if err := os.MkdirAll(reposDir, 0o755); err != nil {
		t.Fatal(err)
	}
	osRel := filepath.Join(tmp, "os-release")
	_ = os.WriteFile(osRel, []byte(`ID="opensuse-leap"
ID_LIKE="suse opensuse"
VERSION_ID="15.6"
PRETTY_NAME="openSUSE Leap 15.6"
`), 0o644)

	// Non-linux unsupported
	nonLinux := collectZypperSnapshotWithEnv(context.Background(), zypperEnv{
		reposDir:      reposDir,
		osReleasePath: osRel,
		hasZypper:     true,
		goos:          "darwin",
		goarch:        "arm64",
	})
	if nonLinux.Supported || nonLinux.UnsupportedMsg == "" {
		t.Fatalf("expected unsupported snapshot on non-linux, got %+v", nonLinux)
	}

	// Missing repos.d unsupported
	missingDir := collectZypperSnapshotWithEnv(context.Background(), zypperEnv{
		reposDir:      filepath.Join(tmp, "missing"),
		osReleasePath: osRel,
		hasZypper:     true,
		goos:          "linux",
		goarch:        "amd64",
	})
	if missingDir.Supported || missingDir.UnsupportedMsg == "" {
		t.Fatalf("expected unsupported snapshot when reposDir missing, got %+v", missingDir)
	}

	// Missing zypper binary unsupported
	noBin := collectZypperSnapshotWithEnv(context.Background(), zypperEnv{
		reposDir:      reposDir,
		osReleasePath: osRel,
		hasZypper:     false,
		goos:          "linux",
		goarch:        "amd64",
	})
	if noBin.Supported || noBin.UnsupportedMsg == "" {
		t.Fatalf("expected unsupported snapshot when zypper missing, got %+v", noBin)
	}

	// Write Leap repos + Tumbleweed style + various enabled values + symlink + non-.repo file
	leapOss := `[repo-oss]
name=Main Repository
enabled=1
autorefresh=1
baseurl=http://download.opensuse.org/distribution/leap/$releasever/repo/oss/
type=rpm-md
gpgcheck=1
gpgkey=http://download.opensuse.org/distribution/leap/$releasever/repo/oss/repodata/repomd.xml.key

[repo-debug]
name=Debug Repository
enabled=0
baseurl=http://download.opensuse.org/debug/distribution/leap/$releasever/repo/oss/
`
	variants := `[repo-yes]
name=Yes Repo
enabled=yes
baseurl=https://download.opensuse.org/update/leap/$releasever/oss/

[repo-true]
name=True Repo
enabled=true
baseurl=https://download.opensuse.org/tumbleweed/repo/oss/

[repo-false]
name=False Repo
enabled=false
baseurl=https://disabled-false.example.com/repo/

[repo-no]
name=No Repo
enabled=no
baseurl=https://disabled-no.example.com/repo/

[repo-default]
name=Default Enabled Repo
baseurl=https://mirrors.tuna.tsinghua.edu.cn/opensuse/update/tumbleweed/
`
	_ = os.WriteFile(filepath.Join(reposDir, "repo-oss.repo"), []byte(leapOss), 0o644)
	_ = os.WriteFile(filepath.Join(reposDir, "variants.repo"), []byte(variants), 0o644)
	_ = os.WriteFile(filepath.Join(reposDir, "ignore.txt"), []byte("ignored"), 0o644)
	_ = os.Symlink(filepath.Join(reposDir, "repo-oss.repo"), filepath.Join(reposDir, "symlink.repo"))

	snap := collectZypperSnapshotWithEnv(context.Background(), zypperEnv{
		reposDir:      reposDir,
		osReleasePath: osRel,
		hasZypper:     true,
		goos:          "linux",
		goarch:        "amd64",
	})
	if !snap.Supported {
		t.Fatalf("expected supported snapshot, got msg=%q", snap.UnsupportedMsg)
	}
	if snap.OS.ID != "opensuse-leap" || snap.OS.VersionID != "15.6" {
		t.Fatalf("unexpected OS info: %+v", snap.OS)
	}
	if !snap.Capabilities.CanCreateFile || !snap.Capabilities.CanDeleteFile ||
		!snap.Capabilities.SupportsProtocol || snap.Capabilities.SupportsTemplate ||
		!slices.Equal(snap.Capabilities.NewFileFormats, []string{"repo"}) {
		t.Fatalf("unexpected capabilities: %+v", snap.Capabilities)
	}
	if len(snap.Files) != 2 {
		t.Fatalf("expected 2 .repo files (ignoring .txt and symlink), got %d: %+v", len(snap.Files), snap.Files)
	}

	ossFile := snap.Files[0]
	if ossFile.Name != "repo-oss.repo" || ossFile.Format != "ini" || !ossFile.CanDelete || ossFile.IsMain {
		t.Fatalf("unexpected repo-oss file metadata: %+v", ossFile)
	}
	if len(ossFile.Entries) != 2 {
		t.Fatalf("expected 2 entries in repo-oss.repo, got %d", len(ossFile.Entries))
	}
	e0 := ossFile.Entries[0]
	if e0.Section != "repo-oss" || e0.Name != "Main Repository" || !e0.Enabled ||
		!slices.Equal(e0.Types, []string{"rpm-md"}) ||
		!slices.Equal(e0.URIs, []string{"http://download.opensuse.org/distribution/leap/$releasever/repo/oss/"}) ||
		e0.SignedBy != "http://download.opensuse.org/distribution/leap/$releasever/repo/oss/repodata/repomd.xml.key" {
		t.Fatalf("unexpected entry 0: %+v", e0)
	}
	if ossFile.Entries[1].Enabled {
		t.Fatalf("expected repo-debug enabled=0 to be false")
	}

	varFile := snap.Files[1]
	if len(varFile.Entries) != 5 {
		t.Fatalf("expected 5 entries in variants.repo, got %d", len(varFile.Entries))
	}
	if !varFile.Entries[0].Enabled || !varFile.Entries[1].Enabled ||
		varFile.Entries[2].Enabled || varFile.Entries[3].Enabled ||
		!varFile.Entries[4].Enabled {
		t.Fatalf("unexpected enabled parsing across variants: %+v", varFile.Entries)
	}

	// ActiveMirrors should only contain enabled hosts
	expectedMirrors := []string{"download.opensuse.org", "mirrors.tuna.tsinghua.edu.cn"}
	if !slices.Equal(snap.ActiveMirrors, expectedMirrors) {
		t.Fatalf("expected ActiveMirrors %v, got %v", expectedMirrors, snap.ActiveMirrors)
	}

	// Presets should include tuna, ustc, aliyun, huaweicloud, tencent, official
	var presetIDs []string
	for _, p := range snap.Presets {
		presetIDs = append(presetIDs, p.ID)
	}
	for _, want := range []string{"tuna", "ustc", "aliyun", "huaweicloud", "tencent", "official"} {
		if !slices.Contains(presetIDs, want) {
			t.Fatalf("missing preset %q in %v", want, presetIDs)
		}
	}
}

func TestZypperValidateRepoPathAndContent(t *testing.T) {
	tmp := t.TempDir()
	reposDir := filepath.Join(tmp, "repos.d")
	if err := os.MkdirAll(reposDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Valid path
	p, err := ValidateZypperRepoPath(reposDir, filepath.Join(reposDir, "openSUSE-Oss_1.repo"))
	if err != nil || filepath.Base(p) != "openSUSE-Oss_1.repo" {
		t.Fatalf("expected valid path, got p=%q err=%v", p, err)
	}

	// Invalid paths: traversal, wrong dir, invalid names
	badPaths := []string{
		"",
		reposDir,
		filepath.Join(reposDir, "..", "passwd"),
		filepath.Join(reposDir, "..", "evil.repo"),
		filepath.Join(reposDir, "sub", "nested.repo"),
		filepath.Join(tmp, "outside.repo"),
		filepath.Join(reposDir, ".hidden.repo"),
		filepath.Join(reposDir, "-leading-dash.repo"),
		filepath.Join(reposDir, "bad.txt"),
		filepath.Join(reposDir, "noext"),
	}
	for _, bp := range badPaths {
		if _, err := ValidateZypperRepoPath(reposDir, bp); err == nil {
			t.Fatalf("expected path %q to be rejected", bp)
		}
	}

	// Symlink target rejection
	realTarget := filepath.Join(tmp, "real.repo")
	_ = os.WriteFile(realTarget, []byte("[r]\nbaseurl=https://example.com/\n"), 0o644)
	symPath := filepath.Join(reposDir, "link.repo")
	_ = os.Symlink(realTarget, symPath)
	if _, err := ValidateZypperRepoPath(reposDir, symPath); err == nil {
		t.Fatalf("expected symlink path %q to be rejected", symPath)
	}

	// Valid INI content
	validINI := `# Header comment
; Another comment
[repo-oss]
name=Main Repository
enabled=1
baseurl=https://download.opensuse.org/tumbleweed/repo/oss/
gpgkey=https://download.opensuse.org/tumbleweed/repo/oss/repodata/repomd.xml.key
`
	if diags := ValidateZypperRepoContent(validINI); len(diags) != 0 {
		t.Fatalf("expected valid INI to have 0 diagnostics, got %+v", diags)
	}

	// Empty gpgkey is valid when gpgcheck=0
	validEmptyGPG := `[local]
name=Local Repo
enabled=yes
baseurl=dir:///var/cache/zypp/packages
gpgcheck=0
gpgkey=
`
	if diags := ValidateZypperRepoContent(validEmptyGPG); len(diags) != 0 {
		t.Fatalf("expected empty gpgkey and dir:/// baseurl to be valid, got %+v", diags)
	}

	invalidCases := []struct {
		name    string
		content string
	}{
		{"key before section", "name=Oops\n[sec]\nbaseurl=https://example.com/\n"},
		{"unclosed section", "[sec\nbaseurl=https://example.com/\n"},
		{"empty section", "[]\nbaseurl=https://example.com/\n"},
		{"missing equals", "[sec]\nbaseurl https://example.com/\n"},
		{"empty baseurl", "[sec]\nbaseurl=\n"},
		{"invalid baseurl", "[sec]\nbaseurl=not-a-valid-url\n"},
		{"invalid baseurl no host", "[sec]\nbaseurl=https://\n"},
		{"invalid gpgkey", "[sec]\nbaseurl=https://example.com/\ngpgkey=bad_uri\n"},
		{"invalid enabled", "[sec]\nenabled=maybe\nbaseurl=https://example.com/\n"},
	}
	for _, tc := range invalidCases {
		diags := ValidateZypperRepoContent(tc.content)
		if len(diags) == 0 {
			t.Fatalf("case %q: expected validation diagnostics, got none", tc.name)
		}
	}
}

func TestZypperMirrorRewriteRestoreOfficialCustomAndThirdPartyPreserved(t *testing.T) {
	tmp := t.TempDir()
	reposDir := filepath.Join(tmp, "repos.d")
	if err := os.MkdirAll(reposDir, 0o755); err != nil {
		t.Fatal(err)
	}
	osRel := filepath.Join(tmp, "os-release")
	_ = os.WriteFile(osRel, []byte("ID=opensuse-leap\nVERSION_ID=15.6\n"), 0o644)

	leapFiles := map[string]string{
		"repo-oss.repo": `[repo-oss]
name=Main Repository
enabled=1
baseurl=http://download.opensuse.org/distribution/leap/$releasever/repo/oss/
gpgkey=http://download.opensuse.org/distribution/leap/$releasever/repo/oss/repodata/repomd.xml.key
`,
		"repo-update.repo": `[repo-update]
name=Main Update Repository
enabled=1
baseurl=http://download.opensuse.org/update/leap/$releasever/oss/
`,
		"repo-backports-update.repo": `[repo-backports-update]
name=Update repository of openSUSE Backports
enabled=1
baseurl=http://download.opensuse.org/update/leap/$releasever/backports/
`,
		"repo-sle-update.repo": `[repo-sle-update]
name=Update repository with updates from SUSE Linux Enterprise 15
enabled=1
baseurl=http://download.opensuse.org/update/leap/$releasever/sle/
`,
		"repo-tw.repo": `[openSUSE-Tumbleweed-Oss]
name=openSUSE-Tumbleweed-Oss
enabled=1
baseurl=https://download.opensuse.org/tumbleweed/repo/oss/
`,
		// Third-party repos that MUST NEVER be touched:
		"microsoft-prod.repo": `[packages-microsoft-com-prod]
name=packages-microsoft-com-prod
enabled=1
baseurl=https://packages.microsoft.com/opensuse/15/prod/
`,
		"docker-ce.repo": `[docker-ce-stable]
name=Docker CE Stable
enabled=1
baseurl=https://download.docker.com/linux/opensuse/15.6/x86_64/stable
`,
		"nvidia.repo": `[nvidia]
name=NVIDIA CUDA
enabled=1
baseurl=https://developer.download.nvidia.com/compute/cuda/repos/opensuse15/x86_64
`,
		"packman.repo": `[packman]
name=Packman
enabled=1
baseurl=https://mirrors.tuna.tsinghua.edu.cn/packman/suse/openSUSE_Leap_$releasever/
`,
		"obs-community.repo": `[home_tools]
name=Community OBS Repo
enabled=1
baseurl=https://download.opensuse.org/repositories/devel:/tools/15.6/
`,
	}

	for name, content := range leapFiles {
		_ = os.WriteFile(filepath.Join(reposDir, name), []byte(content), 0o644)
	}

	env := zypperEnv{
		reposDir:      reposDir,
		osReleasePath: osRel,
		hasZypper:     true,
		goos:          "linux",
		goarch:        "amd64",
	}

	// Template mode must be rejected
	snap := collectZypperSnapshotWithEnv(context.Background(), env)
	if _, err := buildZypperMirrorPlan(snap, PkgMirrorRequest{PresetID: "tuna", Mode: "template"}); err == nil {
		t.Fatalf("expected template mode to be rejected for zypper")
	}

	// 1. Switch official -> tuna (https)
	res, err := applyZypperMirrorPlan(context.Background(), env, PkgMirrorRequest{
		PresetID: "tuna",
		Protocol: "https",
	})
	if err != nil {
		t.Fatalf("apply tuna failed: %v", err)
	}
	applied, _ := res["applied_paths"].([]string)
	if len(applied) != 5 {
		t.Fatalf("expected 5 openSUSE repo files updated, got %d (%v)", len(applied), applied)
	}

	assertContains := func(name, want string) {
		t.Helper()
		b, rErr := os.ReadFile(filepath.Join(reposDir, name))
		if rErr != nil {
			t.Fatal(rErr)
		}
		if !strings.Contains(string(b), want) {
			t.Fatalf("%s expected to contain %q, got:\n%s", name, want, string(b))
		}
	}
	assertEqual := func(name, want string) {
		t.Helper()
		b, rErr := os.ReadFile(filepath.Join(reposDir, name))
		if rErr != nil {
			t.Fatal(rErr)
		}
		if string(b) != want {
			t.Fatalf("%s should remain untouched!\nwant:\n%s\ngot:\n%s", name, want, string(b))
		}
	}

	assertContains("repo-oss.repo", "baseurl=https://mirrors.tuna.tsinghua.edu.cn/opensuse/distribution/leap/$releasever/repo/oss/")
	// gpgkey must remain intact
	assertContains("repo-oss.repo", "gpgkey=http://download.opensuse.org/distribution/leap/$releasever/repo/oss/repodata/repomd.xml.key")
	assertContains("repo-update.repo", "baseurl=https://mirrors.tuna.tsinghua.edu.cn/opensuse/update/leap/$releasever/oss/")
	assertContains("repo-backports-update.repo", "baseurl=https://mirrors.tuna.tsinghua.edu.cn/opensuse/update/leap/$releasever/backports/")
	assertContains("repo-sle-update.repo", "baseurl=https://mirrors.tuna.tsinghua.edu.cn/opensuse/update/leap/$releasever/sle/")
	assertContains("repo-tw.repo", "baseurl=https://mirrors.tuna.tsinghua.edu.cn/opensuse/tumbleweed/repo/oss/")

	// Third-party repos must be untouched
	for _, tp := range []string{"microsoft-prod.repo", "docker-ce.repo", "nvidia.repo", "packman.repo", "obs-community.repo"} {
		assertEqual(tp, leapFiles[tp])
	}

	// 2. Switch tuna -> aliyun (http)
	if _, err := applyZypperMirrorPlan(context.Background(), env, PkgMirrorRequest{
		PresetID: "aliyun",
		Protocol: "http",
	}); err != nil {
		t.Fatalf("apply aliyun failed: %v", err)
	}
	assertContains("repo-oss.repo", "baseurl=http://mirrors.aliyun.com/opensuse/distribution/leap/$releasever/repo/oss/")
	assertContains("repo-tw.repo", "baseurl=http://mirrors.aliyun.com/opensuse/tumbleweed/repo/oss/")

	// 3. Switch to custom mirror without /opensuse suffix
	if _, err := applyZypperMirrorPlan(context.Background(), env, PkgMirrorRequest{
		PresetID:      "custom",
		CustomBaseURL: "https://mirror.corp.example.com/",
	}); err != nil {
		t.Fatalf("apply custom (no /opensuse) failed: %v", err)
	}
	assertContains("repo-oss.repo", "baseurl=https://mirror.corp.example.com/opensuse/distribution/leap/$releasever/repo/oss/")
	assertContains("repo-tw.repo", "baseurl=https://mirror.corp.example.com/opensuse/tumbleweed/repo/oss/")

	// 4. Switch to custom mirror ending in /opensuse (from previous custom mirror)
	if _, err := applyZypperMirrorPlan(context.Background(), env, PkgMirrorRequest{
		PresetID:      "custom",
		CustomBaseURL: "https://mirror2.corp.example.com/pkg/opensuse",
	}); err != nil {
		t.Fatalf("apply custom (with /opensuse) failed: %v", err)
	}
	assertContains("repo-oss.repo", "baseurl=https://mirror2.corp.example.com/pkg/opensuse/distribution/leap/$releasever/repo/oss/")
	assertContains("repo-tw.repo", "baseurl=https://mirror2.corp.example.com/pkg/opensuse/tumbleweed/repo/oss/")

	// 5. Restore to official (https) -> must NOT contain /opensuse prefix
	if _, err := applyZypperMirrorPlan(context.Background(), env, PkgMirrorRequest{
		PresetID: "official",
		Protocol: "https",
	}); err != nil {
		t.Fatalf("restore official failed: %v", err)
	}
	assertContains("repo-oss.repo", "baseurl=https://download.opensuse.org/distribution/leap/$releasever/repo/oss/")
	assertContains("repo-update.repo", "baseurl=https://download.opensuse.org/update/leap/$releasever/oss/")
	assertContains("repo-tw.repo", "baseurl=https://download.opensuse.org/tumbleweed/repo/oss/")

	// Third-party repos still untouched after all switches
	for _, tp := range []string{"microsoft-prod.repo", "docker-ce.repo", "nvidia.repo", "packman.repo", "obs-community.repo"} {
		assertEqual(tp, leapFiles[tp])
	}
}

func TestZypperSaveApplyRollbackAndDelete(t *testing.T) {
	tmp := t.TempDir()
	reposDir := filepath.Join(tmp, "repos.d")
	if err := os.MkdirAll(reposDir, 0o755); err != nil {
		t.Fatal(err)
	}
	osRel := filepath.Join(tmp, "os-release")
	_ = os.WriteFile(osRel, []byte("ID=opensuse-tumbleweed\n"), 0o644)

	origContent := `[openSUSE-Tumbleweed-Oss]
name=openSUSE-Tumbleweed-Oss
enabled=1
baseurl=https://download.opensuse.org/tumbleweed/repo/oss/
`
	ossPath := filepath.Join(reposDir, "openSUSE-Tumbleweed-Oss.repo")
	_ = os.WriteFile(ossPath, []byte(origContent), 0o644)

	failingEnv := zypperEnv{
		reposDir:      reposDir,
		osReleasePath: osRel,
		hasZypper:     true,
		goos:          "linux",
		goarch:        "amd64",
		runUpdateFn: func(ctx context.Context) (string, int64, error) {
			return "Repository 'openSUSE-Tumbleweed-Oss' is invalid.", 85, fmt.Errorf("exit status 4")
		},
	}

	// 1. Invalid INI content rejected before touching disk
	if res, err := saveZypperRepoFile(context.Background(), failingEnv, ossPath, "bad line without section\n", false, true); err == nil || res["diagnostics"] == nil {
		t.Fatalf("expected syntax error diagnostics on save, got res=%+v err=%v", res, err)
	}

	// 2. Save existing file with failing refresh -> rollback restores origContent
	badMirror := `[openSUSE-Tumbleweed-Oss]
name=openSUSE-Tumbleweed-Oss
enabled=1
baseurl=https://bad.mirror.example/opensuse/tumbleweed/repo/oss/
`
	res, err := saveZypperRepoFile(context.Background(), failingEnv, ossPath, badMirror, true, true)
	if err == nil || res["rolled_back"] != true {
		t.Fatalf("expected save rollback on refresh failure, got res=%+v err=%v", res, err)
	}
	diskAfter, _ := os.ReadFile(ossPath)
	if string(diskAfter) != origContent {
		t.Fatalf("expected original content restored after save rollback, got:\n%s", string(diskAfter))
	}

	// 3. Save brand-new file with failing refresh -> rollback removes new file
	newRepoPath := filepath.Join(reposDir, "brand-new.repo")
	res, err = saveZypperRepoFile(context.Background(), failingEnv, newRepoPath, "[new]\nbaseurl=https://bad.example.com/repo/\n", true, true)
	if err == nil || res["rolled_back"] != true {
		t.Fatalf("expected rollback on new file refresh failure, got res=%+v err=%v", res, err)
	}
	if _, statErr := os.Stat(newRepoPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected newly created file to be removed on rollback")
	}

	// 4. ApplyMirror rollback on refresh failure
	res, err = applyZypperMirrorPlan(context.Background(), failingEnv, PkgMirrorRequest{
		PresetID:        "ustc",
		Protocol:        "https",
		RunUpdate:       true,
		RollbackOnError: true,
	})
	if err == nil || res["rolled_back"] != true {
		t.Fatalf("expected apply mirror rollback on refresh failure, got res=%+v err=%v", res, err)
	}
	diskAfterApply, _ := os.ReadFile(ossPath)
	if string(diskAfterApply) != origContent {
		t.Fatalf("expected original content restored after mirror rollback, got:\n%s", string(diskAfterApply))
	}

	// 5. Successful save + delete
	okEnv := failingEnv
	okEnv.runUpdateFn = func(ctx context.Context) (string, int64, error) {
		return "All repositories have been refreshed.", 42, nil
	}
	customContent := `[custom-repo]
name=Custom Repo
enabled=1
baseurl=https://repo.example.com/opensuse/
`
	res, err = saveZypperRepoFile(context.Background(), okEnv, newRepoPath, customContent, true, true)
	if err != nil {
		t.Fatalf("expected successful save, got err=%v res=%+v", err, res)
	}
	snap, ok := res["snapshot"].(PkgSourcesSnapshot)
	if !ok || len(snap.Files) != 2 {
		t.Fatalf("expected updated snapshot with 2 files, got %+v", res["snapshot"])
	}

	delRes, err := deleteZypperRepoFile(context.Background(), okEnv, newRepoPath)
	if err != nil {
		t.Fatalf("expected successful delete, got err=%v", err)
	}
	if _, statErr := os.Stat(newRepoPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected %s to be deleted", newRepoPath)
	}
	delSnap, ok := delRes["snapshot"].(PkgSourcesSnapshot)
	if !ok || len(delSnap.Files) != 1 {
		t.Fatalf("expected snapshot with 1 file after delete, got %+v", delRes["snapshot"])
	}

	// Deleting non-existent or traversal path must fail
	if _, err := deleteZypperRepoFile(context.Background(), okEnv, newRepoPath); err == nil {
		t.Fatalf("expected error deleting non-existent file")
	}
	if _, err := deleteZypperRepoFile(context.Background(), okEnv, filepath.Join(reposDir, "../outside.repo")); err == nil {
		t.Fatalf("expected error deleting traversal path")
	}
}
