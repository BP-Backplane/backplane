//go:build linux || darwin

package main

import (
	"log"
	"os"
	"syscall"
)

func execUpdatedSelf(logger *log.Logger) {
	exe, err := locateExecutable()
	if err != nil {
		logger.Fatalf("restart locate executable failed: %v", err)
	}
	logger.Printf("re-executing master binary: %s", exe)
	if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil {
		logger.Fatalf("master syscall.Exec failed: %v", err)
	}
}
