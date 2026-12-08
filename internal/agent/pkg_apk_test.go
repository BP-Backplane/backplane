package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestApkBackendRegistrationAndDetect(t *testing.T) {
	b, ok := getPkgManager("apk")
	if !ok {
		t.Fatalf("expected apk backend to be registered")
	}
	if b.ID() != "apk" || b.Label() != "APK (Alpine Linux)" || b.UpdateCmd() != "apk update" {
		t.Fatalf("unexpected apk metadata: id=%s label=%s cmd=%s", b.ID(), b.Label(), b.UpdateCmd())
	}

	tmp := t.TempDir()
	reposPath := filepath.Join(tmp, "repositories")
	_ = os.WriteFile(reposPath, []byte("https://dl-cdn.alpinelinux.org/alpine/v3.20/main\n"), 0o644)

	if detectApkWithEnv(apkEnv{reposPath: reposPath, hasApk: true, goos: "darwin"}) {
		t.Fatalf("expected Detect false on non-linux")
	}
	if detectApkWithEnv(apkEnv{reposPath: reposPath, hasApk: false, goos: "linux"}) {
		t.Fatalf("expected Detect false when apk missing in PATH")
	}
	if detectApkWithEnv(apkEnv{reposPath: filepath.Join(tmp, "missing"), hasApk: true, goos: "linux"}) {
		t.Fatalf("expected Detect false when repositories file missing")
	}
	if !detectApkWithEnv(apkEnv{reposPath: reposPath, hasApk: true, goos: "linux"}) {
		t.Fatalf("expected Detect true when apk in PATH and repositories exists on linux")
	}
}

func TestApkParseRepositories(t *testing.T) {
	raw := `# Alpine Linux repositories
https://dl-cdn.alpinelinux.org/alpine/v3.20/main
#https://dl-cdn.alpinelinux.org/alpine/v3.20/community
# https://dl-cdn.alpinelinux.org/alpine/edge/main
@edge https://dl-cdn.alpinelinux.org/alpine/edge/testing
/media/cdrom/apks
`
	entries := parseApkRepositories(raw)
	if len(entries) != 5 {
		t.Fatalf("expected 5 parsed entries, got %d: %+v", len(entries), entries)
	}

	if !entries[0].Enabled || entries[0].URIs[0] != "https://dl-cdn.alpinelinux.org/alpine/v3.20/main" ||
		entries[0].Suites[0] != "v3.20" || entries[0].Components[0] != "main" {
		t.Fatalf("unexpected entry 0: %+v", entries[0])
	}
	if entries[1].Enabled || entries[1].Suites[0] != "v3.20" || entries[1].Components[0] != "community" {
		t.Fatalf("unexpected commented entry 1: %+v", entries[1])
	}
	if entries[2].Enabled || entries[2].Suites[0] != "edge" || entries[2].Components[0] != "main" {
		t.Fatalf("unexpected commented entry 2: %+v", entries[2])
	}
	if !entries[3].Enabled || entries[3].Options != "@edge" || entries[3].Suites[0] != "edge" || entries[3].Components[0] != "testing" {
		t.Fatalf("unexpected @edge entry 3: %+v", entries[3])
	}
	if !entries[4].Enabled || entries[4].URIs[0] != "/media/cdrom/apks" {
		t.Fatalf("unexpected local path entry 4: %+v", entries[4])
	}
}

func TestApkValidatePathAndContent(t *testing.T) {
	tmp := t.TempDir()
	apkDir := filepath.Join(tmp, "apk")
	_ = os.MkdirAll(apkDir, 0o755)
	reposPath := filepath.Join(apkDir, "repositories")
	env := apkEnv{reposPath: reposPath}

	if p, err := validateApkPath(env, reposPath, true); err != nil || p != reposPath {
		t.Fatalf("expected valid repositories path, got p=%s err=%v", p, err)
	}
	if _, err := validateApkPath(env, reposPath, false); err == nil {
		t.Fatalf("expected error deleting main repositories file")
	}
	if _, err := validateApkPath(env, filepath.Join(apkDir, "../passwd"), true); err == nil {
		t.Fatalf("expected path traversal rejection")
	}
	if _, err := validateApkPath(env, filepath.Join(apkDir, "other"), true); err == nil {
		t.Fatalf("expected non-whitelisted path rejection")
	}

	target := filepath.Join(tmp, "real-repos")
	_ = os.WriteFile(target, []byte("https://dl-cdn.alpinelinux.org/alpine/v3.20/main\n"), 0o644)
	if err := os.Symlink(target, reposPath); err == nil {
		if _, sErr := validateApkPath(env, reposPath, true); sErr == nil {
			t.Fatalf("expected symlink rejection")
		}
		_ = os.Remove(reposPath)
	}

	validContent := `# comment
https://mirrors.tuna.tsinghua.edu.cn/alpine/v3.20/main
@edge http://mirrors.ustc.edu.cn/alpine/edge/testing
/media/cdrom/apks
`
	if diags := validateApkContent(validContent); len(diags) != 0 {
		t.Fatalf("expected valid apk repositories content, got %+v", diags)
	}
	if diags := validateApkContent("ftp://example.com/alpine/v3.20/main\n"); len(diags) == 0 {
		t.Fatalf("expected error for non-http/https scheme")
	}
	if diags := validateApkContent("@edge\n"); len(diags) == 0 {
		t.Fatalf("expected error for @tag without URL")
	}
	if diags := validateApkContent("https://example.com/alpine/v3.20/main extra\n"); len(diags) == 0 {
		t.Fatalf("expected error for extra tokens on line")
	}
	if diags := validateApkContent("relative/path\n"); len(diags) == 0 {
		t.Fatalf("expected error for relative local path")
	}
}

