package agent

import (
	"context"
	"os"
	"sync"
	"testing"
)

// The barrier pattern: the mirror-switch goroutine signals when it is inside
// its transaction (holding configTxnMu, file already written). The save
// goroutine waits for that signal, then runs SavePkgFileWithRollback. Because
// configTxnMu serializes the whole transaction, the save is guaranteed to
// commit after the mirror switch has released the lock, so the acknowledged
// save content survives and is never overwritten by the mirror's AfterContent.

// TestDnfMirrorSwitchDoesNotClobberConcurrentSave covers the DNF/YUM backend.
func TestDnfMirrorSwitchDoesNotClobberConcurrentSave(t *testing.T) {
	tmp := t.TempDir()
	reposDir := tmp + "/yum.repos.d"
	if err := os.MkdirAll(reposDir, 0o755); err != nil {
		t.Fatal(err)
	}
	osRel := tmp + "/os-release"
	_ = os.WriteFile(osRel, []byte("ID=rocky\nVERSION_ID=\"9.4\"\n"), 0o644)

	repoPath := reposDir + "/rocky.repo"
	origRepo := "[baseos]\nname=BaseOS\nbaseurl=https://dl.rockylinux.org/pub/rocky/$releasever/BaseOS/$basearch/os/\nenabled=1\n"
	if err := os.WriteFile(repoPath, []byte(origRepo), 0o644); err != nil {
		t.Fatal(err)
	}

	// The save commits a valid repo file; the mirror switch must not clobber it.
	savedRepo := "[baseos]\nname=BaseOS\nbaseurl=https://mirrors.tuna.tsinghua.edu.cn/rocky/$releasever/BaseOS/$basearch/os/\nenabled=1\n"

	saveEnv := dnfEnv{
		reposDir:      reposDir,
		osReleasePath: osRel,
		hasDnf:        true,
		goos:          "linux",
		goarch:        "amd64",
		runUpdateFn: func(context.Context) (string, int64, error) {
			return "makecache ok", 10, nil
		},
	}

	var wg sync.WaitGroup
	wg.Add(2)

	mirrorInUpdate := make(chan struct{})
	mirrorErrCh := make(chan error, 1)
	go func() {
		defer wg.Done()
		// Signal once inside the mirror transaction (configTxnMu held, file written).
		env := dnfEnv{
			reposDir:      reposDir,
			osReleasePath: osRel,
			hasDnf:        true,
			goos:          "linux",
			goarch:        "amd64",
			runUpdateFn: func(context.Context) (string, int64, error) {
				close(mirrorInUpdate)
				return "makecache ok", 10, nil
			},
		}
		_, err := applyDnfMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
			PresetID:  "ustc",
			Protocol:  "https",
			RunUpdate: true,
		})
		mirrorErrCh <- err
	}()

	saveErrCh := make(chan error, 1)
	go func() {
		defer wg.Done()
		// Wait until the mirror switch is inside its transaction, then commit.
		<-mirrorInUpdate
		_, err := saveDnfRepoFileWithEnv(context.Background(), saveEnv, repoPath, savedRepo, true, false)
		saveErrCh <- err
	}()

	wg.Wait()
	if err := <-mirrorErrCh; err != nil {
		t.Fatalf("mirror switch failed: %v", err)
	}
	if err := <-saveErrCh; err != nil {
		t.Fatalf("save failed: %v", err)
	}
	disk, err := os.ReadFile(repoPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(disk) != savedRepo {
		t.Fatalf("expected acknowledged save to survive, got:\n%s", string(disk))
	}
}

