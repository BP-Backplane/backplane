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

func statUIDGID(_ os.FileInfo) (int, int, bool) { return 0, 0, false }

func captureTargetSecurity(_ os.FileInfo, _ *fsRoot, _ string) (func(string) error, error) {
	return nil, nil
}
