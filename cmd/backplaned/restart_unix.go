//go:build linux || darwin

package main

import (
	"log"
	"os"
	"path/filepath"
	"syscall"
)

func execUpdatedSelf(logger *log.Logger) {
	exe, err := os.Executable()
	if err != nil {
		logger.Fatalf("restart locate executable failed: %v", err)
	}
	if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil && resolved != "" {
		exe = resolved
	}
	logger.Printf("re-executing master binary: %s", exe)
	if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil {
		logger.Fatalf("master syscall.Exec failed: %v", err)
	}
}
