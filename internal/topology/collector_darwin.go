//go:build darwin

package topology

import (
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

type cachedDarwinSlowTopology struct {
	collectedAt   time.Time
	soc           *AppleSoCProfile
	cpuSockets    []int
	pciDevices    []PCIDevice
	dimmSlots     []DIMMSlot
	gpuMetrics    []protocol.GPUDynamicMetric
	disks         []DiskDevice
	lldpNeighbors []LLDPNeighbor
	arpNeighbors  []ARPNeighbor
}

var (
	darwinSlowTopoMu    sync.Mutex
	darwinSlowTopoCache cachedDarwinSlowTopology
)

func populateSnapshotPlatform(snap *HardwareSnapshot) {
	darwinSlowTopoMu.Lock()
	stale := darwinSlowTopoCache.collectedAt.IsZero() || time.Since(darwinSlowTopoCache.collectedAt) >= slowTopologyCacheTTL
	cached := darwinSlowTopoCache
	darwinSlowTopoMu.Unlock()

	if stale {
		cached = collectDarwinSlowTopology(snap.Host)
		darwinSlowTopoMu.Lock()
		darwinSlowTopoCache = cached
		darwinSlowTopoMu.Unlock()
	}

	snap.SoC = cached.soc
	snap.CPUSockets = cached.cpuSockets
	snap.PCIDevices = cached.pciDevices
	snap.DIMMSlots = cached.dimmSlots
	snap.GPUMetrics = cached.gpuMetrics
	snap.Disks = cached.disks
	snap.LLDPNeighbors = cached.lldpNeighbors
	snap.ARPNeighbors = cached.arpNeighbors

	var (
		nics     []PhysicalNIC
		ports    []protocol.PortBinding
		sensors  []protocol.SensorReading
		svcCount int
		wg       sync.WaitGroup
	)
	wg.Add(4)
	go func() {
		defer wg.Done()
		nics = collectDarwinPhysicalNICs()
	}()
	go func() {
		defer wg.Done()
		ports = collectDarwinListeningPorts()
	}()
	go func() {
		defer wg.Done()
		sensors = collectDarwinSensors()
	}()
	go func() {
		defer wg.Done()
		out, err := runCmdWithTimeout(4*time.Second, "launchctl", "list")
		if err == nil || len(out) > 0 {
			svcCount = CountDarwinLaunchdServices(string(out))
		}
	}()
	wg.Wait()

	snap.NICs = nics
	snap.Ports = ports
	snap.Sensors = sensors
	snap.SystemdServiceCount = svcCount
}

func collectDarwinSlowTopology(host protocol.HostSummary) cachedDarwinSlowTopology {
	var (
		pkgOut     []byte
		pCoreOut   []byte
		eCoreOut   []byte
		memOut     []byte
		dispOut    []byte
		diskList   []byte
		spDrvOut   []byte
		arpOut     []byte
		routeOut   []byte
		lldpOut    []LLDPNeighbor
		slowStruct cachedDarwinSlowTopology
		wg         sync.WaitGroup
	)

	wg.Add(8)
	go func() {
		defer wg.Done()
		pkgOut, _ = runCmdWithTimeout(2*time.Second, "sysctl", "-n", "hw.packages")
	}()
	go func() {
		defer wg.Done()
		pCoreOut, _ = runCmdWithTimeout(2*time.Second, "sysctl", "-n", "hw.perflevel0.physicalcpu")
		eCoreOut, _ = runCmdWithTimeout(2*time.Second, "sysctl", "-n", "hw.perflevel1.physicalcpu")
	}()
	go func() {
		defer wg.Done()
		memOut, _ = runCmdWithTimeout(5*time.Second, "system_profiler", "SPMemoryDataType", "-json")
	}()
	go func() {
		defer wg.Done()
		dispOut, _ = runCmdWithTimeout(5*time.Second, "system_profiler", "SPDisplaysDataType", "-json")
	}()
	go func() {
		defer wg.Done()
		diskList, _ = runCmdWithTimeout(4*time.Second, "diskutil", "list", "physical")
		spDrvOut, _ = runCmdWithTimeout(6*time.Second, "system_profiler", "SPNVMeDataType", "SPSerialATADataType", "SPUSBDataType", "-json")
	}()
	go func() {
		defer wg.Done()
		arpOut, _ = runCmdWithTimeout(3*time.Second, "arp", "-an")
	}()
	go func() {
		defer wg.Done()
		routeOut, _ = runCmdWithTimeout(3*time.Second, "route", "-n", "get", "default")
	}()
	go func() {
		defer wg.Done()
		lldpOut = CollectLLDPNeighbors()
	}()
	wg.Wait()

	slowStruct.cpuSockets = ParseDarwinSocketList(string(pkgOut))
	dimms := ParseDarwinMemoryProfilerJSON(memOut)
	gpuPCIs, gpuMetrics := ParseDarwinDisplaysProfilerJSON(dispOut)

	physicalDisks := ParseDarwinPhysicalDiskList(string(diskList))
	spDrives := ParseDarwinSystemProfilerDrives(spDrvOut)
	diskInfos := collectDarwinWholeDiskInfos(physicalDisks, spDrives)
	disks, storageCtrls := ParseDarwinTopoStorage(physicalDisks, spDrives, diskInfos)

	soc := ParseDarwinAppleSoCProfile(
		host.Arch,
		host.CPUModel,
		host.CPUCores,
		string(pCoreOut),
		string(eCoreOut),
		memOut,
		dispOut,
		storageCtrls,
	)

	if soc != nil {
		// Apple Silicon integrates CPU, GPU, unified memory, and NVMe fabric onto one package:
		// do not emit discrete DIMM sticks, discrete PCIe GPU add-in cards, or synthetic PCIe HBAs.
		slowStruct.soc = soc
		slowStruct.dimmSlots = nil
		for i := range disks {
			if disks[i].ControllerBDF == "darwin-ctrl:nvme" {
				disks[i].ControllerBDF = ""
			}
		}
		var extPCIs []PCIDevice
		for _, g := range gpuPCIs {
			if !strings.EqualFold(g.VendorID, "0x106b") && strings.HasPrefix(g.BDF, "darwin-pcie-gpu:") {
				extPCIs = append(extPCIs, g)
			}
		}
		var extMetrics []protocol.GPUDynamicMetric
		for _, gm := range gpuMetrics {
			if !strings.EqualFold(gm.Vendor, "apple") && strings.HasPrefix(gm.BDF, "darwin-pcie-gpu:") {
				extMetrics = append(extMetrics, gm)
			}
		}
		slowStruct.pciDevices = extPCIs
		slowStruct.gpuMetrics = extMetrics
		slowStruct.disks = disks
	} else {
		slowStruct.dimmSlots = dimms
		slowStruct.gpuMetrics = gpuMetrics
		slowStruct.disks = disks
		pciDevs := make([]PCIDevice, 0, len(gpuPCIs)+len(storageCtrls))
		pciDevs = append(pciDevs, gpuPCIs...)
		pciDevs = append(pciDevs, storageCtrls...)
		slowStruct.pciDevices = pciDevs
	}

	rawARP, gateways := ParseDarwinARP(string(arpOut), string(routeOut))
	activeProbe := strings.TrimSpace(os.Getenv("BACKPLANE_ACTIVE_ARP_PROBE")) == "1"
	slowStruct.arpNeighbors = EnrichARPNeighbors(rawARP, gateways, activeProbe)
	slowStruct.lldpNeighbors = lldpOut
	slowStruct.collectedAt = time.Now()
	return slowStruct
}

func collectDarwinWholeDiskInfos(physicalDisks []string, spDrives map[string]DarwinSPDrive) map[string]DarwinDiskutilInfo {
	targets := make(map[string]bool)
	for _, bsd := range physicalDisks {
		targets[bsd] = true
	}
	for bsd := range spDrives {
		targets[bsd] = true
	}
	out := make(map[string]DarwinDiskutilInfo, len(targets))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for target := range targets {
		bsd := target
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw, err := runCmdWithTimeout(3*time.Second, "diskutil", "info", "/dev/"+bsd)
			if err != nil && len(raw) == 0 {
				return
			}
			parsed := ParseDarwinDiskutilInfo(string(raw))
			mu.Lock()
			out[bsd] = parsed
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

func collectDarwinPhysicalNICs() []PhysicalNIC {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var (
		nsOut []byte
		spNet []byte
		topWG sync.WaitGroup
	)
	topWG.Add(2)
	go func() {
		defer topWG.Done()
		nsOut, _ = runCmdWithTimeout(3*time.Second, "networksetup", "-listallhardwareports")
	}()
	go func() {
		defer topWG.Done()
		spNet, _ = runCmdWithTimeout(5*time.Second, "system_profiler", "SPAirPortDataType", "SPNetworkDataType", "-json")
	}()
	topWG.Wait()

	hwPorts := ParseDarwinNetworkSetupPorts(string(nsOut))
	profilerSpeeds := ParseDarwinNetProfilerSpeedsJSON(spNet)

	var targets []net.Interface
	for _, ifc := range ifaces {
		if IsCountedDarwinTopoNIC(ifc.Name) {
			targets = append(targets, ifc)
		}
	}
	nics := make([]PhysicalNIC, len(targets))
	needWdutil := false
	var needMu sync.Mutex
	var wg sync.WaitGroup
	for i, ifc := range targets {
		idx, iface := i, ifc
		wg.Add(1)
		go func() {
			defer wg.Done()
			// `ifconfig -v` exposes kernel `uplink rate` / `downlink rate` (Mbps) on active Wi-Fi & wired interfaces.
			ifOut, _ := runCmdWithTimeout(2*time.Second, "ifconfig", "-v", iface.Name)
			up := (iface.Flags & net.FlagUp) != 0
			hwLabel := hwPorts[iface.Name]
			nic := ParseDarwinIfconfigNIC(iface.Name, hwLabel, iface.HardwareAddr.String(), string(ifOut), up, profilerSpeeds[iface.Name])
			if nic.OperState == "up" && nic.SpeedMbps == 0 && hwLabel != "" {
				if strings.Contains(strings.ToLower(hwLabel), "wi-fi") {
					needMu.Lock()
					needWdutil = true
					needMu.Unlock()
				} else {
					if mOut, err := runCmdWithTimeout(2*time.Second, "networksetup", "-getMedia", hwLabel); err == nil {
						if s := ParseDarwinNetworkMediaSpeed(string(mOut)); s > 0 {
							nic.SpeedMbps = s
						}
					}
				}
			}
			nics[idx] = nic
		}()
	}
	wg.Wait()

	if needWdutil {
		if wdOut, err := runCmdWithTimeout(3*time.Second, "wdutil", "info"); err == nil && len(wdOut) > 0 {
			wdSpeeds := ParseDarwinWdutilSpeeds(string(wdOut))
			for i := range nics {
				if nics[i].OperState == "up" && nics[i].SpeedMbps == 0 {
					if s := wdSpeeds[nics[i].Name]; s > 0 {
						nics[i].SpeedMbps = s
					}
				}
			}
		}
	}
	return nics
}

func collectDarwinListeningPorts() []protocol.PortBinding {
	var (
		tcpOut []byte
		udpOut []byte
		wg     sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		tcpOut, _ = runCmdWithTimeout(4*time.Second, "lsof", "-nP", "-iTCP", "-sTCP:LISTEN", "-F", "pcn")
	}()
	go func() {
		defer wg.Done()
		udpOut, _ = runCmdWithTimeout(4*time.Second, "lsof", "-nP", "-iUDP", "-F", "pcn")
	}()
	wg.Wait()

	return MergeAndSortPortBindings(
		ParseDarwinLsofPorts("tcp", string(tcpOut)),
		ParseDarwinLsofPorts("udp", string(udpOut)),
	)
}

func collectDarwinSensors() []protocol.SensorReading {
	out, err := runCmdWithTimeout(3*time.Second, "ioreg", "-r", "-c", "AppleSmartBattery", "-w", "0")
	if err != nil || len(out) == 0 {
		return nil
	}
	return ParseDarwinBatterySensors(string(out))
}
