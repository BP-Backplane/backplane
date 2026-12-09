package agent

import (
	"fmt"
	"strings"
)

// selectWindowsHostShellCommand picks the Windows host shell executable command line
// honoring requested "cmd" / "powershell" / "pwsh" overrides.
func selectWindowsHostShellCommand(shellSpec string, lookPath func(string) (string, error)) string {
	spec := strings.ToLower(strings.TrimSpace(shellSpec))
	switch spec {
	case "cmd", "cmd.exe":
		if p, err := lookPath("cmd.exe"); err == nil && strings.TrimSpace(p) != "" {
			return fmt.Sprintf(`"%s" /k chcp 65001>nul`, p)
		}
		return "cmd.exe /k chcp 65001>nul"
	case "powershell.exe":
		if p, err := lookPath("powershell.exe"); err == nil && strings.TrimSpace(p) != "" {
			return fmt.Sprintf(`"%s" -NoLogo`, p)
		}
		if p, err := lookPath("pwsh.exe"); err == nil && strings.TrimSpace(p) != "" {
			return fmt.Sprintf(`"%s" -NoLogo`, p)
		}
		return "powershell.exe -NoLogo"
	default:
		// "", "powershell", "pwsh", "pwsh.exe"
		if p, err := lookPath("pwsh.exe"); err == nil && strings.TrimSpace(p) != "" {
			return fmt.Sprintf(`"%s" -NoLogo`, p)
		}
		if p, err := lookPath("powershell.exe"); err == nil && strings.TrimSpace(p) != "" {
			return fmt.Sprintf(`"%s" -NoLogo`, p)
		}
		if p, err := lookPath("cmd.exe"); err == nil && strings.TrimSpace(p) != "" {
			return fmt.Sprintf(`"%s" /k chcp 65001>nul`, p)
		}
		return "cmd.exe /k chcp 65001>nul"
	}
}
