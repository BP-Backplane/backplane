// Command backplaned runs the Backplane Master control plane server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/master"
	"git.itouc.cn/Backplane/backplane/pkg/buildinfo"
	"git.itouc.cn/Backplane/backplane/web"
)

const (
	logPrefix         = "[backplaned] "
	httpReadHeaderSec = 10
	httpShutdownSec   = 5
)

// masterFlags holds all CLI configuration for backplaned.
type masterFlags struct {
	listenAddr        string
	dataDir           string
	heartbeatInterval time.Duration
	heartbeatTimeout  time.Duration
	initToken         string
	reusableToken     bool
	agentBinDir       string
}

// parseFlags parses command-line arguments. It uses an isolated FlagSet with
// ContinueOnError so unit tests can drive it without touching os.Args or
// exiting the process.
func parseFlags(args []string) (masterFlags, error) {
	var f masterFlags
	fs := flag.NewFlagSet("backplaned", flag.ContinueOnError)
	fs.StringVar(&f.listenAddr, "listen", ":8080", "HTTP/WebSocket listen address")
	fs.StringVar(&f.dataDir, "data-dir", "./data", "Directory for Master state persistence")
	fs.DurationVar(&f.heartbeatInterval, "heartbeat-interval", 5*time.Second, "Requested agent heartbeat interval")
	fs.DurationVar(&f.heartbeatTimeout, "heartbeat-timeout", 15*time.Second, "Timeout before marking silent nodes offline")
	fs.StringVar(&f.initToken, "token", "", "Optional fixed initial enrollment token")
	fs.BoolVar(&f.reusableToken, "reusable-token", true, "Whether the initial bootstrap token can be reused across multiple nodes")
	fs.StringVar(&f.agentBinDir, "agent-bin-dir", "", "Directory containing prebuilt bp-agent-{os}-{arch} binaries for /downloads and installers")
	if err := fs.Parse(args); err != nil {
		return masterFlags{}, err
	}
	return f, nil
}

// alertSMTPConfigFromEnv reads the SMTP alert relay configuration from the
// environment. getenv is injectable for tests; pass os.Getenv in production.
func alertSMTPConfigFromEnv(getenv func(string) string) master.AlertSMTPConfig {
	return master.AlertSMTPConfig{
		Relay:    getenv("BACKPLANE_SMTP_RELAY"),
		From:     getenv("BACKPLANE_SMTP_FROM"),
		Username: getenv("BACKPLANE_SMTP_USERNAME"),
		Password: getenv("BACKPLANE_SMTP_PASSWORD"),
	}
}

// isServerClosedErr reports whether err is the http.Server graceful-shutdown
// sentinel, which must not be treated as a failure.
func isServerClosedErr(err error) bool {
	return errors.Is(err, http.ErrServerClosed)
}

// locateExecutable returns the path of the running binary, resolving
// symlinks on a best-effort basis. Shared by the restart paths so the
// resolution logic is unit-testable on every platform.
func locateExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil && resolved != "" {
		return resolved, nil
	}
	return exe, nil
}

func main() {
	logger := log.New(os.Stdout, logPrefix, log.LstdFlags)
	f, err := parseFlags(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			// flag package already printed usage; -help exits 0.
			return
		}
		// flag package already printed the error and usage; mirror
		// flag.ExitOnError's exit code.
		os.Exit(2)
	}
	if err := run(f, os.Getenv, logger); err != nil {
		logger.Fatal(err)
	}
}

// run initializes stores, starts the HTTP server and blocks until graceful
// shutdown completes. Every fatal condition that the original main() reported
// via log.Fatalf is returned as an error instead, so it can be unit tested.
func run(f masterFlags, getenv func(string) string, logger *log.Logger) error {
	settingsStore, err := master.LoadOrInitSettings(f.dataDir, f.heartbeatInterval, f.heartbeatTimeout)
	if err != nil {
		return fmt.Errorf("init settings store: %w", err)
	}
	curSettings := settingsStore.Get()

	store, alertSt, auditSt, wsSt, activeDBDriver, err := master.OpenConfiguredStores(
		f.dataDir,
		curSettings.Database,
		curSettings.Retention,
		logger,
	)
	if err != nil {
		return fmt.Errorf("init store (db=%s): %w", curSettings.Database.Driver, err)
	}

	consoleAuth, initialPasswordPath, err := master.NewConsoleAuth(f.dataDir, getenv("BACKPLANE_ADMIN_PASSWORD"))
	if err != nil {
		return fmt.Errorf("init console authentication: %w", err)
	}
	if initialPasswordPath != "" {
		logger.Printf("initial console administrator admin: password file %s", initialPasswordPath)
	}

	token, err := store.EnsureInitialToken(f.initToken, f.reusableToken)
	if err != nil {
		return fmt.Errorf("init enrollment token: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var restartRequested atomic.Bool
	triggerRestart := func() {
		restartRequested.Store(true)
		stop()
	}

	events := master.NewEventBroadcaster()
	hub := master.NewHub(store, logger, events)
	srv := master.NewServer(master.Config{
		ListenAddr:        f.listenAddr,
		DataDir:           f.dataDir,
		AgentBinDir:       f.agentBinDir,
		HeartbeatInterval: time.Duration(curSettings.Intervals.HeartbeatIntervalSec) * time.Second,
		HeartbeatTimeout:  time.Duration(curSettings.Intervals.HeartbeatTimeoutSec) * time.Second,
		WebFS:             web.DistFS(),
		SettingsStore:     settingsStore,
		ActiveDBDriver:    activeDBDriver,
		RestartFn:         triggerRestart,
		StartTimeUnix:     time.Now().Unix(),
		AlertStore:        alertSt,
		AuditStore:        auditSt,
		WebServicesStore:  wsSt,
		ConsoleAuth:       consoleAuth,
		MetricsToken:      getenv("BACKPLANE_METRICS_TOKEN"),
		AlertSMTP:         alertSMTPConfigFromEnv(getenv),
	}, store, hub, logger, events)

	go hub.StartReaper(ctx, time.Duration(curSettings.Intervals.HeartbeatTimeoutSec)*time.Second)
	go srv.AIMonitor().Start(ctx)
	srv.StartAlertEvaluator(time.Duration(curSettings.Intervals.AlertEvalIntervalSec) * time.Second)

	httpSrv := &http.Server{
		Addr:              f.listenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: httpReadHeaderSec * time.Second,
	}

	go func() {
		<-ctx.Done()
		logger.Println("shutting down master...")
		hub.CloseAll()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), httpShutdownSec*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()

	logger.Printf("listening on %s (version=%s data_dir=%s db=%s)", f.listenAddr, buildinfo.Version, f.dataDir, activeDBDriver)
	logger.Printf("enrollment token (reusable=%v): %s", f.reusableToken, token)

	if err := httpSrv.ListenAndServe(); err != nil && !isServerClosedErr(err) {
		_ = srv.Close() // 先停评估器（含 alertStore 落盘）再关主 store
		_ = store.Close()
		return fmt.Errorf("http server failed: %w", err)
	}
	// 优雅退出顺序：httpSrv.Shutdown 完成 → 停告警评估器并落盘 → 关闭主 store。
	if err := srv.Close(); err != nil {
		logger.Printf("close alert subsystem on shutdown error: %v", err)
	}
	if err := store.Close(); err != nil {
		logger.Printf("flush store on shutdown error: %v", err)
	}
	if restartRequested.Load() {
		execUpdatedSelf(logger)
	}
	return nil
}
