package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPacmanBackendRegistrationAndDetect(t *testing.T) {
	b, ok := getPkgManager("pacman")
	if !ok {
		t.Fatalf("expected pacman backend to be registered")
	}
	if b.ID() != "pacman" || b.Label() != "Pacman (Arch Linux)" || b.UpdateCmd() != "pacman -Syy --noconfirm" {
		t.Fatalf("unexpected pacman metadata: id=%s label=%s cmd=%s", b.ID(), b.Label(), b.UpdateCmd())
	}

	tmp := t.TempDir()
	pacDir := filepath.Join(tmp, "pacman.d")
	if err := os.MkdirAll(pacDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if detectPacmanWithEnv(pacmanEnv{pacmanDir: pacDir, hasPacman: true, goos: "darwin"}) {
		t.Fatalf("expected Detect false on non-linux")
	}
	if detectPacmanWithEnv(pacmanEnv{pacmanDir: pacDir, hasPacman: false, goos: "linux"}) {
		t.Fatalf("expected Detect false when pacman missing in PATH")
	}
	if detectPacmanWithEnv(pacmanEnv{pacmanDir: filepath.Join(tmp, "missing.d"), pacmanConfPath: filepath.Join(tmp, "missing.conf"), hasPacman: true, goos: "linux"}) {
		t.Fatalf("expected Detect false when neither pacman.d nor pacman.conf exists")
	}
	if !detectPacmanWithEnv(pacmanEnv{pacmanDir: pacDir, pacmanConfPath: filepath.Join(tmp, "missing.conf"), hasPacman: true, goos: "linux"}) {
		t.Fatalf("expected Detect true when pacman.d exists on linux with pacman in PATH")
	}
}

func TestPacmanParseMirrorlistAndConf(t *testing.T) {
	mirrorlist := `# Arch Linux mirrorlist
Server = https://geo.mirror.pkgbuild.com/$repo/os/$arch
#Server = https://mirrors.tuna.tsinghua.edu.cn/archlinux/$repo/os/$arch
# Server = https://mirrors.ustc.edu.cn/archlinux/$repo/os/$arch
`
	entries := parsePacmanMirrorlist(mirrorlist)
	if len(entries) != 3 {
		t.Fatalf("expected 3 mirrorlist entries, got %d: %+v", len(entries), entries)
	}
	if !entries[0].Enabled || entries[0].Types[0] != "Server" || entries[0].URIs[0] != "https://geo.mirror.pkgbuild.com/$repo/os/$arch" {
		t.Fatalf("unexpected entry 0: %+v", entries[0])
	}
	if entries[1].Enabled || entries[1].URIs[0] != "https://mirrors.tuna.tsinghua.edu.cn/archlinux/$repo/os/$arch" {
		t.Fatalf("unexpected entry 1: %+v", entries[1])
	}
	if entries[2].Enabled || entries[2].URIs[0] != "https://mirrors.ustc.edu.cn/archlinux/$repo/os/$arch" {
		t.Fatalf("unexpected entry 2: %+v", entries[2])
	}

	conf := `[options]
HoldPkg = pacman glibc
Color
ParallelDownloads = 5

[core]
Include = /etc/pacman.d/mirrorlist

[extra]
Include = /etc/pacman.d/mirrorlist

#[multilib]
#Include = /etc/pacman.d/mirrorlist

[archlinuxcn]
Server = https://repo.archlinuxcn.org/$arch
`
	confEntries := parsePacmanConf(conf)
	if len(confEntries) != 4 {
		t.Fatalf("expected 4 repo sections (excluding [options]), got %d: %+v", len(confEntries), confEntries)
	}
	if confEntries[0].Section != "core" || !confEntries[0].Enabled || !strings.Contains(confEntries[0].Options, "/etc/pacman.d/mirrorlist") {
		t.Fatalf("unexpected [core] entry: %+v", confEntries[0])
	}
	if confEntries[2].Section != "multilib" || confEntries[2].Enabled {
		t.Fatalf("expected [multilib] to be parsed as disabled: %+v", confEntries[2])
	}
	if confEntries[3].Section != "archlinuxcn" || !confEntries[3].Enabled || len(confEntries[3].URIs) != 1 || confEntries[3].URIs[0] != "https://repo.archlinuxcn.org/$arch" {
		t.Fatalf("unexpected [archlinuxcn] entry: %+v", confEntries[3])
	}
}

func TestPacmanValidatePathAndContent(t *testing.T) {
	tmp := t.TempDir()
	pacDir := filepath.Join(tmp, "pacman.d")
	confPath := filepath.Join(tmp, "pacman.conf")
	if err := os.MkdirAll(pacDir, 0o755); err != nil {
		t.Fatal(err)
	}
	env := pacmanEnv{pacmanConfPath: confPath, pacmanDir: pacDir}

	if p, fmtName, err := validatePacmanPath(env, filepath.Join(pacDir, "mirrorlist"), true); err != nil || fmtName != "mirrorlist" || !strings.HasSuffix(p, "mirrorlist") {
		t.Fatalf("expected main mirrorlist valid, got p=%s fmt=%s err=%v", p, fmtName, err)
	}
	if p, fmtName, err := validatePacmanPath(env, confPath, true); err != nil || fmtName != "ini" || p != confPath {
		t.Fatalf("expected pacman.conf valid, got p=%s fmt=%s err=%v", p, fmtName, err)
	}
	if _, fmtName, err := validatePacmanPath(env, filepath.Join(pacDir, "archlinuxcn-mirrorlist"), false); err != nil || fmtName != "mirrorlist" {
		t.Fatalf("expected extra mirrorlist deletable, got fmt=%s err=%v", fmtName, err)
	}
	if _, _, err := validatePacmanPath(env, filepath.Join(pacDir, "mirrorlist"), false); err == nil {
		t.Fatalf("expected error deleting main mirrorlist")
	}
	if _, _, err := validatePacmanPath(env, confPath, false); err == nil {
		t.Fatalf("expected error deleting pacman.conf")
	}
	if _, _, err := validatePacmanPath(env, filepath.Join(pacDir, "../passwd"), true); err == nil {
		t.Fatalf("expected path traversal rejection")
	}
	if _, _, err := validatePacmanPath(env, filepath.Join(pacDir, "random.conf"), true); err == nil {
		t.Fatalf("expected non-mirrorlist file in pacman.d rejection")
	}

	symlinkTarget := filepath.Join(tmp, "target")
	_ = os.WriteFile(symlinkTarget, []byte("Server = https://example.com/$repo/os/$arch\n"), 0o644)
	symlinkPath := filepath.Join(pacDir, "sym-mirrorlist")
	if err := os.Symlink(symlinkTarget, symlinkPath); err == nil {
		if _, _, sErr := validatePacmanPath(env, symlinkPath, true); sErr == nil {
			t.Fatalf("expected symlink rejection")
		}
	}

	if diags := validatePacmanContent("mirrorlist", "Server = https://mirrors.tuna.tsinghua.edu.cn/archlinux/$repo/os/$arch\n# comment\n"); len(diags) != 0 {
		t.Fatalf("expected valid mirrorlist content, got %+v", diags)
	}
	if diags := validatePacmanContent("mirrorlist", "NotAServer = https://example.com\n"); len(diags) == 0 {
		t.Fatalf("expected error for invalid mirrorlist directive")
	}
	if diags := validatePacmanContent("mirrorlist", "Server = not-a-valid-url\n"); len(diags) == 0 {
		t.Fatalf("expected error for invalid mirrorlist URL")
	}

	validINI := "[options]\nColor\nParallelDownloads = 5\n\n[core]\nInclude = /etc/pacman.d/mirrorlist\n"
	if diags := validatePacmanContent("ini", validINI); len(diags) != 0 {
		t.Fatalf("expected valid pacman.conf INI, got %+v", diags)
	}
	if diags := validatePacmanContent("ini", "OrphanKey = 1\n[core]\n"); len(diags) == 0 {
		t.Fatalf("expected error for key outside section")
	}
	if diags := validatePacmanContent("ini", "[unclosed\n"); len(diags) == 0 {
		t.Fatalf("expected error for unclosed section")
	}
	if diags := validatePacmanContent("ini", "[archlinuxcn]\nServer = badurl\n"); len(diags) == 0 {
		t.Fatalf("expected error for invalid Server URL in pacman.conf")
	}
}

func TestPacmanMirrorPlanArchARMManjaroAndArchLinuxCN(t *testing.T) {
	b := &pacmanPkgBackend{}

	// 1. Standard Arch x86_64 with archlinuxcn-mirrorlist and [archlinuxcn] in pacman.conf
	t.Run("arch_x86_64_with_archlinuxcn", func(t *testing.T) {
		tmp := t.TempDir()
		pacDir := filepath.Join(tmp, "pacman.d")
		confPath := filepath.Join(tmp, "pacman.conf")
		osRel := filepath.Join(tmp, "os-release")
		_ = os.MkdirAll(pacDir, 0o755)
		_ = os.WriteFile(osRel, []byte("ID=arch\nPRETTY_NAME=\"Arch Linux\"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(pacDir, "mirrorlist"), []byte("# Official\nServer = https://geo.mirror.pkgbuild.com/$repo/os/$arch\n#Server = https://mirror.rackspace.com/archlinux/$repo/os/$arch\n"), 0o644)
		_ = os.WriteFile(filepath.Join(pacDir, "archlinuxcn-mirrorlist"), []byte("Server = https://repo.archlinuxcn.org/$arch\n"), 0o644)
		_ = os.WriteFile(confPath, []byte("[options]\nColor\n[core]\nInclude = /etc/pacman.d/mirrorlist\n[archlinuxcn]\nServer = https://repo.archlinuxcn.org/$arch\n"), 0o644)

		env := pacmanEnv{pacmanConfPath: confPath, pacmanDir: pacDir, osReleasePath: osRel, hasPacman: true, unameArch: "x86_64", goos: "linux", goarch: "amd64"}
		plan, err := b.previewMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
			PresetID: "tuna",
			Protocol: "https",
			Mode:     "rewrite",
		})
		if err != nil {
			t.Fatalf("previewMirrorWithEnv: %v", err)
		}
		if len(plan.Warnings) != 0 {
			t.Fatalf("expected no warnings for tuna, got %+v", plan.Warnings)
		}
		byBase := map[string]PkgPlannedFileChange{}
		for _, ch := range plan.Changes {
			byBase[filepath.Base(ch.Path)] = ch
		}
		if !strings.Contains(byBase["mirrorlist"].AfterContent, "Server = https://mirrors.tuna.tsinghua.edu.cn/archlinux/$repo/os/$arch") {
			t.Fatalf("unexpected mirrorlist rewrite:\n%s", byBase["mirrorlist"].AfterContent)
		}
		if !strings.Contains(byBase["archlinuxcn-mirrorlist"].AfterContent, "Server = https://mirrors.tuna.tsinghua.edu.cn/archlinuxcn/$arch") {
			t.Fatalf("unexpected archlinuxcn-mirrorlist rewrite:\n%s", byBase["archlinuxcn-mirrorlist"].AfterContent)
		}
		if !strings.Contains(byBase["pacman.conf"].AfterContent, "Server = https://mirrors.tuna.tsinghua.edu.cn/archlinuxcn/$arch") {
			t.Fatalf("unexpected pacman.conf rewrite:\n%s", byBase["pacman.conf"].AfterContent)
		}

		// Preset without archlinuxcn support (huaweicloud) should warn and leave archlinuxcn untouched
		hwPlan, err := b.previewMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
			PresetID: "huaweicloud",
			Protocol: "http",
			Mode:     "rewrite",
		})
		if err != nil {
			t.Fatalf("previewMirrorWithEnv huaweicloud: %v", err)
		}
		if len(hwPlan.Warnings) == 0 {
			t.Fatalf("expected warning when preset does not host archlinuxcn")
		}
		for _, ch := range hwPlan.Changes {
			if filepath.Base(ch.Path) == "archlinuxcn-mirrorlist" || filepath.Base(ch.Path) == "pacman.conf" {
				t.Fatalf("archlinuxcn should not be modified for huaweicloud, got %+v", ch)
			}
			if filepath.Base(ch.Path) == "mirrorlist" && !strings.Contains(ch.AfterContent, "Server = http://repo.huaweicloud.com/archlinux/$repo/os/$arch") {
				t.Fatalf("unexpected huaweicloud http rewrite:\n%s", ch.AfterContent)
			}
		}
	})

	// 2. Arch Linux ARM
	t.Run("arch_arm64", func(t *testing.T) {
		tmp := t.TempDir()
		pacDir := filepath.Join(tmp, "pacman.d")
		osRel := filepath.Join(tmp, "os-release")
		_ = os.MkdirAll(pacDir, 0o755)
		_ = os.WriteFile(osRel, []byte("ID=archarm\nPRETTY_NAME=\"Arch Linux ARM\"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(pacDir, "mirrorlist"), []byte("Server = http://mirror.archlinuxarm.org/$arch/$repo\n"), 0o644)

		env := pacmanEnv{pacmanConfPath: filepath.Join(tmp, "pacman.conf"), pacmanDir: pacDir, osReleasePath: osRel, hasPacman: true, unameArch: "aarch64", goos: "linux", goarch: "arm64"}
		plan, err := b.previewMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
			PresetID: "ustc",
			Protocol: "https",
			Mode:     "rewrite",
		})
		if err != nil {
			t.Fatalf("previewMirrorWithEnv arm: %v", err)
		}
		if len(plan.Changes) != 1 || !strings.Contains(plan.Changes[0].AfterContent, "Server = https://mirrors.ustc.edu.cn/archlinuxarm/$arch/$repo") {
			t.Fatalf("expected archlinuxarm ustc URL, got %+v", plan.Changes)
		}

		// Official preset for ARM
		offPlan, err := b.previewMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
			PresetID: "official",
			Protocol: "http",
			Mode:     "template",
		})
		if err != nil {
			t.Fatalf("previewMirrorWithEnv arm official: %v", err)
		}
		if !strings.Contains(offPlan.Changes[0].AfterContent, "Server = http://mirror.archlinuxarm.org/$arch/$repo") {
			t.Fatalf("expected mirror.archlinuxarm.org in official ARM template:\n%s", offPlan.Changes[0].AfterContent)
		}
	})

	// 3. Manjaro branch preservation & template mode
	t.Run("manjaro_and_template", func(t *testing.T) {
		tmp := t.TempDir()
		pacDir := filepath.Join(tmp, "pacman.d")
		osRel := filepath.Join(tmp, "os-release")
		_ = os.MkdirAll(pacDir, 0o755)
		_ = os.WriteFile(osRel, []byte("ID=manjaro\nPRETTY_NAME=\"Manjaro Linux\"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(pacDir, "mirrorlist"), []byte("Server = https://mirrors.manjaro.org/repo/testing/$repo/$arch\n"), 0o644)

		env := pacmanEnv{pacmanConfPath: filepath.Join(tmp, "pacman.conf"), pacmanDir: pacDir, osReleasePath: osRel, hasPacman: true, unameArch: "x86_64", goos: "linux", goarch: "amd64"}
		plan, err := b.previewMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
			PresetID: "aliyun",
			Protocol: "https",
			Mode:     "template",
		})
		if err != nil {
			t.Fatalf("previewMirrorWithEnv manjaro: %v", err)
		}
		after := plan.Changes[0].AfterContent
		if !strings.Contains(after, "Server = https://mirrors.aliyun.com/manjaro/testing/$repo/$arch") {
			t.Fatalf("expected manjaro testing branch preserved in template:\n%s", after)
		}
		if !strings.Contains(after, "# Server = https://mirrors.manjaro.org/repo/testing/$repo/$arch") {
			t.Fatalf("expected previous active mirror documented in comments:\n%s", after)
		}
	})
}

