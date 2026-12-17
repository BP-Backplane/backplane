//go:build windows

package agent

import (
	"os"
	"sync"
	"syscall"

	"golang.org/x/sys/windows"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

var winSIDNameCache sync.Map // string(sid) -> string("DOMAIN\\Name")

func lookupWinSIDName(sid *windows.SID) string {
	if sid == nil || !sid.IsValid() {
		return ""
	}
	sidStr := sid.String()
	if cached, ok := winSIDNameCache.Load(sidStr); ok {
		return cached.(string)
	}
	account, domain, _, err := sid.LookupAccount("")
	var display string
	if err == nil && account != "" {
		if domain != "" {
			display = domain + `\` + account
		} else {
			display = account
		}
	} else {
		display = sidStr
	}
	winSIDNameCache.Store(sidStr, display)
	return display
}

func preserveFileOwnership(_ os.FileInfo, _ string) {}

func enrichFileEntry(fullReal string, info os.FileInfo, entry *protocol.FileEntry) {
	if winAttrData, ok := info.Sys().(*syscall.Win32FileAttributeData); ok && winAttrData != nil {
		entry.Mode, entry.WinAttrs = formatWinModeAndAttrs(winAttrData.FileAttributes, entry.IsDir, entry.IsSymlink)
	}
	// Go's os.FileMode().Perm() synthesizes fake 0666/0777 bits on Windows; omit misleading POSIX octals.
	entry.ModeOctal = ""

	if fullReal == "" {
		return
	}
	sd, err := windows.GetNamedSecurityInfo(
		fullReal,
		windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION,
	)
	if err != nil || sd == nil {
		return
	}
	if ownerSID, _, oErr := sd.Owner(); oErr == nil && ownerSID != nil {
		entry.Owner = lookupWinSIDName(ownerSID)
	}
}
