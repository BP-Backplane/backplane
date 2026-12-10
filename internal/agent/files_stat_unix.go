//go:build linux || darwin

package agent

import (
	"os"
	"os/user"
	"strconv"
	"syscall"

	"github.com/BP-Backplane/backplane/pkg/protocol"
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
