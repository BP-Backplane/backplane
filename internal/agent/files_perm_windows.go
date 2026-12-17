//go:build windows

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

var (
	modAdvapi32Files = windows.NewLazySystemDLL("advapi32.dll")
	modNetapi32Files = windows.NewLazySystemDLL("netapi32.dll")

	procGetAclInformation = modAdvapi32Files.NewProc("GetAclInformation")
	procGetAce            = modAdvapi32Files.NewProc("GetAce")
	procNetUserEnum       = modNetapi32Files.NewProc("NetUserEnum")
	procNetLocalGroupEnum = modNetapi32Files.NewProc("NetLocalGroupEnum")
	procNetApiBufferFree  = modNetapi32Files.NewProc("NetApiBufferFree")
)

const (
	aclSizeInfoClass            uint32                       = 2
	filterNormalAccount         uint32                       = 0x0002
	maxPreferredLength          uint32                       = 0xFFFFFFFF
	protectedDACLSecurityInfo   windows.SECURITY_INFORMATION = 0x80000000
	unprotectedDACLSecurityInfo windows.SECURITY_INFORMATION = 0x20000000
)

type identityEntry struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	SID  string `json:"sid,omitempty"`
}

type winACLSizeInfo struct {
	AceCount      uint32
	AclBytesInUse uint32
	AclBytesFree  uint32
}

type winAccessAce struct {
	AceType  uint8
	AceFlags uint8
	AceSize  uint16
	Mask     uint32
	SidStart uint32
}

