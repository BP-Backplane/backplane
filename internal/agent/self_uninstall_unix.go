//go:build linux || darwin

package agent

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func stageAndScheduleAgentUninstall(keepData bool, client *Client) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("定位当前 Agent 可执行文件失败: %w", err)
	}
	if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil && resolved != "" {
		exe = resolved
	}
	stateDir := strings.TrimSpace(client.cfg.StateDir)
	keepFlag := "1"
	if !keepData {
		keepFlag = "0"
	}

	scriptFile, err := os.CreateTemp("", "bp-agent-uninstall-*.sh")
	if err != nil {
		return fmt.Errorf("创建卸载清理脚本失败: %w", err)
	}
	scriptPath := scriptFile.Name()

	const scriptBody = `#!/bin/sh
sleep 0.5
SELF_PID="$1"
BIN_PATH="$2"
STATE_DIR="$3"
KEEP_DATA="$4"
SCRIPT_PATH="$5"

if [ -f /Library/LaunchDaemons/cn.itouc.backplane.bp-agent.plist ]; then
  rm -f /Library/LaunchDaemons/cn.itouc.backplane.bp-agent.plist 2>/dev/null || true
fi
if command -v systemctl >/dev/null 2>&1; then
  systemctl disable bp-agent.service >/dev/null 2>&1 || true
fi
if command -v rc-update >/dev/null 2>&1; then
  rc-update del bp-agent default >/dev/null 2>&1 || true
fi

rm -f /etc/systemd/system/bp-agent.service /etc/systemd/system/bp-agent.service.d/*.conf 2>/dev/null || true
rmdir /etc/systemd/system/bp-agent.service.d 2>/dev/null || true
rm -f /etc/init.d/bp-agent /etc/backplane/agent.conf 2>/dev/null || true
rmdir /etc/backplane 2>/dev/null || true

if [ -n "$BIN_PATH" ] && [ -e "$BIN_PATH" ]; then
  rm -f "$BIN_PATH" 2>/dev/null || true
fi

if [ -n "$STATE_DIR" ]; then
  if [ "$KEEP_DATA" = "0" ]; then
    rm -rf "$STATE_DIR" 2>/dev/null || true
  else
    rm -f "$STATE_DIR/credentials.json" 2>/dev/null || true
  fi
fi

rm -f "$SCRIPT_PATH" 2>/dev/null || true

if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  systemctl stop bp-agent.service >/dev/null 2>&1 || true
  systemctl daemon-reload >/dev/null 2>&1 || true
elif command -v rc-service >/dev/null 2>&1; then
  rc-service bp-agent stop >/dev/null 2>&1 || true
elif command -v service >/dev/null 2>&1 && [ -f /etc/init.d/bp-agent ]; then
  service bp-agent stop >/dev/null 2>&1 || true
fi
if command -v launchctl >/dev/null 2>&1; then
  launchctl bootout system/cn.itouc.backplane.bp-agent >/dev/null 2>&1 || true
fi
if [ -n "$SELF_PID" ]; then
  kill -TERM "$SELF_PID" 2>/dev/null || true
fi
`
	if _, err := scriptFile.WriteString(scriptBody); err != nil {
		_ = scriptFile.Close()
		_ = os.Remove(scriptPath)
		return fmt.Errorf("写入卸载清理脚本失败: %w", err)
	}
	if err := scriptFile.Chmod(0o700); err != nil {
		_ = scriptFile.Close()
		_ = os.Remove(scriptPath)
		return fmt.Errorf("设置卸载脚本权限失败: %w", err)
	}
	_ = scriptFile.Close()

	pidStr := strconv.Itoa(os.Getpid())
	args := []string{scriptPath, pidStr, exe, stateDir, keepFlag, scriptPath}

	launched := false
	if _, err := exec.LookPath("systemd-run"); err == nil {
		if _, stErr := os.Stat("/run/systemd/system"); stErr == nil {
			unitName := fmt.Sprintf("bp-agent-uninstall-%d", os.Getpid())
			sdArgs := append([]string{"--quiet", "--no-block", "--unit=" + unitName, "/bin/sh"}, args...)
			sdCmd := exec.Command("systemd-run", sdArgs...)
			if err := sdCmd.Run(); err == nil {
				launched = true
			}
		}
	}

	if !launched {
		cmd := exec.Command("/bin/sh", args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0); err == nil {
			cmd.Stdin = devNull
			cmd.Stdout = devNull
			cmd.Stderr = devNull
			defer func() { _ = devNull.Close() }()
		}
		if err := cmd.Start(); err != nil {
			_ = os.Remove(scriptPath)
			return fmt.Errorf("启动卸载清理进程失败: %w", err)
		}
		if cmd.Process != nil {
			_ = cmd.Process.Release()
		}
	}

	// Allow the CommandResponse to flush back to Master before shutting down cleanly.
	go func() {
		time.Sleep(600 * time.Millisecond)
		client.requestSelfRestart(false)
	}()
	return nil
}
