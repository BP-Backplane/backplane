//go:build !linux && !darwin

package main

import (
	"log"
	"os"
	"os/exec"
)

func execUpdatedSelf(logger *log.Logger) {
	exe, err := locateExecutable()
	if err != nil {
		logger.Fatalf("restart locate executable failed: %v", err)
	}
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		logger.Fatalf("spawn restarted master failed: %v", err)
	}
	logger.Printf("spawned replacement master process pid=%d", cmd.Process.Pid)
}
