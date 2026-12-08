package main

import (
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGetStateDirDefaultNonWindows(t *testing.T) {
	// On non-Windows platforms the historical ./data/agent default must hold.
	if got := getStateDirDefault(); got != "./data/agent" {
		t.Fatalf("getStateDirDefault = %q, want ./data/agent", got)
	}
}

func TestInstallOptionsShape(t *testing.T) {
	opts := installOptions{
		masterURL:  "http://m:8080",
		token:      "tok",
		stateDir:   "/tmp/agent",
		hbInterval: 15 * time.Second,
	}
	if opts.masterURL != "http://m:8080" || opts.token != "tok" ||
		opts.stateDir != "/tmp/agent" || opts.hbInterval != 15*time.Second {
		t.Fatalf("installOptions round-trip failed: %#v", opts)
	}
}

func TestInstallServiceUnsupportedOnNonWindows(t *testing.T) {
	logger := log.New(io.Discard, "[test] ", 0)
	if err := installServiceWindows(installOptions{}, logger); err == nil {
		t.Fatal("install-service should fail on non-Windows platforms")
	}
	if err := uninstallServiceWindows(logger); err == nil {
		t.Fatal("uninstall-service should fail on non-Windows platforms")
	}
}

func TestStateDirFlagResolutionSemantics(t *testing.T) {
	// Mirrors main(): empty flag => platform default, explicit flag wins.
	resolve := func(flagValue string) string {
		if flagValue == "" {
			return getStateDirDefault()
		}
		return flagValue
	}
	if got := resolve(""); got != getStateDirDefault() {
		t.Fatalf("empty flag should fall back to platform default, got %q", got)
	}
	if got := resolve("/custom/dir"); got != "/custom/dir" {
		t.Fatalf("explicit flag must be preserved, got %q", got)
	}
}

// TestRunAgentBinaryCompilesAndFlags builds the binary once and checks that the
// new flags are registered and the agent still exits cleanly on context cancel.
func TestRunAgentBinaryCompilesAndFlags(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping binary build test in short mode")
	}
	bin := filepath.Join(t.TempDir(), "bp-agent-test")
	cmd := exec.Command("go", "build", "-o", bin, "./")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	help := exec.Command(bin, "-help")
	out, _ := help.CombinedOutput() // exits 2 after printing usage
	text := string(out)
	for _, want := range []string{"-install-service", "-uninstall-service", "-service", "-master", "-state-dir", "-heartbeat-interval"} {
		if !strings.Contains(text, want) {
			t.Errorf("help output missing flag %s:\n%s", want, text)
		}
	}

	// Non-Windows: install/uninstall must report the unsupported error and exit non-zero.
	inst := exec.Command(bin, "-install-service")
	instOut, instErr := inst.CombinedOutput()
	if instErr == nil {
		t.Fatalf("install-service should exit non-zero on non-Windows, output: %s", instOut)
	}
	if !strings.Contains(string(instOut), "only supported on Windows") {
		t.Errorf("unexpected install-service error: %s", instOut)
	}

	uninst := exec.Command(bin, "-uninstall-service")
	uninstOut, uninstErr := uninst.CombinedOutput()
	if uninstErr == nil {
		t.Fatalf("uninstall-service should exit non-zero on non-Windows, output: %s", uninstOut)
	}
	if !strings.Contains(string(uninstOut), "only supported on Windows") {
		t.Errorf("unexpected uninstall-service error: %s", uninstOut)
	}
}

// TestAgentRunsForegroundAndStopsOnSignal verifies the historical foreground
// behaviour is preserved: the agent starts, attempts to reach the master and
// shuts down cleanly when its context is cancelled (SIGINT).
func TestAgentRunsForegroundAndStopsOnSignal(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping runtime test in short mode")
	}
	bin := filepath.Join(t.TempDir(), "bp-agent-run")
	if out, err := exec.Command("go", "build", "-o", bin, "./").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	stateDir := t.TempDir()
	// Pre-seed credentials so the agent skips enrollment and enters its
	// reconnect loop (master is unreachable on port 1) — the state a running
	// agent lives in and the state SIGINT must interrupt cleanly.
	creds := ` {
		"master_url": "http://127.0.0.1:1",
		"node_id": "test-node",
		"node_secret": "test-secret",
		"heartbeat_interval_sec": 1
	}`
	if err := os.WriteFile(filepath.Join(stateDir, "credentials.json"), []byte(creds), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-master", "http://127.0.0.1:1", "-state-dir", stateDir,
		"-heartbeat-interval", "1s")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	buf := make([]byte, 512)
	_ = stdout // drain concurrently to avoid pipe deadlock
	done := make(chan []byte, 1)
	go func() {
		n, _ := stdout.Read(buf)
		done <- buf[:n]
	}()

	// Give the agent time to start, attempt enrollment and enter the reconnect
	// loop, then interrupt it like Ctrl-C.
	time.Sleep(1500 * time.Millisecond)
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatalf("signal agent: %v", err)
	}

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case err := <-waitCh:
		if err != nil {
			t.Fatalf("agent should exit cleanly on SIGINT, got: %v", err)
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("agent did not exit within 10s after SIGINT")
	}
}
