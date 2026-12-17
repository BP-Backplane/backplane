//go:build linux || darwin

package agent

import (
	"fmt"
	"os"
	"os/user"
	"strconv"
	"syscall"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func enrichFileEntry(_ string, info os.FileInfo, entry *protocol.FileEntry) {
	entry.Owner, entry.Group = fileOwnerGroup(info)
}

func fileOwnerGroup(info os.FileInfo) (string, string) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return "", ""
	}
	uidStr := strconv.FormatUint(uint64(st.Uid), 10)
	gidStr := strconv.FormatUint(uint64(st.Gid), 10)
	owner := uidStr
	if u, err := user.LookupId(uidStr); err == nil && u.Username != "" {
		owner = u.Username
	}
	group := gidStr
	if g, err := user.LookupGroupId(gidStr); err == nil && g.Name != "" {
		group = g.Name
	}
	return owner, group
}

// statUIDGID 从 FileInfo 提取 POSIX uid/gid。
func statUIDGID(info os.FileInfo) (int, int, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}

// captureTargetSecurity 返回把源文件属主复刻到替换文件上的应用器；
// Lchown 失败（如非特权用户跨 UID）时整体替换失败，不做静默降级。
func captureTargetSecurity(info os.FileInfo, _ *fsRoot, _ string) (func(string) error, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return nil, nil
	}
	uid, gid := int(st.Uid), int(st.Gid)
	return func(tmpRealPath string) error {
		if err := os.Lchown(tmpRealPath, uid, gid); err != nil {
			return fmt.Errorf("保留文件属主 (%d:%d) 失败: %w", uid, gid, err)
		}
		return nil
	}, nil
}
