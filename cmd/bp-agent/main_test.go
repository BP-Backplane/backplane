package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/agent"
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
	// Pre-seed credentials using the exact JSON shape internal/agent's
	// CredentialStore persists (see TestCredentialsFileFormatMatchesAgentStore
	// below), so the agent skips enrollment and enters its reconnect loop
	// (master is unreachable on port 1) — the state a running agent lives in
	// and the state SIGINT must interrupt cleanly.
	creds, err := json.Marshal(map[string]any{
		"master_url":             "http://127.0.0.1:1",
		"node_id":                "test-node",
		"node_secret":            "test-secret",
		"heartbeat_interval_sec": 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "credentials.json"), creds, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-master", "http://127.0.0.1:1", "-state-dir", stateDir,
		"-heartbeat-interval", "1s")
	var logBuf bytes.Buffer
	cmd.Stdout = &safeBuffer{w: &logBuf}
	cmd.Stderr = &safeBuffer{w: &logBuf}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	// Give the agent time to load credentials and enter the reconnect loop,
	// then interrupt it like Ctrl-C.
	time.Sleep(1500 * time.Millisecond)
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatalf("signal agent: %v", err)
	}

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case err := <-waitCh:
		if err != nil {
			t.Fatalf("agent should exit cleanly on SIGINT, got: %v\nlog:\n%s", err, logBuf.String())
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("agent did not exit within 10s after SIGINT\nlog:\n%s", logBuf.String())
	}

	// Assert the seeded credentials were actually consumed: the agent must
	// log "loaded existing credentials" (reconnect loop), never an enroll
	// attempt, before shutting down.
	logText := logBuf.String()
	if !strings.Contains(logText, "loaded existing credentials") {
		t.Errorf("expected reconnect loop (loaded existing credentials), log:\n%s", logText)
	}
	if strings.Contains(logText, "enroll") {
		t.Errorf("agent should not attempt enrollment with seeded credentials, log:\n%s", logText)
	}
}

// safeBuffer serialises concurrent Write calls from the exec'd process pipes.
type safeBuffer struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.w.Write(p)
}