func enumNetNames(proc *windows.LazyProc, withFilter bool) []string {
	var buf **uint16
	var read, total uint32
	var rc uintptr
	if withFilter {
		rc, _, _ = proc.Call(
			0,
			0,
			uintptr(filterNormalAccount),
			uintptr(unsafe.Pointer(&buf)),
			uintptr(maxPreferredLength),
			uintptr(unsafe.Pointer(&read)),
			uintptr(unsafe.Pointer(&total)),
			0,
		)
	} else {
		rc, _, _ = proc.Call(
			0,
			0,
			uintptr(unsafe.Pointer(&buf)),
			uintptr(maxPreferredLength),
			uintptr(unsafe.Pointer(&read)),
			uintptr(unsafe.Pointer(&total)),
			0,
		)
	}
	if buf != nil {
		defer procNetApiBufferFree.Call(uintptr(unsafe.Pointer(buf)))
	}
	if rc != 0 && rc != 234 { // 0=NERR_Success, 234=ERROR_MORE_DATA
		return nil
	}
	if buf == nil || read == 0 {
		return nil
	}
	ptrs := unsafe.Slice(buf, int(read))
	out := make([]string, 0, int(read))
	for _, p := range ptrs {
		if p != nil {
			if s := strings.TrimSpace(windows.UTF16PtrToString(p)); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func listTargetIdentities(_ context.Context, _ protocol.ExecTargetType, _ string) ([]identityEntry, []identityEntry, error) {
	host, _ := os.Hostname()
	seenUser := make(map[string]bool)
	var users []identityEntry
	addUser := func(name, sid string) {
		key := strings.ToLower(name)
		if key == "" || seenUser[key] {
			return
		}
		seenUser[key] = true
		users = append(users, identityEntry{ID: len(users) + 1, Name: name, SID: sid})
	}

	// Well-known Windows service/system accounts
	addUser(`NT AUTHORITY\SYSTEM`, "S-1-5-18")
	addUser(`NT AUTHORITY\LOCAL SERVICE`, "S-1-5-19")
	addUser(`NT AUTHORITY\NETWORK SERVICE`, "S-1-5-20")
	addUser(`CREATOR OWNER`, "S-1-3-0")

	localUsers := enumNetNames(procNetUserEnum, true)
	sort.Strings(localUsers)
	for _, u := range localUsers {
		full := u
		if host != "" {
			full = host + `\` + u
		}
		sidStr := ""
		if sid, _, _, err := windows.LookupSID("", full); err == nil && sid != nil {
			sidStr = sid.String()
		}
		addUser(full, sidStr)
	}

	seenGroup := make(map[string]bool)
	var groups []identityEntry
	addGroup := func(name, sid string) {
		key := strings.ToLower(name)
		if key == "" || seenGroup[key] {
			return
		}
		seenGroup[key] = true
		groups = append(groups, identityEntry{ID: len(groups) + 1, Name: name, SID: sid})
	}

	addGroup(`BUILTIN\Administrators`, "S-1-5-32-544")
	addGroup(`BUILTIN\Users`, "S-1-5-32-545")
	addGroup(`NT AUTHORITY\Authenticated Users`, "S-1-5-11")
	addGroup(`Everyone`, "S-1-1-0")

	localGroups := enumNetNames(procNetLocalGroupEnum, false)
	sort.Strings(localGroups)
	for _, g := range localGroups {
		if sid, _, _, err := windows.LookupSID("", g); err == nil && sid != nil {
			addGroup(lookupWinSIDName(sid), sid.String())
		} else {
			addGroup(g, "")
		}
	}

	return users, groups, nil
}

func getWinVolumeCaps(rPath string) (fsName string, supportsACL bool, readOnlyVol bool) {
	vol := filepath.VolumeName(rPath)
	if vol == "" {
		return "", true, false
	}
	root := vol + `\`
	rootPtr, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return "", true, false
	}
	var flags uint32
	fsBuf := make([]uint16, 64)
	if err := windows.GetVolumeInformation(
		rootPtr,
		nil,
		0,
		nil,
		nil,
		&flags,
		&fsBuf[0],
		uint32(len(fsBuf)),
	); err != nil {
		return "", true, false
	}
	fsName = windows.UTF16ToString(fsBuf)
	supportsACL = (flags & windows.FILE_PERSISTENT_ACLS) != 0
	readOnlyVol = (flags & windows.FILE_READ_ONLY_VOLUME) != 0
	return fsName, supportsACL, readOnlyVol
}

func readWindowsSecurity(vPath, rPath string) (*protocol.WindowsFileSecurity, error) {
	info, err := os.Lstat(rPath)
	if err != nil {
		return nil, fmt.Errorf("读取文件信息失败: %v", err)
	}
	isDir := info.IsDir()
	fsName, supportsACL, readOnlyVol := getWinVolumeCaps(rPath)

	p16, err := windows.UTF16PtrFromString(rPath)
	if err != nil {
		return nil, err
	}
	rawAttrs, err := windows.GetFileAttributes(p16)
	if err != nil {
		rawAttrs = 0
	}

	sd, err := windows.GetNamedSecurityInfo(
		rPath,
		windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.GROUP_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION,
	)
	if err != nil {
		return nil, fmt.Errorf("读取 NTFS 安全描述符失败: %v", err)
	}
	defer runtime.KeepAlive(sd)

	var ownerName, groupName string
	if ownerSID, _, oErr := sd.Owner(); oErr == nil && ownerSID != nil {
		ownerName = lookupWinSIDName(ownerSID)
	}
	if groupSID, _, gErr := sd.Group(); gErr == nil && groupSID != nil {
		groupName = lookupWinSIDName(groupSID)
	}

	control, _, cErr := sd.Control()
	inheritACL := true
	if cErr == nil && (control&windows.SE_DACL_PROTECTED) != 0 {
		inheritACL = false
	}

	var entries []protocol.WindowsACE
	if dacl, _, dErr := sd.DACL(); dErr == nil && dacl != nil {
		var sizeInfo winACLSizeInfo
		r, _, _ := procGetAclInformation.Call(
			uintptr(unsafe.Pointer(dacl)),
			uintptr(unsafe.Pointer(&sizeInfo)),
			uintptr(unsafe.Sizeof(sizeInfo)),
			uintptr(aclSizeInfoClass),
		)
		if r != 0 && sizeInfo.AceCount > 0 {
			entries = make([]protocol.WindowsACE, 0, sizeInfo.AceCount)
			for i := uint32(0); i < sizeInfo.AceCount; i++ {
				var ace *winAccessAce
				gr, _, _ := procGetAce.Call(
					uintptr(unsafe.Pointer(dacl)),
					uintptr(i),
					uintptr(unsafe.Pointer(&ace)),
				)
				if gr == 0 || ace == nil {
					continue
				}
				if ace.AceType != 0 && ace.AceType != 1 {
					continue
				}
				sidPtr := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
				if !sidPtr.IsValid() {
					continue
				}
				aceType := "allow"
				if ace.AceType == 1 {
					aceType = "deny"
				}
				entries = append(entries, protocol.WindowsACE{
					Principal:   lookupWinSIDName(sidPtr),
					SID:         sidPtr.String(),
					Type:        aceType,
					Rights:      classifyWinMask(ace.Mask),
					Mask:        ace.Mask,
					Inherited:   ace.AceFlags&windows.INHERITED_ACE != 0,
					Inheritance: classifyWinAceInheritance(ace.AceFlags, isDir),
				})
			}
		}
	}

	return &protocol.WindowsFileSecurity{
		Path:           vPath,
		IsDir:          isDir,
		FileSystem:     fsName,
		SupportsACL:    supportsACL,
		ReadOnlyVolume: readOnlyVol,
		Owner:          ownerName,
		Group:          groupName,
		InheritACL:     inheritACL,
		Attributes:     decodeWinAttrs(rawAttrs),
		Entries:        entries,
	}, nil
}

func inspectTargetPerms(_ context.Context, _ protocol.ExecTargetType, _ string, root *fsRoot, rel, vPath string) (map[string]any, error) {
	rPath := root.abs(rel)
	sec, err := readWindowsSecurity(vPath, rPath)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"perm_model": "windows",
		"windows":    sec,
	}, nil
}

func enableWinPrivileges(names ...string) {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &tok); err != nil {
		return
	}
	defer func() { _ = tok.Close() }()

	for _, name := range names {
		n16, err := windows.UTF16PtrFromString(name)
		if err != nil {
			continue
		}
		var luid windows.LUID
		if err := windows.LookupPrivilegeValue(nil, n16, &luid); err != nil {
			continue
		}
		var tp windows.Tokenprivileges
		tp.PrivilegeCount = 1
		tp.Privileges[0].Luid = luid
		tp.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
		_ = windows.AdjustTokenPrivileges(tok, false, &tp, 0, nil, nil)
	}
}

func resolveWinPrincipalSID(spec string) (*windows.SID, error) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return nil, fmt.Errorf("主体名称不能为空")
	}
	if strings.HasPrefix(strings.ToUpper(s), "S-1-") {
		sid, err := windows.StringToSid(s)
		if err != nil {
			return nil, fmt.Errorf("无效的 SID %q: %v", s, err)
		}
		defer windows.LocalFree(windows.Handle(uintptr(unsafe.Pointer(sid))))
		return sid.Copy()
	}
	sid, _, _, err := windows.LookupSID("", s)
	if err != nil || sid == nil {
		return nil, fmt.Errorf("未找到 Windows 用户或组 %q: %v", s, err)
	}
	return sid, nil
}

func buildExplicitACLForTarget(entries []protocol.WindowsACE, isDir bool) (*windows.ACL, []*windows.SID, error) {
	canonical := canonicalWinACEs(entries)
	if len(canonical) == 0 {
		acl, err := windows.ACLFromEntries(nil, nil)
		return acl, nil, err
	}
	eaList := make([]windows.EXPLICIT_ACCESS, 0, len(canonical))
	sids := make([]*windows.SID, 0, len(canonical))
	for _, entry := range canonical {
		targetSpec := strings.TrimSpace(entry.Principal)
		if targetSpec == "" {
			targetSpec = strings.TrimSpace(entry.SID)
		}
		sid, err := resolveWinPrincipalSID(targetSpec)
		if err != nil {
			return nil, nil, err
		}
		sids = append(sids, sid)
		mode := windows.GRANT_ACCESS
		if entry.Type == "deny" {
			mode = windows.DENY_ACCESS
		}
		eaList = append(eaList, windows.EXPLICIT_ACCESS{
			AccessPermissions: windows.ACCESS_MASK(resolveWinRightsMask(entry.Rights, entry.Mask)),
			AccessMode:        windows.ACCESS_MODE(mode),
			Inheritance:       resolveWinInheritanceFlags(entry.Inheritance, isDir),
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(sid),
			},
		})
	}
	acl, err := windows.ACLFromEntries(eaList, nil)
	runtime.KeepAlive(sids)
	if err != nil {
		return nil, nil, fmt.Errorf("构建 NTFS DACL 失败: %v", err)
	}
	if acl == nil {
		acl, err = windows.ACLFromEntries(nil, nil)
		if err != nil {
			return nil, nil, err
		}
	}
	return acl, sids, nil
}

func setWinFileAttrs(path string, desired protocol.WindowsFileAttributes) error {
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	existing, err := windows.GetFileAttributes(p16)
	if err != nil {
		return err
	}
	next := applyWinAttrBits(existing, desired)
	return windows.SetFileAttributes(p16, next)
}

type winSetPermsPayload struct {
	Owner      *string                         `json:"owner"`
	InheritACL *bool                           `json:"inherit_acl"`
	Attributes *protocol.WindowsFileAttributes `json:"attributes"`
	Entries    []protocol.WindowsACE           `json:"entries"`
	Recursive  bool                            `json:"recursive"`
}

func applyTargetPermsAndOwner(ctx context.Context, _ protocol.ExecTargetType, _ string, root *fsRoot, rel, vPath string, params map[string]any) (int, error) {
	rawJSON, err := json.Marshal(params)
	if err != nil {
		return 0, err
	}
	var payload winSetPermsPayload
	if err := json.Unmarshal(rawJSON, &payload); err != nil {
		return 0, fmt.Errorf("无效的权限参数: %v", err)
	}
	_, hasEntries := params["entries"]

	rPath := root.abs(rel)
	linfo, err := os.Lstat(rPath)
	if err != nil {
		return 0, fmt.Errorf("读取目标属性失败: %v", err)
	}
	isDir := linfo.IsDir()

	fsName, supportsACL, readOnlyVol := getWinVolumeCaps(rPath)
	if readOnlyVol {
		return 0, fmt.Errorf("当前卷 (%s) 为只读介质，无法修改权限、所有者或文件属性", fsName)
	}

	curSec, curSecErr := readWindowsSecurity(vPath, rPath)

	var ownerSID *windows.SID
	if payload.Owner != nil {
		wantedOwner := strings.TrimSpace(*payload.Owner)
		ownerChanged := curSecErr != nil || curSec == nil || !strings.EqualFold(wantedOwner, strings.TrimSpace(curSec.Owner))
		if wantedOwner != "" && (ownerChanged || payload.Recursive) {
			enableWinPrivileges("SeTakeOwnershipPrivilege", "SeRestorePrivilege")
			ownerSID, err = resolveWinPrincipalSID(wantedOwner)
			if err != nil {
				return 0, err
			}
		}
	}

	updateACL := payload.InheritACL != nil || hasEntries
	var targetInheritACL bool
	var explicitEntries []protocol.WindowsACE
	if updateACL {
		if payload.InheritACL != nil {
			targetInheritACL = *payload.InheritACL
		} else if curSecErr == nil && curSec != nil {
			targetInheritACL = curSec.InheritACL
		} else {
			targetInheritACL = true
		}

		if hasEntries {
			explicitEntries = payload.Entries
		} else if curSecErr == nil && curSec != nil {
			explicitEntries = curSec.Entries
		}
	}

	if !supportsACL && (ownerSID != nil || updateACL) {
		return 0, fmt.Errorf("当前文件系统 (%s) 不支持 NTFS ACL 或所有者设置，仅支持修改 R/H/S/A 属性", fsName)
	}

	if ownerSID == nil && !updateACL && payload.Attributes == nil {
		return 0, fmt.Errorf("未检测到需要变更的 NTFS 所有者、权限规则或文件属性")
	}

	applySingle := func(path string, itemIsDir bool, isRoot bool) error {
		// Clear ReadOnly attribute before security changes if needed? Keep attributes consistent after ACL/owner.
		if ownerSID != nil {
			if err := windows.SetNamedSecurityInfo(
				path,
				windows.SE_FILE_OBJECT,
				windows.OWNER_SECURITY_INFORMATION,
				ownerSID,
				nil,
				nil,
				nil,
			); err != nil {
				return fmt.Errorf("修改所有者失败 (%s): %v", path, err)
			}
		}

		if updateACL {
			if isRoot || !targetInheritACL {
				acl, keepSIDs, err := buildExplicitACLForTarget(explicitEntries, itemIsDir)
				if err != nil {
					return err
				}
				secInfo := windows.DACL_SECURITY_INFORMATION | protectedDACLSecurityInfo
				if targetInheritACL {
					secInfo = windows.DACL_SECURITY_INFORMATION | unprotectedDACLSecurityInfo
				}
				err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, secInfo, nil, nil, acl, nil)
				runtime.KeepAlive(keepSIDs)
				if err != nil {
					return fmt.Errorf("更新 DACL 失败 (%s): %v", path, err)
				}
			} else {
				// Recursive child under inheritable parent: reset child to inherit from parent cleanly.
				emptyACL, err := windows.ACLFromEntries(nil, nil)
				if err != nil {
					return err
				}
				secInfo := windows.DACL_SECURITY_INFORMATION | unprotectedDACLSecurityInfo
				if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, secInfo, nil, nil, emptyACL, nil); err != nil {
					return fmt.Errorf("重置继承权限失败 (%s): %v", path, err)
				}
			}
		}

		if payload.Attributes != nil {
			if err := setWinFileAttrs(path, *payload.Attributes); err != nil {
				return fmt.Errorf("修改文件属性失败 (%s): %v", path, err)
			}
		}
		return nil
	}

	if !payload.Recursive || !isDir {
		if err := applySingle(rPath, isDir, true); err != nil {
			return 0, err
		}
		return 1, nil
	}

	// Apply root first so parent inheritable ACEs are in place before resetting child DACLs.
	if err := applySingle(rPath, true, true); err != nil {
		return 0, err
	}
	count := 1
	walkErr := filepath.WalkDir(rPath, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if p == rPath {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Skip NTFS reparse points / symlinks during recursive walk.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if err := applySingle(p, d.IsDir(), false); err != nil {
			return err
		}
		count++
		return nil
	})
	return count, walkErr
}

// Unused import guard for syscall in case Win32 structs shift.
var _ = syscall.Handle(0)
