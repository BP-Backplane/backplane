//go:build windows

package agent

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

func stageAndScheduleAgentUninstall(keepData bool, client *Client) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("定位当前 Agent 可执行文件失败: %w", err)
	}
	stateDir := strings.TrimSpace(client.cfg.StateDir)
	pid := os.Getpid()

	scriptFile, err := os.CreateTemp("", "bp-agent-uninstall-*.ps1")
	if err != nil {
		return fmt.Errorf("创建 Windows 卸载脚本失败: %w", err)
	}
	scriptPath := scriptFile.Name()

	script := fmt.Sprintf(`
$ErrorActionPreference = 'SilentlyContinue'
$exePath = %s
$stateDir = %s
$keepData = %s
$oldPid = %d
Start-Sleep -Milliseconds 600
$svc = Get-Service -Name 'bp-agent' -ErrorAction SilentlyContinue
if ($svc -and $svc.Status -ne 'Stopped') {
  Stop-Service -Name 'bp-agent' -Force -ErrorAction SilentlyContinue
}
$deadline = (Get-Date).AddSeconds(8)
while ((Get-Date) -lt $deadline) {
  $p = Get-Process -Id $oldPid -ErrorAction SilentlyContinue
  if (-not $p) { break }
  Start-Sleep -Milliseconds 300
}
if (Get-Process -Id $oldPid -ErrorAction SilentlyContinue) {
  Stop-Process -Id $oldPid -Force -ErrorAction SilentlyContinue
  Start-Sleep -Milliseconds 400
}
if ($svc) {
  & sc.exe delete 'bp-agent' 2>$null | Out-Null
  Start-Sleep -Milliseconds 300
}
if (-not [string]::IsNullOrWhiteSpace($exePath) -and (Test-Path -LiteralPath $exePath)) {
  Remove-Item -Force -LiteralPath $exePath -ErrorAction SilentlyContinue
}
if (-not [string]::IsNullOrWhiteSpace($stateDir) -and (Test-Path -LiteralPath $stateDir)) {
  if (-not $keepData) {
    Remove-Item -Recurse -Force -LiteralPath $stateDir -ErrorAction SilentlyContinue
  } else {
    $credFile = Join-Path $stateDir 'credentials.json'
    if (Test-Path -LiteralPath $credFile) {
      Remove-Item -Force -LiteralPath $credFile -ErrorAction SilentlyContinue
    }
  }
}
Remove-Item -Force -LiteralPath $MyInvocation.MyCommand.Path -ErrorAction SilentlyContinue
`,
		psSingleQuote(exe),
		psSingleQuote(stateDir),
		boolToPS(keepData),
		pid,
	)

	if _, err := scriptFile.WriteString(script); err != nil {
		_ = scriptFile.Close()
		_ = os.Remove(scriptPath)
		return fmt.Errorf("写入 Windows 卸载脚本失败: %w", err)
	}
	_ = scriptFile.Close()

	go func() {
		time.Sleep(350 * time.Millisecond)
		cmd := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-WindowStyle", "Hidden", "-File", scriptPath)
		if err := cmd.Start(); err != nil {
			client.logger.Printf("launch windows self-uninstall helper failed: %v", err)
			return
		}
		if cmd.Process != nil {
			_ = cmd.Process.Release()
		}
		client.requestSelfRestart(false)
	}()
	return nil
}
