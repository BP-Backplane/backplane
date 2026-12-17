//go:build !linux && !darwin && !windows

package agent

import (
	"os"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func enrichFileEntry(_ string, _ os.FileInfo, _ *protocol.FileEntry) {}

func fileOwnerGroup(_ os.FileInfo) (string, string) {
	return "", ""
}

func preserveFileOwnership(_ os.FileInfo, _ string) {}