func TestPacmanSaveApplyDeleteAndRollback(t *testing.T) {
	tmp := t.TempDir()
	pacDir := filepath.Join(tmp, "pacman.d")
	confPath := filepath.Join(tmp, "pacman.conf")
	osRel := filepath.Join(tmp, "os-release")
	_ = os.MkdirAll(pacDir, 0o755)
	_ = os.WriteFile(osRel, []byte("ID=arch\n"), 0o644)
	_ = os.WriteFile(confPath, []byte("[options]\nColor\n[core]\nInclude = /etc/pacman.d/mirrorlist\n"), 0o644)

	origMirror := "Server = https://geo.mirror.pkgbuild.com/$repo/os/$arch\n"
	mirrorPath := filepath.Join(pacDir, "mirrorlist")
	_ = os.WriteFile(mirrorPath, []byte(origMirror), 0o644)

	b := &pacmanPkgBackend{}
	failEnv := pacmanEnv{
		pacmanConfPath: confPath,
		pacmanDir:      pacDir,
		osReleasePath:  osRel,
		hasPacman:      true,
		goos:           "linux",
		goarch:         "amd64",
		runUpdateFn: func(ctx context.Context) (string, int64, error) {
			return "error: failed to synchronize all databases", 42, fmt.Errorf("exit status 1")
		},
	}

	// 1. Save rollback on update failure
	res, err := b.saveFileWithEnv(context.Background(), failEnv, mirrorPath, "Server = https://bad.example.com/$repo/os/$arch\n", true, true)
	if err == nil || res["rolled_back"] != true {
		t.Fatalf("expected SaveFile rollback on update error, got res=%+v err=%v", res, err)
	}
	disk, _ := os.ReadFile(mirrorPath)
	if string(disk) != origMirror {
		t.Fatalf("expected original mirrorlist restored, got:\n%s", string(disk))
	}

	// 2. ApplyMirror rollback on update failure
	res, err = b.applyMirrorWithEnv(context.Background(), failEnv, PkgMirrorRequest{
		PresetID:        "tuna",
		Protocol:        "https",
		Mode:            "rewrite",
		RunUpdate:       true,
		RollbackOnError: true,
	})
	if err == nil || res["rolled_back"] != true {
		t.Fatalf("expected ApplyMirror rollback on update error, got res=%+v err=%v", res, err)
	}
	disk2, _ := os.ReadFile(mirrorPath)
	if string(disk2) != origMirror {
		t.Fatalf("expected original mirrorlist restored after mirror rollback, got:\n%s", string(disk2))
	}

	// 3. Successful ApplyMirror
	okEnv := failEnv
	okEnv.runUpdateFn = func(ctx context.Context) (string, int64, error) {
		return ":: Synchronizing package databases...", 25, nil
	}
	res, err = b.applyMirrorWithEnv(context.Background(), okEnv, PkgMirrorRequest{
		PresetID:  "tuna",
		Protocol:  "https",
		Mode:      "rewrite",
		RunUpdate: true,
	})
	if err != nil {
		t.Fatalf("expected successful ApplyMirror, got err=%v", err)
	}
	snap, ok := res["snapshot"].(PkgSourcesSnapshot)
	if !ok || len(snap.ActiveMirrors) != 1 || snap.ActiveMirrors[0] != "mirrors.tuna.tsinghua.edu.cn" {
		t.Fatalf("unexpected snapshot after ApplyMirror: %+v", res["snapshot"])
	}

	// 4. Delete extra mirrorlist file succeeds, main mirrorlist fails
	extraPath := filepath.Join(pacDir, "archlinuxcn-mirrorlist")
	_ = os.WriteFile(extraPath, []byte("Server = https://mirrors.tuna.tsinghua.edu.cn/archlinuxcn/$arch\n"), 0o644)
	if _, err := b.deleteFileWithEnv(context.Background(), okEnv, mirrorPath); err == nil {
		t.Fatalf("expected error deleting main mirrorlist")
	}
	if _, err := b.deleteFileWithEnv(context.Background(), okEnv, extraPath); err != nil {
		t.Fatalf("expected DeleteFile on extra mirrorlist to succeed: %v", err)
	}
	if _, statErr := os.Stat(extraPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected %s to be deleted", extraPath)
	}
}
