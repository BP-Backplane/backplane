package topology

import (
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestComputeGraphHashStableAndDistinct(t *testing.T) {
	g1 := BuildNodeGraph("node-h", HardwareSnapshot{CPUSockets: []int{0}})
	g2 := BuildNodeGraph("node-h", HardwareSnapshot{CPUSockets: []int{0}})
	h1 := computeGraphHash(&g1)
	h2 := computeGraphHash(&g2)
	if h1 == "" || h1 != h2 {
		t.Fatalf("expected stable non-empty hash, got %q vs %q", h1, h2)
	}
	g3 := BuildNodeGraph("node-h", HardwareSnapshot{CPUSockets: []int{0, 1}})
	if h3 := computeGraphHash(&g3); h3 == h1 {
		t.Fatalf("expected different hash for different topology")
	}
}

func TestInvalidateTopologyCacheRunnable(t *testing.T) {
	// Cache invalidation just clears the package-level cache; ensure it is callable and
	// does not deadlock repeated calls.
	InvalidateTopologyCache()
	InvalidateTopologyCache()
}

func TestBuildNodeGraphNVSwitchGPULinksAndFabric(t *testing.T) {
	snap := HardwareSnapshot{
		Host:         protocol.HostSummary{Hostname: "h100"},
		CPUSockets:   []int{0},
		NUMAToSocket: map[int]int{0: 0},
		PCIDevices: []PCIDevice{
			{
				BDF: "0000:05:00.0", VendorID: "0x10de", DeviceID: "0x22a3",
				Class: "0x068000", VendorName: "NVIDIA", DeviceName: "NVSwitch",
				NUMANode: 0,
			},
			{
				BDF: "0000:34:00.0", VendorID: "0x10de", DeviceID: "0x1db5",
				Class: "0x030200", VendorName: "NVIDIA", DeviceName: "Tesla V100-SXM2-32GB",
				NUMANode: 0, CurrentSpeed: "16.0 GT/s", CurrentWidth: 16,
			},
			{
				BDF: "0000:35:00.0", VendorID: "0x10de", DeviceID: "0x1db5",
				Class: "0x030200", VendorName: "NVIDIA", DeviceName: "Tesla V100-SXM2-32GB",
				NUMANode: 0, CurrentSpeed: "16.0 GT/s", CurrentWidth: 16,
			},
			{
				BDF: "0000:4b:00.0", Class: "0x010700", DeviceName: "MegaRAID", NUMANode: 0,
			},
		},
		GPUMetrics: []protocol.GPUDynamicMetric{
			{Index: 0, BDF: "0000:34:00.0", Vendor: "nvidia", Name: "Tesla V100-SXM2-32GB", DriverVersion: "550.90"},
			{Index: 1, BDF: "0000:35:00.0", Vendor: "nvidia", TempC: 61},
		},
		GPULinks: []GPUTopoLink{
			{Vendor: "nvidia", FromIndex: 0, ToIndex: 1, LinkType: "NV2", SpeedGbps: 200, LaneMode: 2},
			{Vendor: "nvidia", FromIndex: 0, ToIndex: 7, LinkType: "NV2"}, // dangling peer, ignored
		},
		Disks: []DiskDevice{
			{Name: "sda", Size: "1.8T", Transport: "sas", ControllerBDF: "0000:4b:00.0"},
			{Name: "nvme0n1", Size: "3.5T", ControllerBDF: "0000:99:00.0"}, // controller absent -> host parent
		},
		NICs: []PhysicalNIC{
			{Name: "eth0", OperState: "up", SpeedMbps: 25000, PCIBDF: "0000:de:00.0"},
		},
		LLDPNeighbors: []LLDPNeighbor{
			{LocalIface: "eth0", ChassisID: "aa:bb:cc:dd:ee:ff", SysName: "Leaf-SW", PortID: "Eth1/1"},
		},
		IBPorts: []IBPort{
			{HCA: "mlx5_0", Port: 1, State: "ACTIVE", LinkLayer: "InfiniBand", SMLID: "1", Rate: "200 Gbps (SDR)"},
			{HCA: "mlx5_1", Port: 1, State: "DOWN", LinkLayer: "InfiniBand"},
		},
		ARPNeighbors: []ARPNeighbor{{IP: "10.0.0.1", MAC: "aa:bb:cc:dd:ee:01", Iface: "eth0"}},
		RAIDArrays:   []protocol.RAIDArray{{Device: "/dev/md0", Kind: "mdadm", Level: "raid1"}},
	}

	g := BuildNodeGraph("node-h100", snap)
	if err := g.Validate(); err != nil {
		t.Fatalf("invalid graph: %v", err)
	}

	nodesByID := make(map[string]graph.Node)
	for _, n := range g.Nodes {
		nodesByID[n.ID] = n
	}
	if _, ok := nodesByID["node-h100:nvswitch:0000:05:00.0"]; !ok {
		t.Fatalf("expected NVSwitch node")
	}
	if _, ok := nodesByID["switch:ib-fabric:1"]; !ok {
		t.Fatalf("expected IB fabric switch node")
	}
	if _, ok := nodesByID["switch:aa:bb:cc:dd:ee:ff"]; !ok {
		t.Fatalf("expected LLDP switch node")
	}

	var peerEdge, ibEdge, lldpEdge, ctrlDiskEdge, hostDiskEdge bool
	for _, e := range g.Edges {
		switch {
		case e.Relation == graph.RelPeerLink && e.From == "node-h100:gpu:0000:34:00.0" && e.To == "node-h100:gpu:0000:35:00.0":
			peerEdge = true
		case e.To == "switch:ib-fabric:1":
			ibEdge = true
		case e.Relation == graph.RelConnectsTo && e.From == "node-h100:nic:eth0":
			lldpEdge = true
		case e.From == "node-h100:storage:0000:4b:00.0" && e.To == "node-h100:drive:sda":
			ctrlDiskEdge = true
		case e.From == "node-h100" && e.To == "node-h100:drive:nvme0n1":
			hostDiskEdge = true
		}
	}
	if !peerEdge || !ibEdge || !lldpEdge || !ctrlDiskEdge || !hostDiskEdge {
		t.Fatalf("missing edges: peer=%v ib=%v lldp=%v ctrlDisk=%v hostDisk=%v", peerEdge, ibEdge, lldpEdge, ctrlDiskEdge, hostDiskEdge)
	}

	// GPU node should carry enrichment metadata from GPUMetrics.
	gpu0 := nodesByID["node-h100:gpu:0000:34:00.0"]
	if gpu0.Metadata["driver_version"] != "550.90" || gpu0.Metadata["vendor"] != "nvidia" || gpu0.Name != "Tesla V100-SXM2-32GB" {
		t.Fatalf("unexpected GPU metadata: %+v", gpu0.Metadata)
	}
	// DIMM node
	snap.DIMMSlots = []DIMMSlot{{Locator: "A1", Size: "16 GB", Type: "DDR4", Populated: true, Manufacturer: "NO DIMM", MemoryTechnology: "DRAM"}}
	g2 := BuildNodeGraph("node-dimm", snap)
	var dimmOK bool
	for _, n := range g2.Nodes {
		if n.Kind == graph.KindDIMMSlot && n.Metadata["memory_technology"] == "DRAM" && n.Status == graph.StatusOnline {
			dimmOK = true
		}
	}
	if !dimmOK {
		t.Fatalf("expected populated DIMM node with metadata")
	}
}
