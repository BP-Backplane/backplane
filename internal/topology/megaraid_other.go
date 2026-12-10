//go:build !linux || (!amd64 && !arm64)

package topology

import "git.itouc.cn/Backplane/backplane/pkg/protocol"

func collectMegaRAIDIoctl() []protocol.RAIDArray {
	return nil
}
