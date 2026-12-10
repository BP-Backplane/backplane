//go:build !(linux && (amd64 || arm64))

package topology

import "github.com/BP-Backplane/backplane/pkg/protocol"

func collectSCSIHostRAID() []protocol.RAIDArray {
	return nil
}
