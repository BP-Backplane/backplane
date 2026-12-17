//go:build linux || darwin

package agent

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func copyFileAtomicUnix(src, dst string, mode os.FileMode) error {
	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".bp-agent-swap-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	in, err := os.Open(src)
	if err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := io.Copy(tmp, in); err != nil {
		_ = in.Close()
		_ = tmp.Close()
		return err
	}
	_ = in.Close()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func stageAndScheduleAgentUpdate(downloadedTmp string, client *Client) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("定位当前 Agent 可执行文件失败: %w", err)
	}
	if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil && resolved != "" {
		exe = resolved
	}
	if err := copyFileAtomicUnix(downloadedTmp, exe, 0o755); err != nil {
		_ = os.Remove(downloadedTmp)
		return fmt.Errorf("替换可执行文件失败 (%s): %w", exe, err)
	}
	_ = os.Remove(downloadedTmp)

	// Allow CommandResponse to flush back to Master before canceling Run() and re-execing.
	go func() {
		time.Sleep(350 * time.Millisecond)
		client.requestSelfRestart(true)
	}()
	return nil
}

func reexecSelf(logger *log.Logger) {
	exe, err := os.Executable()
	if err != nil {
		if logger != nil {
			logger.Printf("reexec locate executable failed: %v", err)
		}
		return
	}
	if logger != nil {
		logger.Printf("re-executing updated agent binary: %s", exe)
	}
	if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil && logger != nil {
		logger.Printf("syscall.Exec failed: %v", err)
	}
}
