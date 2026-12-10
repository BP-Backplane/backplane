package topology

import (
	"testing"

	"github.com/BP-Backplane/backplane/pkg/graph"
	"github.com/BP-Backplane/backplane/pkg/protocol"
)

func TestParseDMISlotsAndBridgeMatching(t *testing.T) {
	dmiOut := `Handle 0x0024, DMI type 9, 17 bytes
System Slot Information
	Designation: CPU0_PE1_PCIE1
	Type: x16 PCI Express 3 x16
	Current Usage: In Use
	Length: Long
	ID: 110
	Bus Address: 0000:33:00.0

Handle 0x0901, DMI type 9, 17 bytes
System Slot Information
	Designation: PCIe Slot 2
	Type: PCI Express 3 x16
	Current Usage: Available
`
	slots := ParseDMISlots(dmiOut)
	if len(slots) != 2 {
		t.Fatalf("expected 2 slots, got %d", len(slots))
	}
	if slots[0].Designation != "CPU0_PE1_PCIE1" || slots[0].BusAddress != "0000:33:00.0" {
		t.Fatalf("unexpected slot[0]: %+v", slots[0])
	}

	// Device sits behind bridge 0000:33:00.0
	dev := PCIDevice{
		BDF:          "0000:34:00.0",
		AncestorBDFs: []string{"0000:33:00.0"},
	}
	matched := MatchSlotForDevice(dev, slots)
	if matched == nil || matched.Designation != "CPU0_PE1_PCIE1" {
		t.Fatalf("expected ancestor slot match CPU0_PE1_PCIE1, got %+v", matched)
	}
}

func TestParseDMIDIMMs(t *testing.T) {
	dimmOut := `Handle 0x1100, DMI type 17, 40 bytes
Memory Device
	Size: 16 GB
	Locator: A1
	Bank Locator: Not Specified
	Type: DDR4
	Speed: 2400 MT/s
	Configured Memory Speed: 1866 MT/s

Memory Device
	Size: No Module Installed
	Locator: A2
	Type: Unknown
`
	dimms := ParseDMIDIMMs(dimmOut)
	if len(dimms) != 2 {
		t.Fatalf("expected 2 DIMMs, got %d", len(dimms))
	}
	if !dimms[0].Populated || dimms[0].Locator != "A1" || dimms[0].ConfiguredSpeed != "1866 MT/s" {
		t.Fatalf("unexpected populated DIMM: %+v", dimms[0])
	}
	if dimms[1].Populated || dimms[1].Locator != "A2" {
		t.Fatalf("unexpected empty DIMM: %+v", dimms[1])
	}
}

func TestParseNvidiaSMIAndTopo(t *testing.T) {
	queryOut := `0, 00000000:1C:00.0, Tesla V100-SXM2-32GB, 88.00.80.00.01, 42, 15, 32470, 32768, 36, 56.99, 300.00, 0, 0, 550.90
1, 00000000:1D:00.0, Tesla V100-SXM2-32GB, 88.00.80.00.01, 0, 0, 100, 32768, 34, 53.56, 300.00, 2, 0, 550.90`

	gpus := ParseNvidiaSMIQuery(queryOut)
	if len(gpus) != 2 {
		t.Fatalf("expected 2 GPUs, got %d", len(gpus))
	}
	if gpus[0].BDF != "0000:1c:00.0" || gpus[0].UtilGPU != 42 || gpus[1].ECCCorrected != 2 || gpus[0].DriverVersion != "550.90" {
		t.Fatalf("unexpected parsed GPUs: %+v", gpus)
	}

	topoOut := "\x1b[4m\tGPU0\tGPU1\tGPU2\tCPU Affinity\x1b[0m\n" +
		"GPU0\t X \tNV2\tPIX\t0-23\n" +
		"GPU1\tNV2\t X \tSYS\t0-23\n" +
		"GPU2\tPIX\tSYS\t X \t0-23"
	links := ParseNvidiaTopoMatrix(topoOut)
	if len(links) != 2 {
		t.Fatalf("expected 2 interesting peer links (NV2, PIX), got %+v", links)
	}

	npuOut := `+------------------------------------------------------------------------------------------------------------------+
| npu-smi 26.1.1                              Version: 26.1.1                                                      |
+---------------------------+---------------+----------------------------------------------------------------------+
| NPU   Name                | Health        | Power(W)             Temp(C)                 Hugepages-Usage(page)   |
| Chip                      | Bus-Id        | AICore(%)            Memory-Usage(MB)        HBM-Usage(MB)           |
+===========================+===============+======================================================================+
| 0     910B4               | OK            | 90.0                 34                      0    / 0                |
| 0                         | 0000:C1:00.0  | 12                   0    / 0                32392/ 32768            |
+===========================+===============+======================================================================+`
	npus := ParseNPUSMIInfo(npuOut)
	if len(npus) != 1 {
		t.Fatalf("expected 1 NPU, got %+v", npus)
	}
	if npus[0].BDF != "0000:c1:00.0" || npus[0].Name != "Ascend 910B4" || npus[0].MemUsedMB != 32392 || npus[0].MemTotalMB != 32768 || npus[0].UtilGPU != 12 {
		t.Fatalf("unexpected parsed NPU: %+v", npus[0])
	}

	if isAccel, isBMC := IsAcceleratorPCI(PCIDevice{Class: "0x030000", VendorID: "0x19e5", DeviceID: "0x1711"}); isAccel || !isBMC {
		t.Fatalf("expected Huawei Hi171x VGA to be classified as BMC VGA, got accel=%v bmc=%v", isAccel, isBMC)
	}
	if isAccel, isBMC := IsAcceleratorPCI(PCIDevice{Class: "0x120000", VendorID: "0x19e5", DeviceID: "0xd802"}); !isAccel || isBMC {
		t.Fatalf("expected Ascend 910B4 to be classified as accelerator, got accel=%v bmc=%v", isAccel, isBMC)
	}
}

