package agent

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// bindMountEtcSystemd bind-mounts dir over /etc/systemd/system (via sudo) so the
// drop-in target path is writable in the test. It unmounts on cleanup.
func bindMountEtcSystemd(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat("/etc/systemd/system"); err != nil {
		t.Skipf("/etc/systemd/system unavailable: %v", err)
	}
	cmd := exec.Command("sudo", "mount", "--bind", dir, "/etc/systemd/system")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("bind mount failed: %v: %s", err, out)
	}
	t.Cleanup(func() {
		_ = exec.Command("sudo", "umount", "/etc/systemd/system").Run()
	})
}

// fakeSystemctl writes a shell script emulating the systemctl subset used by
// saveServiceUnitFile. fragmentPath is returned for `show`; restart fails when
// failRestart is true.
func fakeSystemctl(t *testing.T, dir, fragmentPath string, failRestart bool) string {
	t.Helper()
	script := "#!/bin/sh\n"
	script += "case \"$1\" in\n"
	script += "  show)\n"
	script += "    echo \"FragmentPath=" + fragmentPath + "\"\n"
	script += "    echo \"DropInPaths=\"\n"
	script += "    ;;\n"
	script += "  daemon-reload)\n"
	script += "    exit 0\n"
	script += "    ;;\n"
	script += "  restart)\n"
	if failRestart {
		script += "    echo \"Job for unit failed\" >&2\n    exit 1\n"
	} else {
		script += "    exit 0\n"
	}
	script += "    ;;\n"
	script += "  *)\n"
	script += "    exit 0\n"
	script += "    ;;\n"
	script += "esac\n"
	script += "exit 0\n"
	bin := filepath.Join(dir, "systemctl")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func withPath(t *testing.T, bin string) {
	t.Helper()
	t.Setenv("PATH", filepath.Dir(bin)+":"+os.Getenv("PATH"))
}

// setupUnitEnv prepares a writable /etc/systemd/system bind mount, a base unit at
// fragPath, and a fake systemctl on PATH. The fake systemctl reports the unit as a
// direct fragment under /etc/systemd/system so the save target is that path.
func setupUnitEnv(t *testing.T, tmp, fragPath, origContent string, failRestart bool) string {
	t.Helper()
	_ = os.MkdirAll(filepath.Dir(fragPath), 0o755)
	_ = os.WriteFile(fragPath, []byte(origContent), 0o644)
	bindMountEtcSystemd(t, tmp)
	// Report the fragment as the /etc/systemd/system path (which the bind mount maps
	// to tmp) so DetermineUnitEditTarget picks direct mode and the save target is
	// exactly fragPath.
	bin := fakeSystemctl(t, tmp, "/etc/systemd/system/"+filepath.Base(fragPath), failRestart)
	withPath(t, bin)
	return bin
}

// TestSaveServiceUnitFileRollbackOnRestartFailure verifies that when systemctl
// restart fails after the unit file was written, the rollback restores the
// original unit file content and the error reports the rollback.
func TestSaveServiceUnitFileRollbackOnRestartFailure(t *testing.T) {
	tmp := t.TempDir()
	fragPath := filepath.Join(tmp, "test-unit.service")
	origContent := "[Unit]\nDescription=Original\n[Service]\n"
	setupUnitEnv(t, tmp, fragPath, origContent, true)

	newContent := "[Service]\nExecStart=/bin/sleep 200\n"
	res, err := saveServiceUnitFile(context.Background(), "test-unit.service", newContent, true, "")
	if err == nil {
		t.Fatalf("expected restart failure, got res=%+v", res)
	}
	if !strings.Contains(err.Error(), "已自动回滚到修改前的单元文件") {
		t.Fatalf("expected rollback in error, got: %v", err)
	}
	disk, _ := os.ReadFile(fragPath)
	if string(disk) != origContent {
		t.Fatalf("expected original content restored, got:\n%s", string(disk))
	}
}

// TestSaveServiceUnitFileConcurrentTransactions proves that two concurrent unit
// edits are serialized: the acknowledged successful save survives the later
// failing transaction's rollback.
func TestSaveServiceUnitFileConcurrentTransactions(t *testing.T) {
	tmp := t.TempDir()
	fragPath := filepath.Join(tmp, "test-unit.service")
	origContent := "[Unit]\nDescription=Original\n[Service]\n"
	_ = os.MkdirAll(filepath.Dir(fragPath), 0o755)
	_ = os.WriteFile(fragPath, []byte(origContent), 0o644)

	contentA := "[Service]\nExecStart=/bin/sleep 111\n"
	contentB := "[Service]\nExecStart=/bin/sleep 222\n"

	// Restart fails only on the second transaction (tracked by a counter file).
	countFile := filepath.Join(tmp, "restart-count")
	script := "#!/bin/sh\n"
	script += "case \"$1\" in\n"
	script += "  show)\n"
	script += "    echo \"FragmentPath=/etc/systemd/system/test-unit.service\"\n"
	script += "    echo \"DropInPaths=\"\n"
	script += "    ;;\n"
	script += "  daemon-reload)\n"
	script += "    exit 0\n"
	script += "    ;;\n"
	script += "  restart)\n"
	script += "    n=$(cat " + countFile + " 2>/dev/null || echo 0)\n"
	script += "    n=$((n+1))\n"
	script += "    echo $n > " + countFile + "\n"
	script += "    if [ $n -ge 2 ]; then echo \"fail\" >&2; exit 1; fi\n"
	script += "    exit 0\n"
	script += "    ;;\n"
	script += "  *)\n"
	script += "    exit 0\n"
	script += "    ;;\n"
	script += "esac\n"
	script += "exit 0\n"
	bin := filepath.Join(tmp, "systemctl")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	withPath(t, bin)
	bindMountEtcSystemd(t, tmp)

	var wg sync.WaitGroup
	wg.Add(2)

	// firstDone is signaled when the first (contentA) transaction completes, so the
	// second transaction only starts after the first has fully committed/rolled back.
	firstDone := make(chan struct{})

	go func() {
		defer wg.Done()
		if _, err := saveServiceUnitFile(context.Background(), "test-unit.service", contentA, true, ""); err != nil {
			t.Errorf("first save failed: %v", err)
		}
		close(firstDone)
	}()
	go func() {
		defer wg.Done()
		<-firstDone
		if _, err := saveServiceUnitFile(context.Background(), "test-unit.service", contentB, true, ""); err == nil {
			t.Errorf("second save expected failure")
		}
	}()

	wg.Wait()

	disk, _ := os.ReadFile(fragPath)
	if string(disk) != contentA {
		t.Fatalf("expected acknowledged save %q to survive, got:\n%s", contentA, string(disk))
	}
}

// TestSaveServiceUnitFileRollbackUsesIndependentContext verifies that when the
// command context expires, the rollback still restores the unit file using an
// independent bounded context for the recovery reload/restart.
func TestSaveServiceUnitFileRollbackUsesIndependentContext(t *testing.T) {
	tmp := t.TempDir()
	fragPath := filepath.Join(tmp, "test-unit.service")
	origContent := "[Unit]\nDescription=Original\n[Service]\n"
	setupUnitEnv(t, tmp, fragPath, origContent, true)

	newContent := "[Service]\nExecStart=/bin/sleep 200\n"

	// Expire the command context shortly after resolve/verify run so the main
	// transaction reaches daemon-reload with an expired ctx; rollback must still
	// restore the file via its independent context.
	mainCtx, cancelMain := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancelMain()
	time.AfterFunc(3*time.Second, cancelMain)

	res, err := saveServiceUnitFile(mainCtx, "test-unit.service", newContent, true, "")
	if err == nil {
		t.Fatalf("expected failure with expired context, got res=%+v", res)
	}
	disk, _ := os.ReadFile(fragPath)
	if string(disk) != origContent {
		t.Fatalf("expected rollback to restore original content even with expired ctx, got:\n%s", string(disk))
	}
}

// TestSaveServiceUnitFileExpectedSha256 verifies that service_unit_save rejects
// a stale expected_sha256 before writing (inside the configTxnMu transaction)
// and succeeds when the hash matches or is omitted.
func TestSaveServiceUnitFileExpectedSha256(t *testing.T) {
	tmp := t.TempDir()
	fragPath := filepath.Join(tmp, "test-unit.service")
	origContent := "[Unit]\nDescription=Original\n[Service]\n"
	setupUnitEnv(t, tmp, fragPath, origContent, false)

	shaOf := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

	// Omitted sha256 keeps the pre-existing (no-constraint) behavior.
	first := "[Service]\nExecStart=/bin/sleep 111\n"
	if _, err := saveServiceUnitFile(context.Background(), "test-unit.service", first, false, ""); err != nil {
		t.Fatalf("save with omitted sha256 failed: %v", err)
	}

	// Matching sha256 is accepted.
	second := "[Service]\nExecStart=/bin/sleep 222\n"
	if _, err := saveServiceUnitFile(context.Background(), "test-unit.service", second, false, shaOf(first)); err != nil {
		t.Fatalf("save with matching sha256 failed: %v", err)
	}

	// Stale sha256 is rejected and the file is untouched.
	third := "[Service]\nExecStart=/bin/sleep 333\n"
	if _, err := saveServiceUnitFile(context.Background(), "test-unit.service", third, false, shaOf(origContent)); err == nil {
		t.Fatalf("expected mismatch rejection for stale expected_sha256")
	}
	disk, _ := os.ReadFile(fragPath)
	if string(disk) != second {
		t.Fatalf("rejected save must not modify the unit file, got:\n%s", string(disk))
	}
}
