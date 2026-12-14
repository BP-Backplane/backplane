package topology

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const slowTopologyCacheTTL = 2 * time.Minute

type cachedSlowTopology struct {
	collectedAt   time.Time
	cpuSockets    []int
	numaToSocket  map[int]int
	pciDevices    []PCIDevice
	pcieSlots     []PCIeSlot
	dimmSlots     []DIMMSlot
	disks         []DiskDevice
	lldpNeighbors []LLDPNeighbor
	ibPorts       []IBPort
	arpNeighbors  []ARPNeighbor
	raidArrays    []protocol.RAIDArray
}

var (
	slowTopoMu    sync.Mutex
	slowTopoCache cachedSlowTopology
)

// InvalidateTopologyCache clears cached static/slow hardware discovery so the next snapshot re-scans everything.
func InvalidateTopologyCache() {
	slowTopoMu.Lock()
	slowTopoCache = cachedSlowTopology{}
	slowTopoMu.Unlock()
}

func runCmdWithTimeout(timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd.Output()
}

// AppleSoCProfile captures unified SoC packaging details for integrated platforms such as Apple Silicon.
type AppleSoCProfile struct {
	ChipName            string `json:"chip_name"`
	Architecture        string `json:"architecture"`
	TotalCores          int    `json:"total_cores,omitempty"`
	PerformanceCores    int    `json:"performance_cores,omitempty"`
	EfficiencyCores     int    `json:"efficiency_cores,omitempty"`
	GPUName             string `json:"gpu_name,omitempty"`
	GPUCores            int    `json:"gpu_cores,omitempty"`
	MetalVersion        string `json:"metal_version,omitempty"`
	UnifiedMemorySize   string `json:"unified_memory_size,omitempty"`
	UnifiedMemoryType   string `json:"unified_memory_type,omitempty"`
	UnifiedMemoryVendor string `json:"unified_memory_vendor,omitempty"`
	StorageController   string `json:"storage_controller,omitempty"`
}

// HardwareSnapshot aggregates raw discovered subsystems before graph projection.
type HardwareSnapshot struct {
	Host                protocol.HostSummary
	SoC                 *AppleSoCProfile
	CPUSockets          []int
	NUMAToSocket        map[int]int
	PCIDevices          []PCIDevice
	PCIeSlots           []PCIeSlot
	DIMMSlots           []DIMMSlot
	GPUMetrics          []protocol.GPUDynamicMetric
	GPULinks            []GPUTopoLink
	Disks               []DiskDevice
	NICs                []PhysicalNIC
	Ports               []protocol.PortBinding
	Guests              []GuestInstance
	Sensors             []protocol.SensorReading
	KernelAlert         []string
	LLDPNeighbors       []LLDPNeighbor
	IBPorts             []IBPort
	ARPNeighbors        []ARPNeighbor
	RAIDArrays          []protocol.RAIDArray
	SystemdServiceCount int
}

// CollectNodeSnapshot gathers full single-node hardware, sensor, port, and virtualization topology.
func CollectNodeSnapshot(nodeID string, host protocol.HostSummary) protocol.NodeTopologyReport {
	snap := HardwareSnapshot{
		Host:       host,
		CPUSockets: []int{0},
	}

	populateSnapshotPlatform(&snap)

	g := BuildNodeGraph(nodeID, snap)
	return protocol.NodeTopologyReport{
		NodeID:              nodeID,
		CollectedAt:         time.Now().UTC().Unix(),
		TopologyHash:        computeGraphHash(&g),
		Graph:               g,
		Sensors:             snap.Sensors,
		ListeningPorts:      snap.Ports,
		SystemdServiceCount: snap.SystemdServiceCount,
		GPUMetrics:          snap.GPUMetrics,
		KernelAlerts:        snap.KernelAlert,
		RAIDArrays:          snap.RAIDArrays,
	}
}