func TestApkMirrorPlanRewriteAndTemplate(t *testing.T) {
	b := &apkPkgBackend{}

	t.Run("rewrite_preserves_branch_repo_tag_and_comments", func(t *testing.T) {
		tmp := t.TempDir()
		reposPath := filepath.Join(tmp, "repositories")
		osRel := filepath.Join(tmp, "os-release")
		_ = os.WriteFile(osRel, []byte("ID=alpine\nVERSION_ID=3.20.3\nPRETTY_NAME=\"Alpine Linux v3.20\"\n"), 0o644)
		_ = os.WriteFile(reposPath, []byte(`# Alpine main repos
https://dl-cdn.alpinelinux.org/alpine/v3.20/main
https://dl-cdn.alpinelinux.org/alpine/v3.20/community
#https://dl-cdn.alpinelinux.org/alpine/latest-stable/main
@edge https://dl-cdn.alpinelinux.org/alpine/edge/testing
/media/cdrom/apks
`), 0o644)

		env := apkEnv{reposPath: reposPath, osReleasePath: osRel, hasApk: true, goos: "linux", goarch: "amd64"}
		plan, err := b.previewMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
			PresetID: "tuna",
			Protocol: "https",
			Mode:     "rewrite",
		})
		if err != nil {
			t.Fatalf("previewMirrorWithEnv: %v", err)
		}
		if len(plan.Changes) != 1 {
			t.Fatalf("expected 1 change, got %d", len(plan.Changes))
		}
		after := plan.Changes[0].AfterContent
		if !strings.Contains(after, "https://mirrors.tuna.tsinghua.edu.cn/alpine/v3.20/main\n") {
			t.Fatalf("expected v3.20/main rewritten:\n%s", after)
		}
		if !strings.Contains(after, "https://mirrors.tuna.tsinghua.edu.cn/alpine/v3.20/community\n") {
			t.Fatalf("expected v3.20/community rewritten:\n%s", after)
		}
		if !strings.Contains(after, "#https://dl-cdn.alpinelinux.org/alpine/latest-stable/main\n") {
			t.Fatalf("expected commented line left untouched:\n%s", after)
		}
		if !strings.Contains(after, "@edge https://mirrors.tuna.tsinghua.edu.cn/alpine/edge/testing\n") {
			t.Fatalf("expected @edge tag and branch preserved:\n%s", after)
		}
		if !strings.Contains(after, "/media/cdrom/apks\n") {
			t.Fatalf("expected local path untouched:\n%s", after)
		}

		// Custom URL with /alpine suffix should not double /alpine/alpine
		customPlan, err := b.previewMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
			PresetID:      "custom",
			CustomBaseURL: "http://mirror.internal.local/alpine",
			Mode:          "rewrite",
		})
		if err != nil {
			t.Fatalf("custom previewMirrorWithEnv: %v", err)
		}
		if !strings.Contains(customPlan.Changes[0].AfterContent, "http://mirror.internal.local/alpine/v3.20/main\n") {
			t.Fatalf("unexpected custom rewrite:\n%s", customPlan.Changes[0].AfterContent)
		}
	})

	t.Run("template_version_and_edge", func(t *testing.T) {
		tmp := t.TempDir()
		reposPath := filepath.Join(tmp, "repositories")
		osRel := filepath.Join(tmp, "os-release")
		_ = os.WriteFile(reposPath, []byte("# empty\n"), 0o644)
		_ = os.WriteFile(osRel, []byte("ID=alpine\nVERSION_ID=3.20.3\n"), 0o644)

		env := apkEnv{reposPath: reposPath, osReleasePath: osRel, hasApk: true, goos: "linux", goarch: "amd64"}
		plan, err := b.previewMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
			PresetID: "aliyun",
			Protocol: "http",
			Mode:     "template",
		})
		if err != nil {
			t.Fatalf("previewMirrorWithEnv template: %v", err)
		}
		after := plan.Changes[0].AfterContent
		if !strings.Contains(after, "http://mirrors.aliyun.com/alpine/v3.20/main\n") ||
			!strings.Contains(after, "http://mirrors.aliyun.com/alpine/v3.20/community\n") {
			t.Fatalf("unexpected template output for v3.20:\n%s", after)
		}

		// Edge detection from VERSION_ID
		_ = os.WriteFile(osRel, []byte("ID=alpine\nVERSION_ID=3.21_alpha20240923\n"), 0o644)
		edgePlan, err := b.previewMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
			PresetID: "official",
			Protocol: "https",
			Mode:     "template",
		})
		if err != nil {
			t.Fatalf("previewMirrorWithEnv edge template: %v", err)
		}
		edgeAfter := edgePlan.Changes[0].AfterContent
		if !strings.Contains(edgeAfter, "https://dl-cdn.alpinelinux.org/alpine/edge/main\n") ||
			!strings.Contains(edgeAfter, "https://dl-cdn.alpinelinux.org/alpine/edge/community\n") {
			t.Fatalf("unexpected edge template output:\n%s", edgeAfter)
		}
	})
}

