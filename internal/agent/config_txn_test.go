package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestSaveAptSourceFileSerializesConcurrentTransactions proves that a failing
// earlier configuration operation cannot undo an acknowledged successful save.
//
// Two concurrent SaveAptSourceFile transactions target the same source file.
// The failing one (contentB) starts first: it captures the pre-transaction
// original backup, writes contentB, and then stalls inside apt-get update.
// The succeeding one (contentA) commits contentA while the failing one is
// still running. When the failing update returns an error, its rollback
// restores the backup it captured. With configTxnMu serializing the whole
// transaction, the succeeding transaction commits after the failing one has
// fully rolled back, so contentA survives. Without the lock the failing
// transaction's rollback runs after the successful commit and clobbers
// contentA back to the stale original.
func TestSaveAptSourceFileSerializesConcurrentTransactions(t *testing.T) {
	tmp := t.TempDir()
	aptDir := filepath.Join(tmp, "apt")
	_ = os.MkdirAll(aptDir, 0o755)
	osRel := filepath.Join(tmp, "os-release")
	_ = os.WriteFile(osRel, []byte("ID=debian\nVERSION_CODENAME=bookworm\n"), 0o644)

	origContent := "deb https://deb.debian.org/debian bookworm main\n"
	mainPath := filepath.Join(aptDir, "sources.list")
	_ = os.WriteFile(mainPath, []byte(origContent), 0o644)

	contentA := "deb https://ok.mirror.example/debian bookworm main\n"
	contentB := "deb https://bad.mirror.example/debian bookworm main\n"

	// updateCalls carries each transaction's content in runUpdateFn order.
	updateCalls := make(chan string, 2)
	// failEntered is signalled when the failing transaction reaches runUpdateFn
	// (it has already captured its backup and written contentB).
	failEntered := make(chan struct{})

	env := aptEnv{
		aptDir:        aptDir,
		osReleasePath: osRel,
		hasAptGet:     true,
		dpkgArch:      "amd64",
		goos:          "linux",
		goarch:        "amd64",
		runUpdateFn: func(ctx context.Context) (string, int64, error) {
			content := <-updateCalls
			if content == contentB {
				close(failEntered)
				// Stall long enough that the succeeding transaction commits while
				// this failing transaction is still in-flight.
				time.Sleep(300 * time.Millisecond)
				return "E: Failed to fetch mirror", 120, fmt.Errorf("exit status 100")
			}
			return "ok", 10, nil
		},
	}

	var wg sync.WaitGroup
	wg.Add(2)

	// Failing transaction starts first so it captures the original backup.
	go func() {
		defer wg.Done()
		res, err := SaveAptSourceFile(context.Background(), env, mainPath, contentB, true, true)
		if err == nil {
			t.Errorf("failing save expected error, got nil")
		}
		if res["rolled_back"] != true {
			t.Errorf("failing save expected rolled_back, got res=%+v", res)
		}
	}()

	// Wait until the failing transaction is in-flight, then commit contentA.
	go func() {
		defer wg.Done()
		<-failEntered
		if _, err := SaveAptSourceFile(context.Background(), env, mainPath, contentA, true, true); err != nil {
			t.Errorf("succeeding save failed: %v", err)
		}
	}()

	// The goroutines above send their contents via runUpdateFn's updateCalls;
	// ensure the contents are queued in the right order by sending explicitly.
	go func() {
		updateCalls <- contentB
		<-failEntered
		updateCalls <- contentA
	}()

	wg.Wait()

	// The acknowledged successful save (contentA) must survive the failing
	// transaction's rollback.
	disk, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if string(disk) != contentA {
		t.Fatalf("expected acknowledged save %q to survive, got:\n%s", contentA, string(disk))
	}
}

// TestSaveAptSourceFileRollbackRestoresAcknowledgedSave covers the reverse
// ordering: the failing transaction acquires the lock first, rolls back to the
// original, and the succeeding transaction then commits on top. The final
// content must be the succeeding transaction's content.
func TestSaveAptSourceFileRollbackRestoresAcknowledgedSave(t *testing.T) {
	tmp := t.TempDir()
	aptDir := filepath.Join(tmp, "apt")
	_ = os.MkdirAll(aptDir, 0o755)
	osRel := filepath.Join(tmp, "os-release")
	_ = os.WriteFile(osRel, []byte("ID=debian\nVERSION_CODENAME=bookworm\n"), 0o644)

	origContent := "deb https://deb.debian.org/debian bookworm main\n"
	mainPath := filepath.Join(aptDir, "sources.list")
	_ = os.WriteFile(mainPath, []byte(origContent), 0o644)

	contentFail := "deb https://bad.mirror.example/debian bookworm main\n"
	contentOK := "deb https://ok.mirror.example/debian bookworm main\n"

	updateCalls := make(chan string, 2)
	env := aptEnv{
		aptDir:        aptDir,
		osReleasePath: osRel,
		hasAptGet:     true,
		dpkgArch:      "amd64",
		goos:          "linux",
		goarch:        "amd64",
		runUpdateFn: func(ctx context.Context) (string, int64, error) {
			content := <-updateCalls
			if content == contentFail {
				return "E: Failed to fetch mirror", 120, fmt.Errorf("exit status 100")
			}
			return "ok", 10, nil
		},
	}

	var barrier sync.WaitGroup
	barrier.Add(2)
	var wg sync.WaitGroup
	wg.Add(2)

	// failDone is signaled when the failing transaction completes; the succeeding
	// transaction only starts afterwards, so its commit is the final state.
	failDone := make(chan struct{})

	// Failing transaction proceeds first.
	go func() {
		defer wg.Done()
		barrier.Done()
		barrier.Wait()
		updateCalls <- contentFail
		if _, err := SaveAptSourceFile(context.Background(), env, mainPath, contentFail, true, true); err == nil {
			t.Errorf("failing save expected error")
		}
		close(failDone)
	}()

	go func() {
		defer wg.Done()
		barrier.Done()
		barrier.Wait()
		<-failDone
		updateCalls <- contentOK
		if _, err := SaveAptSourceFile(context.Background(), env, mainPath, contentOK, true, true); err != nil {
			t.Errorf("succeeding save failed: %v", err)
		}
	}()

	wg.Wait()

	disk, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if string(disk) != contentOK {
		t.Fatalf("expected succeeding save %q, got:\n%s", contentOK, string(disk))
	}
}
