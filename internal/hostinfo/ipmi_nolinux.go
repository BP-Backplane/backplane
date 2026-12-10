//go:build !linux

package hostinfo

import (
	"log"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// Non-Linux stubs: local IPMI discovery is Linux-only in this release.
// These no-op implementations keep darwin/windows builds of internal/agent compiling
// against the same hostinfo API surface.

// CachedLocalBMC always returns an empty BMCInfo on non-Linux platforms.
func CachedLocalBMC() protocol.BMCInfo {
	return protocol.BMCInfo{}
}

// InitBMCDiscovery is a no-op on non-Linux platforms.
func InitBMCDiscovery(stateDir string, logger *log.Logger) {}

// RefreshLocalBMC returns an empty BMCInfo on non-Linux platforms.
func RefreshLocalBMC() protocol.BMCInfo {
	return protocol.BMCInfo{}
}