// BuildNodeGraph constructs a validated single-node hardware and virtualization TopologyGraph.
func BuildNodeGraph(nodeID string, snap HardwareSnapshot) graph.TopologyGraph {
	hostKind := graph.KindHost
	if snap.Host.Virtualization.Platform == "pve" || snap.Host.Virtualization.Platform == "libvirt" {
		hostKind = graph.KindHypervisor
	}

	hostMeta := map[string]any{
		"os":        snap.Host.OSPretty,
		"arch":      snap.Host.Arch,
		"cpu_cores": snap.Host.CPUCores,
		"cpu_model": snap.Host.CPUModel,
		"dmi":       snap.Host.DMI,
	}
	if len(snap.ARPNeighbors) > 0 {
		limit := len(snap.ARPNeighbors)
		if limit > 64 {
			limit = 64
		}
		hostMeta["arp_neighbors"] = snap.ARPNeighbors[:limit]
	}
	if len(snap.IBPorts) > 0 {
		hostMeta["ib_ports"] = snap.IBPorts
	}
	if snap.Host.BMC.IP != "" || snap.Host.BMC.MAC != "" {
		hostMeta["bmc"] = snap.Host.BMC
	}
	if snap.SoC != nil {
		hostMeta["architecture_mode"] = snap.SoC.Architecture
		hostMeta["soc"] = snap.SoC
	}

	g := graph.TopologyGraph{
		Nodes: []graph.Node{{
			ID:       nodeID,
			Kind:     hostKind,
			Name:     snap.Host.Hostname,
			Status:   graph.StatusOnline,
			Metadata: hostMeta,
		}},
		Edges: []graph.Edge{},
	}

	socketNodeID := make(map[int]string, len(snap.CPUSockets))
	for idx, sockID := range snap.CPUSockets {
		id := fmt.Sprintf("%s:cpu:%d", nodeID, idx)
		socketNodeID[sockID] = id
		sockName := fmt.Sprintf("CPU%d", idx)
		sockMeta := map[string]any{
			"socket_index":        idx,
			"physical_package_id": sockID,
			"model":               snap.Host.CPUModel,
			"cores":               snap.Host.CPUCores,
		}
		if snap.SoC != nil && idx == 0 {
			if snap.SoC.ChipName != "" {
				sockName = snap.SoC.ChipName
			}
			sockMeta["is_soc"] = true
			sockMeta["architecture_mode"] = snap.SoC.Architecture
			sockMeta["soc"] = snap.SoC
		}
		g.Nodes = append(g.Nodes, graph.Node{
			ID:       id,
			Kind:     graph.KindCPUSocket,
			Name:     sockName,
			Status:   graph.StatusOnline,
			Metadata: sockMeta,
		})
		g.Edges = append(g.Edges, graph.Edge{
			ID:       fmt.Sprintf("e:%s->%s", nodeID, id),
			From:     nodeID,
			To:       id,
			Relation: graph.RelContains,
		})
	}

	parentForNUMA := func(numa int) string {
		if numa >= 0 {
			if sockID, ok := snap.NUMAToSocket[numa]; ok {
				if id, ok2 := socketNodeID[sockID]; ok2 {
					return id
				}
			}
			if id, ok := socketNodeID[numa]; ok {
				return id
			}
		}
		// Only assign to the single CPU socket when the machine is 1S; on multi-socket hosts,
		// devices without NUMA affinity attach to the host rather than fabricating CPU 0 ownership.
		if len(snap.CPUSockets) == 1 {
			return socketNodeID[snap.CPUSockets[0]]
		}
		return nodeID
	}

	// Build physical PCIe slot nodes from SMBIOS Type 9.
	slotNodeByDesignation := make(map[string]string, len(snap.PCIeSlots))
	pciByBDF := make(map[string]PCIDevice, len(snap.PCIDevices))
	for _, d := range snap.PCIDevices {
		pciByBDF[d.BDF] = d
	}

	for i, slot := range snap.PCIeSlots {
		slotID := fmt.Sprintf("%s:pcie-slot:%d", nodeID, i)
		slotNodeByDesignation[slot.Designation] = slotID
		parentID := nodeID
		if dev, ok := pciByBDF[slot.BusAddress]; ok && dev.NUMANode >= 0 {
			parentID = parentForNUMA(dev.NUMANode)
		}
		g.Nodes = append(g.Nodes, graph.Node{
			ID:     slotID,
			Kind:   graph.KindPCIeSlot,
			Name:   slot.Designation,
			Status: graph.StatusOnline,
			Metadata: map[string]any{
				"slot_type":      slot.SlotType,
				"width":          slot.DataBusWidth,
				"usage":          slot.CurrentUsage,
				"bus_address":    slot.BusAddress,
				"smbios_slot_id": slot.ID,
			},
		})
		g.Edges = append(g.Edges, graph.Edge{
			ID:       fmt.Sprintf("e:%s->%s", parentID, slotID),
			From:     parentID,
			To:       slotID,
			Relation: graph.RelContains,
		})
	}

	switchNodeByBDF := make(map[string]string)
	ensureSwitchForDevice := func(dev PCIDevice) string {
		for i := len(dev.AncestorBDFs) - 1; i >= 0; i-- {
			ancBDF := dev.AncestorBDFs[i]
			swDev, ok := pciByBDF[ancBDF]
			if !ok || !IsPCIeSwitchBridge(swDev) {
				continue
			}
			if swID, exists := switchNodeByBDF[swDev.BDF]; exists {
				return swID
			}
			swID := fmt.Sprintf("%s:pcie-switch:%s", nodeID, swDev.BDF)
			switchNodeByBDF[swDev.BDF] = swID
			g.Nodes = append(g.Nodes, graph.Node{
				ID:     swID,
				Kind:   graph.KindPCIeSwitch,
				Name:   ShortSwitchName(swDev),
				Status: graph.StatusOnline,
				Metadata: map[string]any{
					"bdf":           swDev.BDF,
					"vendor_id":     swDev.VendorID,
					"device_id":     swDev.DeviceID,
					"vendor_name":   swDev.VendorName,
					"device_name":   swDev.DeviceName,
					"numa_node":     swDev.NUMANode,
					"current_speed": swDev.CurrentSpeed,
					"current_width": swDev.CurrentWidth,
					"max_gbps":      CalculatePCIeMaxGBps(swDev.CurrentSpeed, swDev.CurrentWidth),
				},
			})
			parentID := parentForNUMA(swDev.NUMANode)
			g.Edges = append(g.Edges, graph.Edge{
				ID:       fmt.Sprintf("e:%s->%s", parentID, swID),
				From:     parentID,
				To:       swID,
				Relation: graph.RelContains,
				Metadata: map[string]any{
					"bdf":      swDev.BDF,
					"link":     fmt.Sprintf("%s x%d", swDev.CurrentSpeed, swDev.CurrentWidth),
					"max_gbps": CalculatePCIeMaxGBps(swDev.CurrentSpeed, swDev.CurrentWidth),
				},
			})
			return swID
		}
		return ""
	}

	attachToSlotOrCPU := func(dev PCIDevice, childID string) {
		switchID := ensureSwitchForDevice(dev)
		if switchID != "" {
			g.Edges = append(g.Edges, graph.Edge{
				ID:       fmt.Sprintf("e:%s->%s", switchID, childID),
				From:     switchID,
				To:       childID,
				Relation: graph.RelContains,
				Metadata: map[string]any{
					"bdf":      dev.BDF,
					"link":     fmt.Sprintf("%s x%d", dev.CurrentSpeed, dev.CurrentWidth),
					"max_gbps": CalculatePCIeMaxGBps(dev.CurrentSpeed, dev.CurrentWidth),
				},
			})
		}

		if matched := MatchSlotForDevice(dev, snap.PCIeSlots); matched != nil {
			if slotNodeID, ok := slotNodeByDesignation[matched.Designation]; ok {
				g.Edges = append(g.Edges, graph.Edge{
					ID:       fmt.Sprintf("e:%s->%s", childID, slotNodeID),
					From:     childID,
					To:       slotNodeID,
					Relation: graph.RelMountedOn,
					Metadata: map[string]any{
						"bdf":        dev.BDF,
						"silkscreen": matched.Designation,
						"link":       fmt.Sprintf("%s x%d", dev.CurrentSpeed, dev.CurrentWidth),
						"max_gbps":   CalculatePCIeMaxGBps(dev.CurrentSpeed, dev.CurrentWidth),
					},
				})
				return
			}
		}
		if switchID != "" {
			return
		}
		parentID := parentForNUMA(dev.NUMANode)
		g.Edges = append(g.Edges, graph.Edge{
			ID:       fmt.Sprintf("e:%s->%s", parentID, childID),
			From:     parentID,
			To:       childID,
			Relation: graph.RelContains,
			Metadata: map[string]any{
				"bdf":      dev.BDF,
				"link":     fmt.Sprintf("%s x%d", dev.CurrentSpeed, dev.CurrentWidth),
				"max_gbps": CalculatePCIeMaxGBps(dev.CurrentSpeed, dev.CurrentWidth),
			},
		})
	}

	// Add DIMM slots.
	for i, dimm := range snap.DIMMSlots {
		dimmID := fmt.Sprintf("%s:dimm:%d", nodeID, i)
		status := graph.StatusOnline
		if !dimm.Populated {
			status = graph.StatusUnknown
		}
		dimmMeta := map[string]any{
			"size":             dimm.Size,
			"type":             dimm.Type,
			"speed":            dimm.Speed,
			"configured_speed": dimm.ConfiguredSpeed,
			"populated":        dimm.Populated,
		}
		if dimm.Manufacturer != "" && dimm.Manufacturer != "NO DIMM" {
			dimmMeta["manufacturer"] = dimm.Manufacturer
		}
		if dimm.PartNumber != "" && dimm.PartNumber != "NO DIMM" {
			dimmMeta["part_number"] = dimm.PartNumber
		}
		if dimm.SerialNumber != "" && dimm.SerialNumber != "NO DIMM" {
			dimmMeta["serial_number"] = dimm.SerialNumber
		}
		if dimm.MemoryTechnology != "" {
			dimmMeta["memory_technology"] = dimm.MemoryTechnology
		}
		if dimm.NonVolatileSize != "" && dimm.NonVolatileSize != "None" {
			dimmMeta["non_volatile_size"] = dimm.NonVolatileSize
		}
		if dimm.VolatileSize != "" && dimm.VolatileSize != "None" {
			dimmMeta["volatile_size"] = dimm.VolatileSize
		}
		if dimm.OperatingMode != "" {
			dimmMeta["operating_mode"] = dimm.OperatingMode
		}
		if dimm.IsPMem {
			dimmMeta["is_pmem"] = true
		}
		g.Nodes = append(g.Nodes, graph.Node{
			ID:       dimmID,
			Kind:     graph.KindDIMMSlot,
			Name:     dimm.Locator,
			Status:   status,
			Metadata: dimmMeta,
		})
		g.Edges = append(g.Edges, graph.Edge{
			ID:       fmt.Sprintf("e:%s->%s", nodeID, dimmID),
			From:     nodeID,
			To:       dimmID,
			Relation: graph.RelContains,
		})
	}

	// Index NVIDIA metrics by BDF for enrichment.
	nvByBDF := make(map[string]protocol.GPUDynamicMetric, len(snap.GPUMetrics))
	gpuNodeByIndex := make(map[string]string, len(snap.GPUMetrics))
	for _, gm := range snap.GPUMetrics {
		nvByBDF[gm.BDF] = gm
	}

	// Add GPUs / compute accelerators and storage controllers from PCIe bus.
	storageCtrlNodeByBDF := make(map[string]string)
	nicNodeByBDF := make(map[string]string)

	for _, dev := range snap.PCIDevices {
		if IsNVSwitchPCI(dev) {
			nvswID := fmt.Sprintf("%s:nvswitch:%s", nodeID, dev.BDF)
			name := strings.TrimSpace(dev.DeviceName)
			if name == "" {
				name = fmt.Sprintf("NVSwitch %s", dev.BDF)
			}
			g.Nodes = append(g.Nodes, graph.Node{
				ID:     nvswID,
				Kind:   graph.KindNVSwitch,
				Name:   name,
				Status: graph.StatusOnline,
				Metadata: map[string]any{
					"bdf":       dev.BDF,
					"vendor_id": dev.VendorID,
					"device_id": dev.DeviceID,
					"driver":    dev.Driver,
					"numa_node": dev.NUMANode,
				},
			})
			parentID := parentForNUMA(dev.NUMANode)
			g.Edges = append(g.Edges, graph.Edge{
				ID:       fmt.Sprintf("e:%s->%s", parentID, nvswID),
				From:     parentID,
				To:       nvswID,
				Relation: graph.RelContains,
			})
			continue
		}

		isAccel, isBMCVGA := IsAcceleratorPCI(dev)
		if isAccel && !isBMCVGA {
			gpuID := fmt.Sprintf("%s:gpu:%s", nodeID, dev.BDF)
			name := strings.TrimSpace(dev.VendorName + " " + dev.DeviceName)
			if name == "" {
				name = fmt.Sprintf("Accelerator [%s:%s]", dev.VendorID, dev.DeviceID)
			}
			meta := map[string]any{
				"bdf":           dev.BDF,
				"vendor_id":     dev.VendorID,
				"device_id":     dev.DeviceID,
				"driver":        dev.Driver,
				"numa_node":     dev.NUMANode,
				"current_speed": dev.CurrentSpeed,
				"current_width": dev.CurrentWidth,
				"max_speed":     dev.MaxSpeed,
				"max_width":     dev.MaxWidth,
			}
			if dev.Driver != "" {
				meta["driver_version"] = readTrimmed("/sys/module/" + dev.Driver + "/version")
			}
			if gm, ok := nvByBDF[dev.BDF]; ok {
				if gm.Name != "" {
					name = gm.Name
				}
				if gm.DriverVersion != "" {
					meta["driver_version"] = gm.DriverVersion
				}
				meta["vendor"] = gm.Vendor
				meta["gpu_index"] = gm.Index
				meta["vbios"] = gm.VBIOS
				meta["util_gpu_pct"] = gm.UtilGPU
				meta["util_mem_pct"] = gm.UtilMem
				meta["mem_used_mb"] = gm.MemUsedMB
				meta["mem_total_mb"] = gm.MemTotalMB
				meta["temp_c"] = gm.TempC
				meta["power_w"] = gm.PowerW
				meta["power_limit_w"] = gm.PowerLimitW
				meta["ecc_corrected"] = gm.ECCCorrected
				meta["ecc_uncorrected"] = gm.ECCUncorrected
				if gm.HCCS != nil {
					meta["hccs_health"] = gm.HCCS.HealthStatus
					meta["hccs_links"] = fmt.Sprintf("%d/%d", gm.HCCS.ActiveLinks, gm.HCCS.TotalLinks)
					if gm.HCCS.TotalSpeedGbps > 0 {
						meta["hccs_speed_gbps"] = gm.HCCS.TotalSpeedGbps
					}
				}
				gpuNodeByIndex[gpuIndexKey(gm.Vendor, gm.Index)] = gpuID
			}
			g.Nodes = append(g.Nodes, graph.Node{
				ID:       gpuID,
				Kind:     graph.KindGPU,
				Name:     name,
				Status:   graph.StatusOnline,
				Metadata: meta,
			})
			attachToSlotOrCPU(dev, gpuID)
			continue
		}

		if strings.HasPrefix(strings.ToLower(dev.Class), "0x01") {
			ctrlID := fmt.Sprintf("%s:storage:%s", nodeID, dev.BDF)
			name := strings.TrimSpace(dev.DeviceName)
			if name == "" {
				name = fmt.Sprintf("Storage Controller %s", dev.BDF)
			}
			storageCtrlNodeByBDF[dev.BDF] = ctrlID
			g.Nodes = append(g.Nodes, graph.Node{
				ID:     ctrlID,
				Kind:   graph.KindStorageController,
				Name:   name,
				Status: graph.StatusOnline,
				Metadata: map[string]any{
					"bdf":       dev.BDF,
					"class":     dev.ClassName,
					"driver":    dev.Driver,
					"numa_node": dev.NUMANode,
				},
			})
			attachToSlotOrCPU(dev, ctrlID)
		}
	}

	// Add peer NVLink / HCCS / MetaXLink / xGMI / PCIe P2P edges between GPUs of the same vendor.
	for _, link := range snap.GPULinks {
		fromID, ok1 := gpuNodeByIndex[gpuIndexKey(link.Vendor, link.FromIndex)]
		toID, ok2 := gpuNodeByIndex[gpuIndexKey(link.Vendor, link.ToIndex)]
		if !ok1 || !ok2 {
			continue
		}
		edgeMeta := map[string]any{"link_type": link.LinkType, "vendor": link.Vendor}
		if link.SpeedGbps > 0 {
			edgeMeta["speed_gbps"] = link.SpeedGbps
		}
		if link.LaneMode > 0 {
			edgeMeta["lane_mode"] = link.LaneMode
		}
		g.Edges = append(g.Edges, graph.Edge{
			ID:       fmt.Sprintf("e:peer:%s<->%s", fromID, toID),
			From:     fromID,
			To:       toID,
			Relation: graph.RelPeerLink,
			Metadata: edgeMeta,
		})
	}

	// Add Physical NICs and LLDP / IB fabric connections.
	lldpByIface := make(map[string]LLDPNeighbor, len(snap.LLDPNeighbors))
	for _, n := range snap.LLDPNeighbors {
		lldpByIface[n.LocalIface] = n
	}
	emittedSwitches := make(map[string]struct{})

	for _, nic := range snap.NICs {
		nicID := fmt.Sprintf("%s:nic:%s", nodeID, nic.Name)
		nicNodeByBDF[nic.PCIBDF] = nicID
		status := graph.StatusOffline
		if nic.OperState == "up" {
			status = graph.StatusOnline
		}
		nicMeta := map[string]any{
			"mac":        nic.MAC,
			"speed_mbps": nic.SpeedMbps,
			"oper_state": nic.OperState,
			"bridge":     nic.Bridge,
			"pci_bdf":    nic.PCIBDF,
		}
		if lldp, ok := lldpByIface[nic.Name]; ok {
			nicMeta["lldp_switch"] = lldp.SysName
			nicMeta["lldp_port"] = lldp.PortID
		}
		g.Nodes = append(g.Nodes, graph.Node{
			ID:       nicID,
			Kind:     graph.KindNIC,
			Name:     nic.Name,
			Status:   status,
			Metadata: nicMeta,
		})
		if dev, ok := pciByBDF[nic.PCIBDF]; ok {
			attachToSlotOrCPU(dev, nicID)
		} else {
			nicParent := nodeID
			if snap.SoC != nil && len(snap.CPUSockets) == 1 {
				if socID, ok := socketNodeID[snap.CPUSockets[0]]; ok {
					nicParent = socID
				}
			}
			g.Edges = append(g.Edges, graph.Edge{
				ID:       fmt.Sprintf("e:%s->%s", nicParent, nicID),
				From:     nicParent,
				To:       nicID,
				Relation: graph.RelContains,
			})
		}

		if lldp, ok := lldpByIface[nic.Name]; ok {
			swKey := lldp.ChassisID
			if swKey == "" {
				swKey = lldp.SysName
			}
			swID := "switch:" + strings.ToLower(strings.ReplaceAll(swKey, " ", "_"))
			if _, exists := emittedSwitches[swID]; !exists {
				emittedSwitches[swID] = struct{}{}
				swName := lldp.SysName
				if swName == "" {
					swName = lldp.ChassisID
				}
				g.Nodes = append(g.Nodes, graph.Node{
					ID:     swID,
					Kind:   graph.KindSwitch,
					Name:   swName,
					Status: graph.StatusOnline,
					Metadata: map[string]any{
						"chassis_id": lldp.ChassisID,
						"mgmt_ip":    lldp.MgmtIP,
						"source":     "lldp",
					},
				})
			}
			g.Edges = append(g.Edges, graph.Edge{
				ID:       fmt.Sprintf("e:lldp:%s->%s", nicID, swID),
				From:     nicID,
				To:       swID,
				Relation: graph.RelConnectsTo,
				Metadata: map[string]any{
					"local_iface": nic.Name,
					"remote_port": lldp.PortID,
					"remote_desc": lldp.PortDesc,
					"speed_mbps":  nic.SpeedMbps,
					"link_layer":  "ethernet",
				},
			})
		}
	}

	for _, ib := range snap.IBPorts {
		if !strings.EqualFold(ib.LinkLayer, "InfiniBand") || !strings.EqualFold(ib.State, "ACTIVE") {
			continue
		}
		smKey := ib.SMLID
		if smKey == "" {
			smKey = "default"
		}
		swID := "switch:ib-fabric:" + strings.ToLower(smKey)
		if _, exists := emittedSwitches[swID]; !exists {
			emittedSwitches[swID] = struct{}{}
			g.Nodes = append(g.Nodes, graph.Node{
				ID:     swID,
				Kind:   graph.KindSwitch,
				Name:   fmt.Sprintf("InfiniBand Fabric (SM %s)", smKey),
				Status: graph.StatusOnline,
				Metadata: map[string]any{
					"sm_lid":     ib.SMLID,
					"link_layer": "InfiniBand",
					"source":     "infiniband",
				},
			})
		}
		g.Edges = append(g.Edges, graph.Edge{
			ID:       fmt.Sprintf("e:ib:%s:%s:%d->%s", nodeID, ib.HCA, ib.Port, swID),
			From:     nodeID,
			To:       swID,
			Relation: graph.RelConnectsTo,
			Metadata: map[string]any{
				"hca":        ib.HCA,
				"port":       ib.Port,
				"rate":       ib.Rate,
				"lid":        ib.LID,
				"link_layer": "InfiniBand",
			},
		})
	}

	// Add physical disks linked under their PCIe storage controller (or SoC fabric on unified chips).
	for _, disk := range snap.Disks {
		diskID := fmt.Sprintf("%s:drive:%s", nodeID, disk.Name)
		parentID := nodeID
		if ctrlID, ok := storageCtrlNodeByBDF[disk.ControllerBDF]; ok {
			parentID = ctrlID
		} else if snap.SoC != nil && len(snap.CPUSockets) == 1 {
			if socID, ok := socketNodeID[snap.CPUSockets[0]]; ok {
				parentID = socID
			}
		}
		g.Nodes = append(g.Nodes, graph.Node{
			ID:     diskID,
			Kind:   graph.KindDrive,
			Name:   disk.Name,
			Status: graph.StatusOnline,
			Metadata: map[string]any{
				"size":           disk.Size,
				"model":          disk.Model,
				"serial":         disk.Serial,
				"transport":      disk.Transport,
				"controller_bdf": disk.ControllerBDF,
			},
		})
		g.Edges = append(g.Edges, graph.Edge{
			ID:       fmt.Sprintf("e:%s->%s", parentID, diskID),
			From:     parentID,
			To:       diskID,
			Relation: graph.RelContains,
		})
	}

	// Add hypervisor guests (VMs / LXC containers).
	for _, guest := range snap.Guests {
		guestID := fmt.Sprintf("%s:%s:%s", nodeID, strings.ToLower(string(guest.Kind)), guest.VMID)
		status := graph.StatusOffline
		if guest.Status == "running" {
			status = graph.StatusOnline
		}
		guestMeta := map[string]any{
			"vmid":        guest.VMID,
			"mem_mb":      guest.MemMB,
			"bootdisk_gb": guest.BootDiskGB,
			"pid":         guest.PID,
		}
		if len(guest.MACs) > 0 {
			guestMeta["macs"] = guest.MACs
		}
		g.Nodes = append(g.Nodes, graph.Node{
			ID:       guestID,
			Kind:     guest.Kind,
			Name:     guest.Name,
			Status:   status,
			Metadata: guestMeta,
		})
		g.Edges = append(g.Edges, graph.Edge{
			ID:       fmt.Sprintf("e:%s->%s", nodeID, guestID),
			From:     nodeID,
			To:       guestID,
			Relation: graph.RelContains,
		})
	}

	return g
}

func gpuIndexKey(vendor string, index int) string {
	return vendor + "#" + strconv.Itoa(index)
}

func computeGraphHash(g *graph.TopologyGraph) string {
	type sig struct {
		Nodes []string `json:"n"`
		Edges []string `json:"e"`
	}
	s := sig{
		Nodes: make([]string, 0, len(g.Nodes)),
		Edges: make([]string, 0, len(g.Edges)),
	}
	for _, n := range g.Nodes {
		s.Nodes = append(s.Nodes, fmt.Sprintf("%s|%s|%s|%s", n.ID, n.Kind, n.Name, n.Status))
	}
	for _, e := range g.Edges {
		s.Edges = append(s.Edges, fmt.Sprintf("%s|%s|%s|%s", e.ID, e.From, e.To, e.Relation))
	}
	sort.Strings(s.Nodes)
	sort.Strings(s.Edges)
	raw, _ := json.Marshal(s)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:12])
}
