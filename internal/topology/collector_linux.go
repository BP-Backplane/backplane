//go:build linux

package topology

import "time"

func populateSnapshotPlatform(snap *HardwareSnapshot) {
	slowTopoMu.Lock()
	stale := slowTopoCache.collectedAt.IsZero() || time.Since(slowTopoCache.collectedAt) >= slowTopologyCacheTTL
	cached := slowTopoCache
	slowTopoMu.Unlock()

	if stale {
		cached.cpuSockets, cached.numaToSocket = CollectCPUTopology()
		cached.pciDevices = CollectPCIDevices()
		cached.pcieSlots = CollectDMISlots()
		cached.dimmSlots = CollectDMIDIMMs()
		cached.disks = CollectDisks()
		cached.lldpNeighbors = CollectLLDPNeighbors()
		cached.ibPorts = CollectIBDevices()
		cached.arpNeighbors = CollectARPNeighbors()
		cached.raidArrays = CollectRAIDArrays()
		cached.collectedAt = time.Now()

		slowTopoMu.Lock()
		slowTopoCache = cached
		slowTopoMu.Unlock()
	}

	snap.CPUSockets = cached.cpuSockets
	snap.NUMAToSocket = cached.numaToSocket
	snap.PCIDevices = cached.pciDevices
	snap.PCIeSlots = cached.pcieSlots
	snap.DIMMSlots = cached.dimmSlots
	snap.Disks = cached.disks
	snap.LLDPNeighbors = cached.lldpNeighbors
	snap.IBPorts = cached.ibPorts
	snap.ARPNeighbors = cached.arpNeighbors
	snap.RAIDArrays = cached.raidArrays

	snap.GPUMetrics, snap.GPULinks, snap.KernelAlert = CollectGPUInfo()
	snap.NICs = CollectPhysicalNICs()
	snap.Ports = CollectListeningPorts()
	snap.Guests = CollectPVEGuests()
	snap.Sensors = CollectHwmonSensors()
	snap.SystemdServiceCount = CollectSystemdServiceCount()
}
