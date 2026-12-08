//go:build !windows

package main

import (
	"context"
	"errors"
	"log"
	"os/signal"
	"syscall"
	"time"
)

// errNoServiceSupport is returned by install/uninstall on platforms without
// SCM service support.
var errNoServiceSupport = errors.New("bp-agent service install/uninstall is only supported on Windows")

// installOptions mirrors the Windows installOptions struct so main.go compiles
// unchanged on platforms without service support.
type installOptions struct {
	masterURL  string
	token      string
	stateDir   string
	hbInterval time.Duration
}

// getStateDirDefault returns the default credential persistence directory.
// On non-Windows platforms this stays ./data/agent for backwards compatibility.
func getStateDirDefault() string { return "./data/agent" }

// setupContext builds the agent runtime context. runService is always false on
// this platform: -service only has meaning under the Windows SCM, so a plain
// SIGINT/SIGTERM context is returned regardless of the flag value.
func setupContext(runService bool, logger *log.Logger) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	return ctx, stop
}

// installServiceWindows reports that service installation is unsupported here.
func installServiceWindows(opts installOptions, logger *log.Logger) error {
	return errNoServiceSupport
}

// uninstallServiceWindows reports that service removal is unsupported here.
func uninstallServiceWindows(logger *log.Logger) error {
	return errNoServiceSupport
}
