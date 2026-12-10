// Command bp-agent runs the Backplane node probe agent.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"

	"github.com/BP-Backplane/backplane/internal/agent"
	"github.com/BP-Backplane/backplane/pkg/buildinfo"
)

var version = buildinfo.Version

func effectiveVersion() string {
	if version != "" && version != "0.1.0-dev" {
		return version
	}
	if buildinfo.Version != "" {
		return buildinfo.Version
	}
	return "0.1.0-dev"
}

func main() {
	masterURL := flag.String("master", "http://127.0.0.1:8080", "Master control plane URL")
	token := flag.String("token", "", "Enrollment token for initial registration")
	stateDirFlag := flag.String("state-dir", "", "Directory to persist node credentials (default is platform specific)")
	hbInterval := flag.Duration("heartbeat-interval", 0, "Override heartbeat interval (0 uses Master default)")
	installService := flag.Bool("install-service", false, "Install bp-agent as a Windows service and exit")
	uninstallService := flag.Bool("uninstall-service", false, "Remove the bp-agent Windows service and exit")
	runService := flag.Bool("service", false, "Run attached to the Windows SCM control dispatcher (used by the service)")
	flag.Parse()

	logger := log.New(os.Stdout, "[bp-agent] ", log.LstdFlags)

	if *installService {
		if err := installServiceWindows(installOptions{
			masterURL:  *masterURL,
			token:      *token,
			stateDir:   *stateDirFlag,
			hbInterval: *hbInterval,
		}, logger); err != nil {
			logger.Fatalf("install-service: %v", err)
		}
		return
	}
	if *uninstallService {
		if err := uninstallServiceWindows(logger); err != nil {
			logger.Fatalf("uninstall-service: %v", err)
		}
		return
	}

	stateDir := *stateDirFlag
	if stateDir == "" {
		stateDir = getStateDirDefault()
	}

	client, err := agent.NewClient(agent.Config{
		MasterURL:         *masterURL,
		EnrollToken:       *token,
		StateDir:          stateDir,
		AgentVersion:      effectiveVersion(),
		HeartbeatInterval: *hbInterval,
		Logger:            logger,
	})
	if err != nil {
		logger.Fatalf("init agent: %v", err)
	}

	// Foreground mode (no -service, or Windows fallback) observes SIGINT/SIGTERM;
	// on Windows with -service attached, setupContext routes through the SCM
	// control dispatcher instead (see service_windows.go).
	ctx, stop := setupContext(*runService, logger)
	defer stop()

	if err := client.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		logger.Fatalf("agent exited with error: %v", err)
	}
	logger.Println("agent stopped cleanly")
}
