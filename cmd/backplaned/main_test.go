package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/master"
)

func TestParseFlagsDefaults(t *testing.T) {
	f, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags(nil): %v", err)
	}
	if f.listenAddr != ":8080" {
		t.Errorf("default listenAddr = %q, want :8080", f.listenAddr)
	}
	if f.dataDir != "./data" {
		t.Errorf("default dataDir = %q, want ./data", f.dataDir)
	}
	if f.heartbeatInterval != 5*time.Second {
		t.Errorf("default heartbeatInterval = %v, want 5s", f.heartbeatInterval)
	}
	if f.heartbeatTimeout != 15*time.Second {
		t.Errorf("default heartbeatTimeout = %v, want 15s", f.heartbeatTimeout)
	}
	if f.initToken != "" || f.agentBinDir != "" {
		t.Errorf("string flags must default to empty: %+v", f)
	}
	if !f.reusableToken {
		t.Error("reusable-token must default to true")
	}
}

func TestParseFlagsAllFlags(t *testing.T) {
	f, err := parseFlags([]string{
		"-listen", "127.0.0.1:9999",
		"-data-dir", "/var/lib/backplane",
		"-heartbeat-interval", "10s",
		"-heartbeat-timeout", "30s",
		"-token", "tok-123",
		"-reusable-token=false",
		"-agent-bin-dir", "/opt/bp-agents",
	})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if f.listenAddr != "127.0.0.1:9999" || f.dataDir != "/var/lib/backplane" ||
		f.heartbeatInterval != 10*time.Second || f.heartbeatTimeout != 30*time.Second ||
		f.initToken != "tok-123" || f.agentBinDir != "/opt/bp-agents" {
		t.Errorf("unexpected flags: %+v", f)
	}
	if f.reusableToken {
		t.Error("-reusable-token=false must set reusableToken to false")
	}
}

func TestParseFlagsHelp(t *testing.T) {
	// ContinueOnError FlagSet returns flag.ErrHelp for -help; the flag
	// package prints the usage text itself.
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
	if _, err := parseFlags([]string{"-listen"}); err == nil {
		t.Fatal("flag missing value should produce an error")
	}
}

func TestAlertSMTPConfigFromEnv(t *testing.T) {
	env := map[string]string{
		"BACKPLANE_SMTP_RELAY":    "smtp.example.com:587",
		"BACKPLANE_SMTP_FROM":     "alerts@example.com",
		"BACKPLANE_SMTP_USERNAME": "user",
		"BACKPLANE_SMTP_PASSWORD": "secret",
	}
	getenv := func(k string) string { return env[k] }
	cfg := alertSMTPConfigFromEnv(getenv)
	if cfg.Relay != "smtp.example.com:587" || cfg.From != "alerts@example.com" ||
		cfg.Username != "user" || cfg.Password != "secret" {
		t.Fatalf("alertSMTPConfigFromEnv mapping wrong: %+v", cfg)
	}

	// Missing variables must yield the zero value, never an error.
	empty := alertSMTPConfigFromEnv(func(string) string { return "" })
	if empty != (master.AlertSMTPConfig{}) {
		t.Fatalf("empty env should produce zero config: %+v", empty)
	}
}

func TestIsServerClosedErr(t *testing.T) {
	if !isServerClosedErr(http.ErrServerClosed) {
		t.Error("http.ErrServerClosed must be recognised")
	}
	if !isServerClosedErr(fmt.Errorf("wrap: %w", http.ErrServerClosed)) {
		t.Error("wrapped http.ErrServerClosed must be recognised")
	}
	if isServerClosedErr(nil) || isServerClosedErr(errors.New("boom")) {
		t.Error("other errors must not be classified as server-closed")
	}
}

func TestLocateExecutable(t *testing.T) {
	// Under `go test` the executable is the compiled test binary; the
	// restart helpers rely on this resolving to an existing file.
	exe, err := locateExecutable()
	if err != nil {
		t.Fatalf("locateExecutable: %v", err)
	}
	if exe == "" {
		t.Fatal("locateExecutable must not return an empty path")
	}
	if st, err := os.Stat(exe); err != nil || st.IsDir() {
		t.Errorf("located executable %q should be an existing file (err=%v)", exe, err)
	}
	// Comparison with os.Executable only matters when the raw path is not
	// a symlink; either way both must point at the same file.
	raw, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	rawInfo, err1 := os.Stat(raw)
	exeInfo, err2 := os.Stat(exe)
	if err1 == nil && err2 == nil && (rawInfo.Mode().String() != exeInfo.Mode().String() || rawInfo.Size() != exeInfo.Size()) {
		t.Errorf("locateExecutable %q and os.Executable %q disagree", exe, raw)
	}
}

// freeAddr reserves an ephemeral port on loopback, releases it and returns
// the host:port for tests that need a concrete listen address.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("release port: %v", err)
	}
	return addr
}

