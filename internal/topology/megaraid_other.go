//go:build !linux || (!amd64 && !arm64)

package topology

import "github.com/BP-Backplane/backplane/pkg/protocol"

func collectMegaRAIDIoctl() []protocol.RAIDArray {
	return nil
}