func TestApkSaveApplyDeleteAndRollback(t *testing.T) {
	tmp := t.TempDir()
	reposPath := filepath.Join(tmp, "repositories")
	osRel := filepath.Join(tmp, "os-release")
	_ = os.WriteFile(osRel, []byte("ID=alpine\nVERSION_ID=3.20.1\n"), 0o644)

	origRepos := "https://dl-cdn.alpinelinux.org/alpine/v3.20/main\nhttps://dl-cdn.alpinelinux.org/alpine/v3.20/community\n"
	_ = os.WriteFile(reposPath, []byte(origRepos), 0o644)

	b := &apkPkgBackend{}
	failEnv := apkEnv{
		reposPath:     reposPath,
		osReleasePath: osRel,
		hasApk:        true,
		goos:          "linux",
		goarch:        "amd64",
		runUpdateFn: func(ctx context.Context) (string, int64, error) {
			return "ERROR: unsatisfiable constraints", 15, fmt.Errorf("exit status 1")
		},
	}

	// 1. Save rollback on apk update failure
	res, err := b.saveFileWithEnv(context.Background(), failEnv, reposPath, "https://bad.example.com/alpine/v3.20/main\n", true, true)
	if err == nil || res["rolled_back"] != true {
		t.Fatalf("expected SaveFile rollback on update error, got res=%+v err=%v", res, err)
	}
	disk, _ := os.ReadFile(reposPath)
	if string(disk) != origRepos {
		t.Fatalf("expected original repositories restored, got:\n%s", string(disk))
	}

	// 2. ApplyMirror rollback on apk update failure
	res, err = b.applyMirrorWithEnv(context.Background(), failEnv, PkgMirrorRequest{
		PresetID:        "ustc",
		Protocol:        "https",
		Mode:            "rewrite",
		RunUpdate:       true,
		RollbackOnError: true,
	})
	if err == nil || res["rolled_back"] != true {
		t.Fatalf("expected ApplyMirror rollback on update error, got res=%+v err=%v", res, err)
	}
	disk2, _ := os.ReadFile(reposPath)
	if string(disk2) != origRepos {
		t.Fatalf("expected original repositories restored after mirror rollback, got:\n%s", string(disk2))
	}

	// 3. Successful ApplyMirror
	okEnv := failEnv
	okEnv.runUpdateFn = func(ctx context.Context) (string, int64, error) {
		return "fetch https://mirrors.ustc.edu.cn/alpine/v3.20/main/x86_64/APKINDEX.tar.gz\nOK: 24123 distinct packages available", 30, nil
	}
	res, err = b.applyMirrorWithEnv(context.Background(), okEnv, PkgMirrorRequest{
		PresetID:  "ustc",
		Protocol:  "https",
		Mode:      "rewrite",
		RunUpdate: true,
	})
	if err != nil {
		t.Fatalf("expected ApplyMirror success, got %v", err)
	}
	snap, ok := res["snapshot"].(PkgSourcesSnapshot)
	if !ok || len(snap.ActiveMirrors) != 1 || snap.ActiveMirrors[0] != "mirrors.ustc.edu.cn" {
		t.Fatalf("unexpected snapshot after ApplyMirror: %+v", res["snapshot"])
	}

	// 4. DeleteFile must reject /etc/apk/repositories
	if _, err := b.deleteFileWithEnv(context.Background(), okEnv, reposPath); err == nil {
		t.Fatalf("expected error deleting /etc/apk/repositories")
	}
}