// TestCredentialsFileFormatMatchesAgentStore pins the credentials.json shape
// the test harness writes to the shape internal/agent's CredentialStore
// actually persists and loads. If the agent store format changes, this test
// (and the SIGINT test above) must be updated in lockstep.
func TestCredentialsFileFormatMatchesAgentStore(t *testing.T) {
	dir := t.TempDir()
	creds := &agent.Credentials{
		MasterURL:            "http://127.0.0.1:8080",
		NodeID:               "node-1",
		NodeSecret:           "secret-1",
		HeartbeatIntervalSec: 7,
	}
	store := agent.NewCredentialStore(dir)
	if err := store.Save(creds); err != nil {
		t.Fatalf("store.Save: %v", err)
	}

	// The file the SIGINT test writes by hand must round-trip identically.
	raw, err := os.ReadFile(filepath.Join(dir, "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fromFile map[string]any
	if err := json.Unmarshal(raw, &fromFile); err != nil {
		t.Fatalf("credentials.json is not valid JSON (%q): %v", raw, err)
	}
	for key, want := range map[string]any{
		"master_url":             creds.MasterURL,
		"node_id":                creds.NodeID,
		"node_secret":            creds.NodeSecret,
		"heartbeat_interval_sec": float64(creds.HeartbeatIntervalSec),
	} {
		if got, ok := fromFile[key]; !ok || got != want {
			t.Errorf("credentials.json[%q] = %v (%T), want %v (%T)", key, got, got, want, want)
		}
	}

	// And the store must load it back.
	loaded, err := store.Load()
	if err != nil || loaded == nil {
		t.Fatalf("store.Load: creds=%v err=%v", loaded, err)
	}
	if *loaded != *creds {
		t.Errorf("round-trip mismatch: got %+v want %+v", loaded, creds)
	}
}

// TestDispatcherDecisionLogic covers the pure decision function behind the
// Windows SCM context setup: dispatcher failure must yield a usable fallback
// context, dispatcher success a cancelled one. Lives here (not behind the
// windows build tag) because the logic is platform-independent.
func TestDispatcherDecisionLogic(t *testing.T) {
	// Success (dispatcher returned) → cancelled context, no fallback mode.
	if d := decideContext(outcomeDispatched); !d.cancelled || d.mode != "" {
		t.Errorf("outcomeDispatched: got %+v, want cancelled with empty mode", d)
	}
	// Not-SCM-launched (87/1062) → foreground fallback, not cancelled.
	if d := decideContext(outcomeNotSCMLaunched); d.cancelled || d.mode != "not-scm-launched" {
		t.Errorf("outcomeNotSCMLaunched: got %+v, want not-scm-launched fallback", d)
	}
	// Any other failure → generic fallback, still usable.
	if d := decideContext(outcomeGeneric); d.cancelled || d.mode != "generic-error" {
		t.Errorf("outcomeGeneric: got %+v, want generic-error fallback", d)
	}
	// The fallback contexts must actually be usable (cancellable).
	for _, outcome := range []dispatcherOutcome{outcomeNotSCMLaunched, outcomeGeneric} {
		if decideContext(outcome).cancelled {
			t.Fatalf("%v fallback must not be pre-cancelled", outcome)
		}
	}
}

// TestDispatcherFailureClassification covers the Win32 error-code mapping used
// to detect "not started by the SCM". syscall.Errno exists on all platforms,
// so this is testable anywhere.
func TestDispatcherFailureClassification(t *testing.T) {
	if got := dispatcherFailure(nil); got != outcomeDispatched {
		t.Errorf("nil error should classify as dispatched, got %v", got)
	}
	// 87 ERROR_INVALID_PARAMETER: the Go-runtime-consumed-SCM-flags case.
	if got := dispatcherFailure(fmt.Errorf("wrap: %w", syscall.Errno(87))); got != outcomeNotSCMLaunched {
		t.Errorf("errno 87 should classify as not-scm-launched, got %v", got)
	}
	// 1062 ERROR_SERVICE_NOT_ACTIVE: the documented case.
	if got := dispatcherFailure(syscall.Errno(1062)); got != outcomeNotSCMLaunched {
		t.Errorf("errno 1062 should classify as not-scm-launched, got %v", got)
	}
	// Other codes stay generic.
	if got := dispatcherFailure(syscall.Errno(5)); got != outcomeGeneric {
		t.Errorf("errno 5 should classify as generic, got %v", got)
	}
	// The sentinel error itself must be recognisable via the wrapped code.
	wrapped := fmt.Errorf("%w (win32 code 87)", errServiceNotActive)
	if !errors.Is(wrapped, errServiceNotActive) {
		t.Error("wrapped errServiceNotActive must satisfy errors.Is")
	}
}

func TestParseFlagsDefaults(t *testing.T) {
	f, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags(nil): %v", err)
	}
	if f.masterURL != "http://127.0.0.1:8080" {
		t.Errorf("default masterURL = %q, want http://127.0.0.1:8080", f.masterURL)
	}
	if f.token != "" || f.stateDir != "" || f.hbInterval != 0 {
		t.Errorf("unexpected defaults: %+v", f)
	}
	if f.installService || f.uninstallService || f.runService {
		t.Errorf("service flags must default to false: %+v", f)
	}
}

func TestParseFlagsAllFlags(t *testing.T) {
	f, err := parseFlags([]string{
		"-master", "http://m:9090",
		"-token", "tok-123",
		"-state-dir", "/var/lib/bp-agent",
		"-heartbeat-interval", "30s",
		"-service",
	})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if f.masterURL != "http://m:9090" || f.token != "tok-123" ||
		f.stateDir != "/var/lib/bp-agent" || f.hbInterval != 30*time.Second {
		t.Errorf("unexpected flags: %+v", f)
	}
	if !f.runService || f.installService || f.uninstallService {
		t.Errorf("service flags wrong: %+v", f)
	}
}

func TestParseFlagsServiceModeMutuallyParsed(t *testing.T) {
	for _, args := range [][]string{
		{"-install-service"},
		{"-uninstall-service"},
	} {
		f, err := parseFlags(args)
		if err != nil {
			t.Fatalf("parseFlags(%v): %v", args, err)
		}
		if !f.installService && !f.uninstallService {
			t.Errorf("parseFlags(%v): expected a service flag to be set, got %+v", args, f)
		}
	}
}

func TestParseFlagsHelp(t *testing.T) {
	// ContinueOnError FlagSet returns flag.ErrHelp for -help; usage text is
	// printed by the flag package itself.
	if _, err := parseFlags([]string{"-help"}); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("-help should yield flag.ErrHelp, got %v", err)
	}
}