func TestParseLSBLKSSAndPVE(t *testing.T) {
	lsblkOut := `{"blockdevices":[{"name":"sda","type":"disk","size":"3.6T","model":"TOSHIBA","serial":"ABC","tran":"sas"},{"name":"sda1","type":"part","size":"1G"}]}`
	disks := ParseLSBLK(lsblkOut)
	if len(disks) != 1 || disks[0].Name != "sda" || disks[0].Transport != "sas" {
		t.Fatalf("unexpected disks: %+v", disks)
	}

	ssOut := `tcp LISTEN 0 4096 0.0.0.0:22 0.0.0.0:* users:(("sshd",pid=1788,fd=3))
udp UNCONN 0 0 127.0.0.1:1053 0.0.0.0:* users:(("mihomo",pid=2449,fd=8))`
	ports := ParseSSOutput(ssOut)
	if len(ports) != 2 || ports[0].Port != 22 || ports[0].Process != "sshd" {
		t.Fatalf("unexpected ports: %+v", ports)
	}

	qmOut := `      VMID NAME                 STATUS     MEM(MB)    BOOTDISK(GB) PID
       100 dev-net-cernet       running    1024               0.32 5036`
	vms := ParseQMList(qmOut)
	if len(vms) != 1 || vms[0].Kind != graph.KindVM || vms[0].Status != "running" {
		t.Fatalf("unexpected qm list: %+v", vms)
	}

	pctOut := `VMID       Status     Lock         Name
103        running                 dns-ct`
	cts := ParsePCTList(pctOut)
	if len(cts) != 1 || cts[0].Kind != graph.KindLXC || cts[0].Name != "dns-ct" {
		t.Fatalf("unexpected pct list: %+v", cts)
	}
}

