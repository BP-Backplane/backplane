//go:build windows

package agent

import (
	"fmt"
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

func statUIDGID(_ os.FileInfo) (int, int, bool) { return 0, 0, false }

// captureTargetSecurity 读取目标 NTFS 安全描述符（属主/属组/DACL/完整性标签），
// 返回在替换文件上重放该 SD 的应用器；读取或重放失败则整体替换失败，
// 避免 rename 后静默丢失 ACL/属主。
func captureTargetSecurity(info os.FileInfo, root *fsRoot, rel string) (func(string) error, error) {
	_ = info
	realPath := rel
	if root != nil && root.root != nil {
		realPath = root.abs(rel)
	}
	sd, err := windows.GetNamedSecurityInfo(
		realPath,
		windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.GROUP_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION,
	)
	if err != nil || sd == nil {
		return nil, fmt.Errorf("读取目标安全信息失败 (%s): %v", realPath, err)
	}
	owner, _, oErr := sd.Owner()
	group, _, gErr := sd.Group()
	dacl, _, dErr := sd.DACL()
	if oErr != nil || gErr != nil || dErr != nil {
		return nil, fmt.Errorf("解析目标安全信息失败 (%s)", realPath)
	}
	var control windows.SECURITY_INFORMATION = windows.OWNER_SECURITY_INFORMATION | windows.GROUP_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION | windows.LABEL_SECURITY_INFORMATION
	return func(tmpRealPath string) error {
		if sErr := windows.SetNamedSecurityInfo(tmpRealPath, windows.SE_FILE_OBJECT, control, owner, group, dacl, nil); sErr != nil {
			return fmt.Errorf("保留 Windows 安全信息失败: %w", sErr)
		}
		return nil
	}, nil
}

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
