// Command bp-agent runs the Backplane node probe agent.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/agent"
	"git.itouc.cn/Backplane/backplane/pkg/buildinfo"
)

var version = buildinfo.Version

// resolveVersion picks the agent version to report to the Master. It is the
// pure decision behind effectiveVersion so it can be unit tested on any
// platform (buildVersion is injected instead of reading buildinfo directly).
func resolveVersion(buildVersion string) string {
	if version != "" && version != "0.1.0-dev" {
		return version
	}
	if buildVersion != "" {
		return buildVersion
	}
	return "0.1.0-dev"
}

func effectiveVersion() string {
	return resolveVersion(buildinfo.Version)
}

// cliFlags holds all parsed command-line flags. Extracted from flag.Parse so
// the parsing logic is unit testable without touching os.Args.
type cliFlags struct {
	masterURL        string
	token            string
	stateDir         string
	hbInterval       time.Duration
	installService   bool
	uninstallService bool
	runService       bool
}

// parseFlags parses args (without the program name) using the default flag
// values. It is a thin wrapper over flag.NewFlagSet so unit tests can assert
// defaults and flag handling without process-level side effects.
func parseFlags(args []string) (cliFlags, error) {
	var f cliFlags
	fs := flag.NewFlagSet("bp-agent", flag.ContinueOnError)
	fs.StringVar(&f.masterURL, "master", "http://127.0.0.1:8080", "Master control plane URL")
	fs.StringVar(&f.token, "token", "", "Enrollment token for initial registration")
	fs.StringVar(&f.stateDir, "state-dir", "", "Directory to persist node credentials (default is platform specific)")
	fs.DurationVar(&f.hbInterval, "heartbeat-interval", 0, "Override heartbeat interval (0 uses Master default)")
	fs.BoolVar(&f.installService, "install-service", false, "Install bp-agent as a Windows service and exit")
	fs.BoolVar(&f.uninstallService, "uninstall-service", false, "Remove the bp-agent Windows service and exit")
	fs.BoolVar(&f.runService, "service", false, "Run attached to the Windows SCM control dispatcher (used by the service)")
	if err := fs.Parse(args); err != nil {
		return cliFlags{}, err
	}
	return f, nil
}

// resolveStateDir maps the -state-dir flag to the directory the agent uses.
// An empty flag falls back to the platform-specific default.
func resolveStateDir(flagValue string) string {
	if flagValue == "" {
		return getStateDirDefault()
	}
	return flagValue
}

// newAgentConfig assembles the internal/agent Config from parsed flags.
func newAgentConfig(f cliFlags, agentVersion, stateDir string, logger *log.Logger) agent.Config {
	return agent.Config{
		MasterURL:         f.masterURL,
		EnrollToken:       f.token,
		StateDir:          stateDir,
		AgentVersion:      agentVersion,
		HeartbeatInterval: f.hbInterval,
		Logger:            logger,
	}
}

// run executes the agent according to the parsed flags. It returns an error
// instead of calling log.Fatalf so it can be unit tested; main() turns errors
// into fatal exits.
func run(f cliFlags, logger *log.Logger) error {
	if f.installService {
		return installServiceWindows(installOptions{
			masterURL:  f.masterURL,
			token:      f.token,
			stateDir:   f.stateDir,
			hbInterval: f.hbInterval,
		}, logger)
	}
	if f.uninstallService {
		return uninstallServiceWindows(logger)
	}

	client, err := agent.NewClient(newAgentConfig(f, effectiveVersion(), resolveStateDir(f.stateDir), logger))
	if err != nil {
		return fmt.Errorf("init agent: %w", err)
	}

	// Foreground mode (no -service, or Windows fallback) observes SIGINT/SIGTERM;
	// on Windows with -service attached, setupContext routes through the SCM
	// control dispatcher instead (see service_windows.go).
	ctx, stop := setupContext(f.runService, logger)
	defer stop()

	if err := client.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("agent exited with error: %w", err)
	}
	return nil
}

func main() {
	logger := log.New(os.Stdout, "[bp-agent] ", log.LstdFlags)

	flags, err := parseFlags(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(2)
		}
		logger.Fatalf("parse flags: %v", err)
	}

	if err := run(flags, logger); err != nil {
		logger.Fatal(err)
	}
	logger.Println("agent stopped cleanly")
}