// TestDnfMirrorSwitchTransactionCompletesBeforeSave covers the reverse
// ordering: the mirror switch's transaction completes first, then the save
// lands on top. The final content must be the save's content.
func TestDnfMirrorSwitchTransactionCompletesBeforeSave(t *testing.T) {
	tmp := t.TempDir()
	reposDir := tmp + "/yum.repos.d"
	if err := os.MkdirAll(reposDir, 0o755); err != nil {
		t.Fatal(err)
	}
	osRel := tmp + "/os-release"
	_ = os.WriteFile(osRel, []byte("ID=rocky\nVERSION_ID=\"9.4\"\n"), 0o644)

	repoPath := reposDir + "/rocky.repo"
	origRepo := "[baseos]\nname=BaseOS\nbaseurl=https://dl.rockylinux.org/pub/rocky/$releasever/BaseOS/$basearch/os/\nenabled=1\n"
	if err := os.WriteFile(repoPath, []byte(origRepo), 0o644); err != nil {
		t.Fatal(err)
	}
	savedRepo := "[baseos]\nname=BaseOS\nbaseurl=https://mirrors.ustc.edu.cn/rocky/$releasever/BaseOS/$basearch/os/\nenabled=1\n"

	env := dnfEnv{
		reposDir:      reposDir,
		osReleasePath: osRel,
		hasDnf:        true,
		goos:          "linux",
		goarch:        "amd64",
		runUpdateFn: func(context.Context) (string, int64, error) {
			return "makecache ok", 10, nil
		},
	}

	var wg sync.WaitGroup
	wg.Add(2)

	mirrorDone := make(chan struct{})
	mirrorErrCh := make(chan error, 1)
	go func() {
		defer wg.Done()
		_, err := applyDnfMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
			PresetID:  "tuna",
			Protocol:  "https",
			RunUpdate: true,
		})
		close(mirrorDone)
		mirrorErrCh <- err
	}()

	saveErrCh := make(chan error, 1)
	go func() {
		defer wg.Done()
		<-mirrorDone
		_, err := saveDnfRepoFileWithEnv(context.Background(), env, repoPath, savedRepo, true, false)
		saveErrCh <- err
	}()

	wg.Wait()
	if err := <-mirrorErrCh; err != nil {
		t.Fatalf("mirror switch failed: %v", err)
	}
	if err := <-saveErrCh; err != nil {
		t.Fatalf("save failed: %v", err)
	}
	disk, err := os.ReadFile(repoPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(disk) != savedRepo {
		t.Fatalf("expected save on top, got:\n%s", string(disk))
	}
}

// TestApkMirrorSwitchDoesNotClobberConcurrentSave covers the APK backend.
func TestApkMirrorSwitchDoesNotClobberConcurrentSave(t *testing.T) {
	tmp := t.TempDir()
	reposPath := tmp + "/repositories"
	osRel := tmp + "/os-release"
	_ = os.WriteFile(osRel, []byte("ID=alpine\nVERSION_ID=3.20.1\n"), 0o644)
	origRepos := "https://dl-cdn.alpinelinux.org/alpine/v3.20/main\n"
	if err := os.WriteFile(reposPath, []byte(origRepos), 0o644); err != nil {
		t.Fatal(err)
	}
	savedRepos := "https://mirrors.tuna.tsinghua.edu.cn/alpine/v3.20/main\n"

	env := apkEnv{
		reposPath:     reposPath,
		osReleasePath: osRel,
		hasApk:        true,
		goos:          "linux",
		goarch:        "amd64",
		runUpdateFn: func(context.Context) (string, int64, error) {
			return "ok", 10, nil
		},
	}
	a := &apkPkgBackend{}

	var wg sync.WaitGroup
	wg.Add(2)

	mirrorInUpdate := make(chan struct{})
	mirrorErrCh := make(chan error, 1)
	go func() {
		defer wg.Done()
		env := apkEnv{
			reposPath:     reposPath,
			osReleasePath: osRel,
			hasApk:        true,
			goos:          "linux",
			goarch:        "amd64",
			runUpdateFn: func(context.Context) (string, int64, error) {
				close(mirrorInUpdate)
				return "ok", 10, nil
			},
		}
		_, err := a.applyMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
			PresetID:  "tuna",
			Protocol:  "https",
			RunUpdate: true,
		})
		mirrorErrCh <- err
	}()

	saveErrCh := make(chan error, 1)
	go func() {
		defer wg.Done()
		<-mirrorInUpdate
		_, err := a.saveFileWithEnv(context.Background(), env, reposPath, savedRepos, true, false)
		saveErrCh <- err
	}()

	wg.Wait()
	if err := <-mirrorErrCh; err != nil {
		t.Fatalf("mirror switch failed: %v", err)
	}
	if err := <-saveErrCh; err != nil {
		t.Fatalf("save failed: %v", err)
	}
	disk, err := os.ReadFile(reposPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(disk) != savedRepos {
		t.Fatalf("expected acknowledged save to survive, got:\n%s", string(disk))
	}
}