// TestRunRejectsUnusableDataDir covers the settings-store init failure branch:
// a data dir path that exists as a regular file cannot host the state store.
func TestRunRejectsUnusableDataDir(t *testing.T) {
	logger := log.New(io.Discard, logPrefix, 0)
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := run(masterFlags{
		listenAddr:        "127.0.0.1:0",
		dataDir:           filepath.Join(blocker, "sub"),
		heartbeatInterval: 5 * time.Second,
		heartbeatTimeout:  15 * time.Second,
	}, func(string) string { return "" }, logger)
	if err == nil {
		t.Fatal("run with unusable data dir should fail")
	}
	if !strings.Contains(err.Error(), "init settings store") {
		t.Errorf("expected wrapped init settings error, got: %v", err)
	}
}

// TestRunHTTPServerFailure covers the ListenAndServe error branch: with the
// address already occupied, run must clean up and report the failure.
func TestRunHTTPServerFailure(t *testing.T) {
	logger := log.New(io.Discard, logPrefix, 0)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()

	err = run(masterFlags{
		listenAddr:        busy.Addr().String(),
		dataDir:           t.TempDir(),
		heartbeatInterval: 5 * time.Second,
		heartbeatTimeout:  15 * time.Second,
	}, func(string) string { return "" }, logger)
	if err == nil {
		t.Fatal("run on occupied address should fail")
	}
	if !strings.Contains(err.Error(), "http server failed") {
		t.Errorf("expected wrapped http server error, got: %v", err)
	}
}

// TestRunStartupAndGracefulShutdown exercises the full happy path: stores are
// initialised, the HTTP server starts serving, and a SIGTERM (delivered to
// this test process, captured by run's NotifyContext) triggers the graceful
// shutdown sequence which must complete with a nil error.
func TestRunStartupAndGracefulShutdown(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping runtime integration test in short mode")
	}
	logger := log.New(io.Discard, logPrefix, 0)
	addr := freeAddr(t)

	done := make(chan error, 1)
	go func() {
		done <- run(masterFlags{
			listenAddr:        addr,
			dataDir:           t.TempDir(),
			heartbeatInterval: 5 * time.Second,
			heartbeatTimeout:  15 * time.Second,
			initToken:         "test-token",
		}, func(string) string { return "" }, logger)
	}()

	// Poll until the server accepts connections.
	deadline := time.Now().Add(15 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			ready = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("master did not start listening on %s", addr)
	}

	// Verify the HTTP handler actually serves over the socket.
	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	_ = resp.Body.Close()

	// Interrupt the run like Ctrl-C / systemctl stop would.
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("signal self: %v", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run should exit cleanly on SIGTERM, got: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("run did not shut down within 15s after SIGTERM")
	}
}

// TestRunGeneratesAdminPasswordFile verifies the first-boot console auth path:
// with no BACKPLANE_ADMIN_PASSWORD, run must persist an initial admin password
// file inside the data dir.
func TestRunGeneratesAdminPasswordFile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping runtime integration test in short mode")
	}
	logger := log.New(io.Discard, logPrefix, 0)
	dataDir := t.TempDir()

	// Occupy the port so run fails fast after console auth initialisation;
	// the admin password file must already exist by then.
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()

	err = run(masterFlags{
		listenAddr:        busy.Addr().String(),
		dataDir:           dataDir,
		heartbeatInterval: 5 * time.Second,
		heartbeatTimeout:  15 * time.Second,
	}, func(string) string { return "" }, logger)
	if err == nil || !strings.Contains(err.Error(), "http server failed") {
		t.Fatalf("expected http server failure, got: %v", err)
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if strings.Contains(e.Name(), "admin") || strings.Contains(strings.ToLower(e.Name()), "password") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected an admin password file in %s, entries: %v", dataDir, names(entries))
	}
}

func names(entries []os.DirEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// TestBinaryHelpAndFlagErrors builds the binary once and checks that all
// flags are registered, -help exits 0 and an unknown flag exits non-zero.
func TestBinaryHelpAndFlagErrors(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping binary build test in short mode")
	}
	bin := filepath.Join(t.TempDir(), "backplaned-test")
	if out, err := exec.Command("go", "build", "-o", bin, "./").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	helpOut, helpErr := exec.Command(bin, "-help").CombinedOutput()
	if code := exitCodeOf(helpErr); code != 0 {
		t.Errorf("-help exit code = %d, want 0\noutput:\n%s", code, helpOut)
	}
	for _, want := range []string{"-listen", "-data-dir", "-heartbeat-interval",
		"-heartbeat-timeout", "-token", "-reusable-token", "-agent-bin-dir"} {
		if !strings.Contains(string(helpOut), want) {
			t.Errorf("help output missing flag %s:\n%s", want, helpOut)
		}
	}

	badOut, badErr := exec.Command(bin, "-no-such-flag").CombinedOutput()
	if badErr == nil {
		t.Errorf("unknown flag should exit non-zero, output:\n%s", badOut)
	} else if code := exitCodeOf(badErr); code != 2 {
		t.Errorf("unknown flag exit code = %d, want 2\noutput:\n%s", code, badOut)
	}
}

func exitCodeOf(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return 0
}
