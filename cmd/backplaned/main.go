// Command backplaned runs the Backplane Master control plane server.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BP-Backplane/backplane/internal/master"
	"github.com/BP-Backplane/backplane/pkg/buildinfo"
	"github.com/BP-Backplane/backplane/web"
)

func main() {
	listenAddr := flag.String("listen", ":8080", "HTTP/WebSocket listen address")
	dataDir := flag.String("data-dir", "./data", "Directory for Master state persistence")
	hbInterval := flag.Duration("heartbeat-interval", 5*time.Second, "Requested agent heartbeat interval")
	hbTimeout := flag.Duration("heartbeat-timeout", 15*time.Second, "Timeout before marking silent nodes offline")
	initToken := flag.String("token", "", "Optional fixed initial enrollment token")
	reusable := flag.Bool("reusable-token", true, "Whether the initial bootstrap token can be reused across multiple nodes")
	agentBinDir := flag.String("agent-bin-dir", "", "Directory containing prebuilt bp-agent-{os}-{arch} binaries for /downloads and installers")
	flag.Parse()

	logger := log.New(os.Stdout, "[backplaned] ", log.LstdFlags)

	settingsStore, err := master.LoadOrInitSettings(*dataDir, *hbInterval, *hbTimeout)
	if err != nil {
		logger.Fatalf("init settings store: %v", err)
	}
	curSettings := settingsStore.Get()

	store, alertSt, auditSt, wsSt, activeDBDriver, err := master.OpenConfiguredStores(
		*dataDir,
		curSettings.Database,
		curSettings.Retention,
		logger,
	)
	if err != nil {
		logger.Fatalf("init store (db=%s): %v", curSettings.Database.Driver, err)
	}

	consoleAuth, initialPasswordPath, err := master.NewConsoleAuth(*dataDir, os.Getenv("BACKPLANE_ADMIN_PASSWORD"))
	if err != nil {
		logger.Fatalf("init console authentication: %v", err)
	}
	if initialPasswordPath != "" {
		logger.Printf("initial console administrator admin: password file %s", initialPasswordPath)
	}

	token, err := store.EnsureInitialToken(*initToken, *reusable)
	if err != nil {
		logger.Fatalf("init enrollment token: %v", err)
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
		ListenAddr:        *listenAddr,
		DataDir:           *dataDir,
		AgentBinDir:       *agentBinDir,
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
		MetricsToken:      os.Getenv("BACKPLANE_METRICS_TOKEN"),
		AlertSMTP: master.AlertSMTPConfig{
			Relay:    os.Getenv("BACKPLANE_SMTP_RELAY"),
			From:     os.Getenv("BACKPLANE_SMTP_FROM"),
			Username: os.Getenv("BACKPLANE_SMTP_USERNAME"),
			Password: os.Getenv("BACKPLANE_SMTP_PASSWORD"),
		},
	}, store, hub, logger, events)

	go hub.StartReaper(ctx, time.Duration(curSettings.Intervals.HeartbeatTimeoutSec)*time.Second)
	go srv.AIMonitor().Start(ctx)
	srv.StartAlertEvaluator(time.Duration(curSettings.Intervals.AlertEvalIntervalSec) * time.Second)

	httpSrv := &http.Server{
		Addr:              *listenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		logger.Println("shutting down master...")
		hub.CloseAll()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()

	logger.Printf("listening on %s (version=%s data_dir=%s db=%s)", *listenAddr, buildinfo.Version, *dataDir, activeDBDriver)
	logger.Printf("enrollment token (reusable=%v): %s", *reusable, token)

	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		_ = srv.Close() // 先停评估器（含 alertStore 落盘）再关主 store
		_ = store.Close()
		logger.Fatalf("http server failed: %v", err)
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
}