func TestParseFlagsInvalid(t *testing.T) {
	if _, err := parseFlags([]string{"-no-such-flag"}); err == nil {
		t.Fatal("unknown flag should produce an error")
	}
	if _, err := parseFlags([]string{"-heartbeat-interval", "not-a-duration"}); err == nil {
		t.Fatal("invalid duration should produce an error")
	}
}

func TestResolveStateDir(t *testing.T) {
	if got := resolveStateDir(""); got != getStateDirDefault() {
		t.Errorf("empty flag should fall back to default, got %q", got)
	}
	for _, explicit := range []string{"/var/lib/bp-agent", "./data/agent", "."} {
		if got := resolveStateDir(explicit); got != explicit {
			t.Errorf("explicit flag %q must be preserved, got %q", explicit, got)
		}
	}
}

func TestResolveVersion(t *testing.T) {
	// Save and restore the linker-injected version variable.
	saved := version
	defer func() { version = saved }()

	cases := []struct {
		name         string
		versionVar   string
		buildVersion string
		want         string
	}{
		{"real version wins", "1.2.3", "9.9.9", "1.2.3"},
		{"dev placeholder defers to buildinfo", "0.1.0-dev", "2.0.0", "2.0.0"},
		{"empty version uses buildinfo", "", "2.0.0", "2.0.0"},
		{"all empty falls back to placeholder", "", "", "0.1.0-dev"},
		{"only placeholder present", "0.1.0-dev", "", "0.1.0-dev"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			version = tc.versionVar
			if got := resolveVersion(tc.buildVersion); got != tc.want {
				t.Errorf("resolveVersion(%q) with version=%q = %q, want %q",
					tc.buildVersion, tc.versionVar, got, tc.want)
			}
		})
	}
}

func TestEffectiveVersionNeverEmpty(t *testing.T) {
	if got := effectiveVersion(); got == "" {
		t.Fatal("effectiveVersion must never be empty")
	}
}

func TestNewAgentConfig(t *testing.T) {
	logger := log.New(io.Discard, "[test] ", 0)
	f := cliFlags{
		masterURL:  "http://m:8080",
		token:      "tok",
		hbInterval: 45 * time.Second,
	}
	cfg := newAgentConfig(f, "3.1.4", "/state/dir", logger)
	if cfg.MasterURL != f.masterURL || cfg.EnrollToken != f.token ||
		cfg.StateDir != "/state/dir" || cfg.AgentVersion != "3.1.4" ||
		cfg.HeartbeatInterval != 45*time.Second || cfg.Logger != logger {
		t.Fatalf("newAgentConfig mapping wrong: %+v", cfg)
	}
}

func TestRunRejectsEmptyMasterURL(t *testing.T) {
	logger := log.New(io.Discard, "[test] ", 0)
	err := run(cliFlags{masterURL: ""}, logger)
	if err == nil {
		t.Fatal("run with empty master URL should fail")
	}
	if !strings.Contains(err.Error(), "init agent") {
		t.Errorf("expected wrapped init error, got: %v", err)
	}
}

func TestRunServiceBranchesUnsupported(t *testing.T) {
	logger := log.New(io.Discard, "[test] ", 0)
	if err := run(cliFlags{installService: true}, logger); err == nil {
		t.Error("install-service branch should return an error on non-Windows")
	}
	if err := run(cliFlags{uninstallService: true}, logger); err == nil {
		t.Error("uninstall-service branch should return an error on non-Windows")
	}
}

func TestSetupContextUsableAndCancellable(t *testing.T) {
	logger := log.New(io.Discard, "[test] ", 0)
	ctx, stop := setupContext(false, logger)
	defer stop()
	if ctx == nil || stop == nil {
		t.Fatal("setupContext must return a usable context and cancel func")
	}
	select {
	case <-ctx.Done():
		t.Fatal("fresh context must not be pre-cancelled")
	default:
	}
	stop()
	select {
	case <-ctx.Done():
	default:
		t.Fatal("stop() must cancel the context")
	}
}
