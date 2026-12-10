package agent

import (
	"sort"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const (
	winMaskFull      uint32 = 0x001F01FF // FILE_ALL_ACCESS
	winMaskModify    uint32 = 0x001301BF // READ | WRITE | EXECUTE | DELETE
	winMaskReadExec  uint32 = 0x001200A9 // FILE_GENERIC_READ | FILE_GENERIC_EXECUTE
	winMaskRead      uint32 = 0x00120089 // FILE_GENERIC_READ
	winMaskWrite     uint32 = 0x00100116 // FILE_GENERIC_WRITE
	winGenericAll    uint32 = 0x10000000
	winGenericExec   uint32 = 0x20000000
	winGenericWrite  uint32 = 0x40000000
	winGenericRead   uint32 = 0x80000000
	winAceObjInherit uint8  = 0x01
	winAceConInherit uint8  = 0x02

	winAttrReadOnly uint32 = 0x00000001
	winAttrHidden   uint32 = 0x00000002
	winAttrSystem   uint32 = 0x00000004
	winAttrArchive  uint32 = 0x00000020
)

func classifyWinMask(mask uint32) string {
	if (mask&winGenericAll) != 0 || (mask&winMaskFull) == winMaskFull {
		return "full"
	}
	if (mask & winMaskModify) == winMaskModify {
		return "modify"
	}
	if (mask&winMaskReadExec) == winMaskReadExec ||
		((mask&winGenericRead) != 0 && (mask&winGenericExec) != 0) {
		return "read_exec"
	}
	if (mask&winMaskRead) == winMaskRead || (mask&winGenericRead) != 0 {
		return "read"
	}
	if (mask&winMaskWrite) == winMaskWrite || (mask&winGenericWrite) != 0 {
		return "write"
	}
	return "custom"
}

func resolveWinRightsMask(rights string, customMask uint32) uint32 {
	switch strings.ToLower(strings.TrimSpace(rights)) {
	case "full":
		return winMaskFull
	case "modify":
		return winMaskModify
	case "read_exec":
		return winMaskReadExec
	case "read":
		return winMaskRead
	case "write":
		return winMaskWrite
	default:
		if customMask != 0 {
			return customMask
		}
		return winMaskReadExec
	}
}

// classifyWinAceInheritance 仅被 windows 构建（files_perm_windows.go）使用，
// linux 构建下 unused 属误报。
func classifyWinAceInheritance(flags uint8, isDir bool) string { //nolint:unused // 仅 windows 构建使用
	if !isDir {
		return "this_only"
	}
	oi := flags&winAceObjInherit != 0
	ci := flags&winAceConInherit != 0
	switch {
	case oi && ci:
		return "subfolders_files"
	case ci:
		return "subfolders"
	case oi:
		return "files"
	default:
		return "this_only"
	}
}

func resolveWinInheritanceFlags(scope string, isDir bool) uint32 {
	if !isDir {
		return 0
	}
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", "subfolders_files":
		return uint32(winAceObjInherit | winAceConInherit)
	case "subfolders":
		return uint32(winAceConInherit)
	case "files":
		return uint32(winAceObjInherit)
	case "this_only":
		return 0
	default:
		return uint32(winAceObjInherit | winAceConInherit)
	}
}

// canonicalWinACEs filters out inherited rules and puts explicit Deny before explicit Allow,
// matching NTFS canonical DACL ordering.
func canonicalWinACEs(entries []protocol.WindowsACE) []protocol.WindowsACE {
	explicit := make([]protocol.WindowsACE, 0, len(entries))
	for _, e := range entries {
		if e.Inherited || strings.TrimSpace(e.Principal) == "" {
			continue
		}
		norm := e
		if strings.ToLower(strings.TrimSpace(norm.Type)) == "deny" {
			norm.Type = "deny"
		} else {
			norm.Type = "allow"
		}
		explicit = append(explicit, norm)
	}
	sort.SliceStable(explicit, func(i, j int) bool {
		if explicit[i].Type != explicit[j].Type {
			return explicit[i].Type == "deny"
		}
		return false
	})
	return explicit
}

func formatWinModeAndAttrs(attrs uint32, isDir, isSymlink bool) (modeStr string, attrsStr string) {
	prefix := '-'
	if isSymlink {
		prefix = 'l'
	} else if isDir {
		prefix = 'd'
	}
	a := '-'
	r := '-'
	h := '-'
	s := '-'
	var badge strings.Builder
	if attrs&winAttrReadOnly != 0 {
		r = 'r'
		badge.WriteByte('R')
	}
	if attrs&winAttrHidden != 0 {
		h = 'h'
		badge.WriteByte('H')
	}
	if attrs&winAttrSystem != 0 {
		s = 's'
		badge.WriteByte('S')
	}
	if attrs&winAttrArchive != 0 {
		a = 'a'
		badge.WriteByte('A')
	}
	modeStr = string([]rune{prefix, a, r, h, s})
	if badge.Len() == 0 {
		attrsStr = "-"
	} else {
		attrsStr = badge.String()
	}
	return modeStr, attrsStr
}

func decodeWinAttrs(attrs uint32) protocol.WindowsFileAttributes {
	return protocol.WindowsFileAttributes{
		ReadOnly: attrs&winAttrReadOnly != 0,
		Hidden:   attrs&winAttrHidden != 0,
		System:   attrs&winAttrSystem != 0,
		Archive:  attrs&winAttrArchive != 0,
	}
}

func applyWinAttrBits(existing uint32, desired protocol.WindowsFileAttributes) uint32 {
	next := existing &^ (winAttrReadOnly | winAttrHidden | winAttrSystem | winAttrArchive)
	if desired.ReadOnly {
		next |= winAttrReadOnly
	}
	if desired.Hidden {
		next |= winAttrHidden
	}
	if desired.System {
		next |= winAttrSystem
	}
	if desired.Archive {
		next |= winAttrArchive
	}
	return next
}

func isUnsafeWindowsSystemHome(dir, windir string) bool {
	cleaned := strings.ToLower(strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(dir), "/", `\`), `\`))
	if cleaned == "" {
		return true
	}
	if strings.Contains(cleaned, `\systemprofile`) ||
		strings.Contains(cleaned, `\serviceprofiles\`) ||
		strings.Contains(cleaned, `\windows\system32`) ||
		strings.Contains(cleaned, `\windows\syswow64`) {
		return true
	}
	winClean := strings.ToLower(strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(windir), "/", `\`), `\`))
	if winClean != "" && (cleaned == winClean || strings.HasPrefix(cleaned, winClean+`\`)) {
		return true
	}
	return false
}

func defaultWindowsTerminalWorkDir(home, windir, systemDrive string) string {
	if !isUnsafeWindowsSystemHome(home, windir) {
		return home
	}
	drv := strings.TrimSpace(systemDrive)
	if drv == "" {
		return `C:\`
	}
	drv = strings.TrimRight(strings.ReplaceAll(drv, "/", `\`), `\`)
	return drv + `\`
}

func defaultWindowsFSPath(home, windir string) string {
	if !isUnsafeWindowsSystemHome(home, windir) {
		return home
	}
	return "/"
}
