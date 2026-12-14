//go:build !linux && !darwin

package topology

func populateSnapshotPlatform(_ *HardwareSnapshot) {}