// TestZypperMirrorSwitchDoesNotClobberConcurrentSave covers the Zypper backend.
func TestZypperMirrorSwitchDoesNotClobberConcurrentSave(t *testing.T) {
	tmp := t.TempDir()
	reposDir := tmp + "/repos.d"
	if err := os.MkdirAll(reposDir, 0o755); err != nil {
		t.Fatal(err)
	}
	osRel := tmp + "/os-release"
	_ = os.WriteFile(osRel, []byte("ID=opensuse-tumbleweed\n"), 0o644)

	ossPath := reposDir + "/openSUSE-Tumbleweed-Oss.repo"
	origContent := "[openSUSE-Tumbleweed-Oss]\nname=openSUSE-Tumbleweed-Oss\nenabled=1\nbaseurl=https://download.opensuse.org/tumbleweed/repo/oss/\n"
	if err := os.WriteFile(ossPath, []byte(origContent), 0o644); err != nil {
		t.Fatal(err)
	}
	savedContent := "[openSUSE-Tumbleweed-Oss]\nname=openSUSE-Tumbleweed-Oss\nenabled=1\nbaseurl=https://mirrors.tuna.tsinghua.edu.cn/opensuse/tumbleweed/repo/oss/\n"

	env := zypperEnv{
		reposDir:      reposDir,
		osReleasePath: osRel,
		hasZypper:     true,
		goos:          "linux",
		goarch:        "amd64",
		runUpdateFn: func(context.Context) (string, int64, error) {
			return "refresh ok", 10, nil
		},
	}

	var wg sync.WaitGroup
	wg.Add(2)

	mirrorInUpdate := make(chan struct{})
	mirrorErrCh := make(chan error, 1)
	go func() {
		defer wg.Done()
		env := zypperEnv{
			reposDir:      reposDir,
			osReleasePath: osRel,
			hasZypper:     true,
			goos:          "linux",
			goarch:        "amd64",
			runUpdateFn: func(context.Context) (string, int64, error) {
				close(mirrorInUpdate)
				return "refresh ok", 10, nil
			},
		}
		_, err := applyZypperMirrorPlan(context.Background(), env, PkgMirrorRequest{
			PresetID:  "tuna",
			Protocol:  "https",
			RunUpdate: true,
		})
		mirrorErrCh <- err
	}()

	saveErrCh := make(chan error, 1)
	go func() {
		defer wg.Done()
		<-mirrorInUpdate
		_, err := saveZypperRepoFile(context.Background(), env, ossPath, savedContent, true, false)
		saveErrCh <- err
	}()

	wg.Wait()
	if err := <-mirrorErrCh; err != nil {
		t.Fatalf("mirror switch failed: %v", err)
	}
	if err := <-saveErrCh; err != nil {
		t.Fatalf("save failed: %v", err)
	}
	disk, err := os.ReadFile(ossPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(disk) != savedContent {
		t.Fatalf("expected acknowledged save to survive, got:\n%s", string(disk))
	}
}

// TestPacmanMirrorSwitchDoesNotClobberConcurrentSave covers the Pacman backend.
func TestPacmanMirrorSwitchDoesNotClobberConcurrentSave(t *testing.T) {
	tmp := t.TempDir()
	pacDir := tmp + "/pacman.d"
	confPath := tmp + "/pacman.conf"
	osRel := tmp + "/os-release"
	if err := os.MkdirAll(pacDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(osRel, []byte("ID=arch\n"), 0o644)
	_ = os.WriteFile(confPath, []byte("[options]\nColor\n[core]\nInclude = /etc/pacman.d/mirrorlist\n"), 0o644)

	mirrorPath := pacDir + "/mirrorlist"
	origMirror := "Server = https://geo.mirror.pkgbuild.com/$repo/os/$arch\n"
	if err := os.WriteFile(mirrorPath, []byte(origMirror), 0o644); err != nil {
		t.Fatal(err)
	}
	savedMirror := "Server = https://mirrors.tuna.tsinghua.edu.cn/archlinux/$repo/os/$arch\n"

	env := pacmanEnv{
		pacmanConfPath: confPath,
		pacmanDir:      pacDir,
		osReleasePath:  osRel,
		hasPacman:      true,
		goos:           "linux",
		goarch:         "amd64",
		runUpdateFn: func(context.Context) (string, int64, error) {
			return "sync ok", 10, nil
		},
	}
	p := &pacmanPkgBackend{}

	var wg sync.WaitGroup
	wg.Add(2)

	mirrorInUpdate := make(chan struct{})
	mirrorErrCh := make(chan error, 1)
	go func() {
		defer wg.Done()
		env := pacmanEnv{
			pacmanConfPath: confPath,
			pacmanDir:      pacDir,
			osReleasePath:  osRel,
			hasPacman:      true,
			goos:           "linux",
			goarch:         "amd64",
			runUpdateFn: func(context.Context) (string, int64, error) {
				close(mirrorInUpdate)
				return "sync ok", 10, nil
			},
		}
		_, err := p.applyMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
			PresetID:  "tuna",
			Protocol:  "https",
			RunUpdate: true,
		})
		mirrorErrCh <- err
	}()

	saveErrCh := make(chan error, 1)
	go func() {
		defer wg.Done()
		<-mirrorInUpdate
		_, err := p.saveFileWithEnv(context.Background(), env, mirrorPath, savedMirror, true, false)
		saveErrCh <- err
	}()

	wg.Wait()
	if err := <-mirrorErrCh; err != nil {
		t.Fatalf("mirror switch failed: %v", err)
	}
	if err := <-saveErrCh; err != nil {
		t.Fatalf("save failed: %v", err)
	}
	disk, err := os.ReadFile(mirrorPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(disk) != savedMirror {
		t.Fatalf("expected acknowledged save to survive, got:\n%s", string(disk))
	}
}

// TestBrewMirrorSwitchDoesNotClobberConcurrentSave covers the Homebrew backend.
func TestBrewMirrorSwitchDoesNotClobberConcurrentSave(t *testing.T) {
	tmp := t.TempDir()
	envFile := tmp + "/etc/homebrew/brew.env"
	if err := os.MkdirAll(tmp+"/etc/homebrew", 0o755); err != nil {
		t.Fatal(err)
	}
	initial := "HOMEBREW_API_DOMAIN=https://mirrors.ustc.edu.cn/homebrew-bottles/api\n"
	if err := os.WriteFile(envFile, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	savedEnv := "HOMEBREW_API_DOMAIN=https://mirrors.tuna.tsinghua.edu.cn/homebrew-bottles/api\n"

	env := brewEnv{
		brewBin:     tmp + "/bin/brew",
		brewPrefix:  tmp,
		brewEnvFile: envFile,
		goos:        "darwin",
		goarch:      "arm64",
		macProduct:  "macOS",
		macVersion:  "26.6.2",
		runUpdateFn: func(context.Context, brewEnv) (string, int64, error) {
			return "Already up-to-date.", 15, nil
		},
	}
	b := &brewPkgBackend{}

	var wg sync.WaitGroup
	wg.Add(2)

	mirrorInUpdate := make(chan struct{})
	mirrorErrCh := make(chan error, 1)
	go func() {
		defer wg.Done()
		env := brewEnv{
			brewBin:     tmp + "/bin/brew",
			brewPrefix:  tmp,
			brewEnvFile: envFile,
			goos:        "darwin",
			goarch:      "arm64",
			macProduct:  "macOS",
			macVersion:  "26.6.2",
			runUpdateFn: func(context.Context, brewEnv) (string, int64, error) {
				close(mirrorInUpdate)
				return "Already up-to-date.", 15, nil
			},
		}
		_, err := b.applyMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
			PresetID:  "tuna",
			Protocol:  "https",
			RunUpdate: true,
		})
		mirrorErrCh <- err
	}()

	saveErrCh := make(chan error, 1)
	go func() {
		defer wg.Done()
		<-mirrorInUpdate
		_, err := b.saveFileWithEnv(context.Background(), env, envFile, savedEnv, true, false)
		saveErrCh <- err
	}()

	wg.Wait()
	if err := <-mirrorErrCh; err != nil {
		t.Fatalf("mirror switch failed: %v", err)
	}
	if err := <-saveErrCh; err != nil {
		t.Fatalf("save failed: %v", err)
	}
	disk, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(disk) != savedEnv {
		t.Fatalf("expected acknowledged save to survive, got:\n%s", string(disk))
	}
}