func TestBuildNodeGraphValidationAndCustomAccel(t *testing.T) {
	snap := HardwareSnapshot{
		Host: protocol.HostSummary{
			Hostname:       "c500",
			OSPretty:       "Ubuntu 24.04.3 LTS",
			Arch:           "amd64",
			CPUCores:       128,
			CPUModel:       "Xeon 8358P",
			Virtualization: protocol.VirtPlatformInfo{Platform: "none"},
		},
		CPUSockets:   []int{36, 6378},
		NUMAToSocket: map[int]int{0: 36, 1: 36, 2: 6378, 3: 6378},
		PCIeSlots: []PCIeSlot{
			{Designation: "CPU0_PE1_PCIE1", BusAddress: "0000:33:00.0", CurrentUsage: "In Use"},
		},
		PCIDevices: []PCIDevice{
			{BDF: "0000:04:00.0", Class: "0x030000", VendorID: "0x1a03", DeviceID: "0x2000"}, // ASPEED BMC VGA -> skipped
			{BDF: "0000:34:00.0", Class: "0x038000", VendorID: "0x9999", DeviceID: "0x4001", NUMANode: 0, CurrentSpeed: "16.0 GT/s", CurrentWidth: 16, AncestorBDFs: []string{"0000:33:00.0"}},
			{BDF: "0000:4b:00.0", Class: "0x010700", VendorID: "0x9005", DeviceID: "0x028f", DeviceName: "Adaptec SAS", NUMANode: 0},
		},
		Disks: []DiskDevice{
			{Name: "sda", Size: "1.8T", Transport: "sas", ControllerBDF: "0000:4b:00.0"},
		},
		NICs: []PhysicalNIC{
			{Name: "ens121f1", OperState: "up", SpeedMbps: 10000, PCIBDF: "0000:17:00.1"},
		},
		Guests: []GuestInstance{
			{Kind: graph.KindVM, VMID: "100", Name: "vm1", Status: "running"},
		},
	}

	g := BuildNodeGraph("node-test", snap)
	if err := g.Validate(); err != nil {
		t.Fatalf("BuildNodeGraph produced invalid graph: %v", err)
	}

	var gpuMountedEdgeFound, cpuNormalizedFound bool
	for _, n := range g.Nodes {
		if n.ID == "node-test:cpu:1" && n.Name == "CPU1" {
			cpuNormalizedFound = true
		}
	}
	for _, e := range g.Edges {
		if e.From == "node-test:gpu:0000:34:00.0" && e.To == "node-test:pcie-slot:0" && e.Relation == graph.RelMountedOn {
			gpuMountedEdgeFound = true
		}
	}
	if !cpuNormalizedFound {
		t.Fatalf("expected non-contiguous ACPI physical_package_id to normalize to CPU0/CPU1")
	}
	if !gpuMountedEdgeFound {
		t.Fatalf("expected custom [9999:4001] accelerator to mount on matched PCIe slot CPU0_PE1_PCIE1")
	}
}

func TestPCIeSwitchAggregation(t *testing.T) {
	snap := HardwareSnapshot{
		CPUSockets: []int{0},
		PCIDevices: []PCIDevice{
			{
				BDF:          "0000:18:00.0",
				VendorID:     "0x10b5",
				DeviceID:     "0x9781",
				Class:        "0x060400",
				VendorName:   "PLX Technology, Inc.",
				DeviceName:   "PEX9781 97-Lane, 25-Port PCIe Gen 3 ExpressFabric Switch",
				NUMANode:     0,
				CurrentSpeed: "8.0 GT/s PCIe",
				CurrentWidth: 16,
			},
			{
				BDF:          "0000:19:0c.0",
				VendorID:     "0x10b5",
				DeviceID:     "0x9781",
				Class:        "0x060400",
				VendorName:   "PLX Technology, Inc.",
				DeviceName:   "PEX9781 97-Lane, 25-Port PCIe Gen 3 ExpressFabric Switch",
				NUMANode:     0,
				AncestorBDFs: []string{"0000:18:00.0"},
			},
			{
				BDF:          "0000:1c:00.0",
				VendorID:     "0x10de",
				DeviceID:     "0x1db5",
				Class:        "0x030200",
				VendorName:   "NVIDIA Corporation",
				DeviceName:   "Tesla V100-SXM2-32GB",
				NUMANode:     0,
				CurrentSpeed: "8.0 GT/s PCIe",
				CurrentWidth: 16,
				AncestorBDFs: []string{"0000:19:0c.0", "0000:18:00.0"},
			},
		},
	}

	g := BuildNodeGraph("node-sw", snap)
	if err := g.Validate(); err != nil {
		t.Fatalf("invalid graph: %v", err)
	}

	var swCount int
	var swToGPU, cpuToSw bool
	for _, n := range g.Nodes {
		if n.Kind == graph.KindPCIeSwitch {
			swCount++
			if n.Name != "PEX9781" {
				t.Fatalf("unexpected switch name: %q", n.Name)
			}
		}
	}
	for _, e := range g.Edges {
		if e.From == "node-sw:cpu:0" && e.To == "node-sw:pcie-switch:0000:18:00.0" {
			cpuToSw = true
		}
		if e.From == "node-sw:pcie-switch:0000:18:00.0" && e.To == "node-sw:gpu:0000:1c:00.0" {
			swToGPU = true
		}
	}
	if swCount != 1 || !cpuToSw || !swToGPU {
		t.Fatalf("expected 1 aggregated PCIE_SWITCH with CPU->Switch->GPU edges, got sw=%d cpuToSw=%v swToGPU=%v", swCount, cpuToSw, swToGPU)
	}

	macs := ParsePVEGuestMACs("arch: amd64\nnet0: name=eth0,bridge=vmbr0,hwaddr=BC:24:11:74:0B:EF,ip=dhcp\n")
	if len(macs) != 1 || macs[0] != "bc:24:11:74:0b:ef" {
		t.Fatalf("unexpected parsed PVE guest MACs: %+v", macs)
	}
}
