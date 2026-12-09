//go:build windows

package agent

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"
)

func psSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func stageAndScheduleAgentUpdate(downloadedTmp string, client *Client) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("定位当前 Agent 可执行文件失败: %w", err)
	}

	stagedExe := downloadedTmp
	if !strings.HasSuffix(strings.ToLower(stagedExe), ".exe") {
		exeTmp := downloadedTmp + ".exe"
		if rErr := os.Rename(downloadedTmp, exeTmp); rErr == nil {
			stagedExe = exeTmp
		}
	}

	pid := os.Getpid()
	hasServiceFlag := false
	var filteredArgs []string
	for _, a := range os.Args[1:] {
		if a == "-service" {
			hasServiceFlag = true
		}
		filteredArgs = append(filteredArgs, psSingleQuote(a))
	}

	scriptFile, err := os.CreateTemp("", "bp-agent-upgrade-*.ps1")
	if err != nil {
		return fmt.Errorf("创建 Windows 升级脚本失败: %w", err)
	}
	scriptPath := scriptFile.Name()

	script := fmt.Sprintf(`
$ErrorActionPreference = 'SilentlyContinue'
$src = %s
$dst = %s
$oldPid = %d
Start-Sleep -Seconds 1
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
Move-Item -Force -LiteralPath $src -Destination $dst
if ($svc -and %s) {
  Start-Service -Name 'bp-agent' -ErrorAction SilentlyContinue
} elseif ($svc) {
  Start-Service -Name 'bp-agent' -ErrorAction SilentlyContinue
} else {
  $argList = @(%s)
  if ($argList.Count -gt 0) {
    Start-Process -FilePath $dst -ArgumentList $argList -WindowStyle Hidden
  } else {
    Start-Process -FilePath $dst -WindowStyle Hidden
  }
}
Remove-Item -Force -LiteralPath $MyInvocation.MyCommand.Path -ErrorAction SilentlyContinue
`,
		psSingleQuote(stagedExe),
		psSingleQuote(exe),
		pid,
		boolToPS(hasServiceFlag),
		strings.Join(filteredArgs, ", "),
	)
	if _, err := scriptFile.WriteString(script); err != nil {
		_ = scriptFile.Close()
		_ = os.Remove(scriptPath)
		return fmt.Errorf("写入 Windows 升级脚本失败: %w", err)
	}
	_ = scriptFile.Close()

	go func() {
		time.Sleep(350 * time.Millisecond)
		cmd := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-WindowStyle", "Hidden", "-File", scriptPath)
		if err := cmd.Start(); err != nil {
			client.logger.Printf("launch windows self-update helper failed: %v", err)
			return
		}
		client.requestSelfRestart(false)
	}()
	return nil
}

func boolToPS(b bool) string {
	if b {
		return "$true"
	}
	return "$false"
}

func reexecSelf(_ *log.Logger) {}
