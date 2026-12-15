package topology

import (
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestParseDarwinSocketList(t *testing.T) {
	if got := ParseDarwinSocketList("1\n"); len(got) != 1 || got[0] != 0 {
		t.Fatalf("unexpected 1-socket result: %v", got)
	}
	if got := ParseDarwinSocketList("2\n"); len(got) != 2 || got[0] != 0 || got[1] != 1 {
		t.Fatalf("unexpected 2-socket result: %v", got)
	}
	if got := ParseDarwinSocketList("bad"); len(got) != 1 || got[0] != 0 {
		t.Fatalf("unexpected fallback result: %v", got)
	}
}

func TestParseDarwinMemoryProfilerJSON(t *testing.T) {
	t.Run("apple_silicon_unified_memory", func(t *testing.T) {
		raw := []byte(`{
  "SPMemoryDataType": [
    {
      "_name": "Memory",
      "SPMemoryDataType": "16 GB",
      "dimm_manufacturer": "Apple",
      "dimm_type": "LPDDR5"
    }
  ]
}`)
		dimms := ParseDarwinMemoryProfilerJSON(raw)
		if len(dimms) != 1 {
			t.Fatalf("expected 1 unified dimm, got %d", len(dimms))
		}
		if dimms[0].Locator != "Unified Memory" || dimms[0].Size != "16 GB" || dimms[0].Type != "LPDDR5" || !dimms[0].Populated {
			t.Fatalf("unexpected unified dimm: %+v", dimms[0])
		}
	})

	t.Run("intel_discrete_dimms", func(t *testing.T) {
		raw := []byte(`{
  "SPMemoryDataType": [
    {
      "_name": "Memory Slots",
      "_items": [
        {
          "_name": "DIMM 0/BANK 0",
          "dimm_manufacturer": "Micron Technology",
          "dimm_part_number": "16ATF2G64HZ-3G2E1",
          "dimm_serial_number": "1234ABCD",
          "dimm_size": "16 GB",
          "dimm_speed": "3200 MHz",
          "dimm_type": "DDR4"
        },
        {
          "_name": "DIMM 1/BANK 0",
          "dimm_size": "Empty",
          "dimm_type": "Empty"
        }
      ]
    }
  ]
}`)
		dimms := ParseDarwinMemoryProfilerJSON(raw)
		if len(dimms) != 2 {
			t.Fatalf("expected 2 dimm slots, got %d", len(dimms))
		}
		if !dimms[0].Populated || dimms[0].Speed != "3200 MHz" || dimms[0].Manufacturer != "Micron Technology" {
			t.Fatalf("unexpected populated dimm: %+v", dimms[0])
		}
		if dimms[1].Populated {
			t.Fatalf("expected empty slot Populated=false: %+v", dimms[1])
		}
	})
}

func TestParseDarwinDisplaysProfilerJSON(t *testing.T) {
	raw := []byte(`{
  "SPDisplaysDataType": [
    {
      "_name": "Apple M2",
      "spdisplays_mtlgpufamilysupport": "spdisplays_metal3",
      "spdisplays_vendor": "sppci_vendor_Apple",
      "sppci_bus": "sppci_builtin",
      "sppci_cores": "8",
      "sppci_model": "Apple M2"
    },
    {
      "_name": "AMD Radeon Pro 5500M",
      "spdisplays_device-id": "0x7340",
      "spdisplays_pcie_width": "x8",
      "spdisplays_vendor": "sppci_vendor_AMD",
      "spdisplays_vram": "4 GB",
      "sppci_bus": "sppci_pcie_device",
      "sppci_model": "AMD Radeon Pro 5500M"
    }
  ]
}`)
	devs, metrics := ParseDarwinDisplaysProfilerJSON(raw)
	if len(devs) != 2 || len(metrics) != 2 {
		t.Fatalf("expected 2 gpus, got devs=%d metrics=%d", len(devs), len(metrics))
	}
	if devs[0].VendorID != "0x106b" || devs[0].Class != "0x030000" || metrics[0].Vendor != "apple" || metrics[0].DriverVersion != "Metal 3 · 8-Core GPU" {
		t.Fatalf("unexpected Apple GPU: dev=%+v metric=%+v", devs[0], metrics[0])
	}
	if devs[1].VendorID != "0x1002" || devs[1].CurrentWidth != 8 || metrics[1].MemTotalMB != 4096 {
		t.Fatalf("unexpected AMD GPU: dev=%+v metric=%+v", devs[1], metrics[1])
	}
}

func TestParseDarwinTopoStorageAndBuildGraph(t *testing.T) {
	spDrives := ParseDarwinSystemProfilerDrives([]byte(`{
  "SPNVMeDataType": [
    {
      "_name": "Apple Embedded NVMe Controller",
      "_items": [
        {
          "bsd_name": "disk0",
          "device_model": "APPLE SSD AP0512Z",
          "device_serial": "S001",
          "size_in_bytes": 500277790720
        }
      ]
    }
  ]
}`))
	infos := map[string]DarwinDiskutilInfo{
		"disk0": {DeviceIdentifier: "disk0", Protocol: "Apple Fabric", DiskSizeBytes: 500277790720, SolidState: true, HasSolidState: true},
	}

	disks, ctrls := ParseDarwinTopoStorage([]string{"disk0"}, spDrives, infos)
	if len(disks) != 1 || len(ctrls) != 1 {
		t.Fatalf("expected 1 disk and 1 storage ctrl, got disks=%d ctrls=%d", len(disks), len(ctrls))
	}
	if disks[0].ControllerBDF != "darwin-ctrl:nvme" || disks[0].Transport != "nvme" {
		t.Fatalf("unexpected darwin disk: %+v", disks[0])
	}

	memRaw := []byte(`{
  "SPMemoryDataType": [
    {
      "_name": "Memory",
      "SPMemoryDataType": "16 GB",
      "dimm_manufacturer": "Apple",
      "dimm_type": "LPDDR5"
    }
  ]
}`)
	dispRaw := []byte(`{
  "SPDisplaysDataType": [{
    "_name": "Apple M2",
    "spdisplays_vendor": "sppci_vendor_Apple",
    "spdisplays_mtlgpufamilysupport": "spdisplays_metal3",
    "sppci_bus": "sppci_builtin",
    "sppci_cores": "8",
    "sppci_model": "Apple M2"
  }]
}`)
	soc := ParseDarwinAppleSoCProfile("arm64", "Apple M2", 8, "4\n", "4\n", memRaw, dispRaw, ctrls)
	if soc == nil || soc.Architecture != "apple_soc" || soc.GPUCores != 8 || soc.UnifiedMemorySize != "16 GB" {
		t.Fatalf("unexpected Apple SoC profile: %+v", soc)
	}
	for i := range disks {
		if disks[i].ControllerBDF == "darwin-ctrl:nvme" {
			disks[i].ControllerBDF = ""
		}
	}
	snap := HardwareSnapshot{
		Host:       protocol.HostSummary{Hostname: "MacBook-Air.local", Arch: "arm64", CPUModel: "Apple M2", CPUCores: 8},
		SoC:        soc,
		CPUSockets: []int{0},
		Disks:      disks,
		NICs:       []PhysicalNIC{{Name: "en0", MAC: "aa:bb:cc:dd:ee:ff", OperState: "up", SpeedMbps: 1000}},
	}
	g := BuildNodeGraph("node-mac", snap)
	var hasSoC, hasGPU, hasDrive, hasNIC, hasDIMM bool
	for _, n := range g.Nodes {
		switch n.Kind {
		case graph.KindCPUSocket:
			if n.Metadata["is_soc"] == true {
				hasSoC = true
			}
		case graph.KindGPU:
			hasGPU = true
		case graph.KindDrive:
			hasDrive = true
		case graph.KindNIC:
			hasNIC = true
		case graph.KindDIMMSlot:
			hasDIMM = true
		}
	}
	if !hasSoC || hasGPU || hasDIMM || !hasDrive || !hasNIC {
		t.Fatalf("expected Apple Silicon graph without discrete GPU/DIMM: soc=%v gpu=%v dimm=%v drive=%v nic=%v", hasSoC, hasGPU, hasDIMM, hasDrive, hasNIC)
	}
}

func TestParseDarwinNetworkAndPortsAndSensors(t *testing.T) {
	hwPorts := ParseDarwinNetworkSetupPorts(`
Hardware Port: Wi-Fi
Device: en0
Ethernet Address: aa:bb:cc:dd:ee:ff

Hardware Port: Thunderbolt Bridge
Device: bridge0
Ethernet Address: 11:22:33:44:55:66
`)
	if hwPorts["en0"] != "Wi-Fi" || hwPorts["bridge0"] != "Thunderbolt Bridge" {
		t.Fatalf("unexpected hardware ports map: %+v", hwPorts)
	}

	nic := ParseDarwinIfconfigNIC("en1", "Ethernet", "00:11:22:33:44:55", `
en1: flags=8863<UP,BROADCAST,SMART,RUNNING,SIMPLEX,MULTICAST> mtu 1500
	ether 00:11:22:33:44:55
	media: autoselect (2500Base-T <full-duplex>)
	status: active
`, true)
	if nic.OperState != "up" || nic.SpeedMbps != 2500 {
		t.Fatalf("unexpected nic parsed: %+v", nic)
	}

	wifi := ParseDarwinIfconfigNIC("en0", "Wi-Fi", "aa:bb:cc:dd:ee:ff", `
en0: flags=8863<UP,BROADCAST,SMART,RUNNING,SIMPLEX,MULTICAST> mtu 1500
	ether aa:bb:cc:dd:ee:ff
	media: autoselect
	status: active
	uplink rate: 1200.00 Mbps
	downlink rate: 1081.00 Mbps
`, true)
	if wifi.OperState != "up" || wifi.SpeedMbps != 1200 {
		t.Fatalf("expected wifi uplink rate 1200 Mbps, got %+v", wifi)
	}

	profSpeeds := ParseDarwinNetProfilerSpeedsJSON([]byte(`{
  "SPAirPortDataType": [
    {
      "spairport_airport_interfaces": [
        {
          "_name": "en0",
          "spairport_current_network_information": {
            "spairport_network_rate": 866
          }
        }
      ]
    }
  ],
  "SPNetworkDataType": [
    {
      "interface": "en4",
      "Ethernet": {"MediaSubType": "1000baseT"}
    }
  ]
}`))
	if profSpeeds["en0"] != 866 || profSpeeds["en4"] != 1000 {
		t.Fatalf("unexpected profiler speeds: %+v", profSpeeds)
	}

	wdSpeeds := ParseDarwinWdutilSpeeds("WIFI\n    Interface Name         : en0\n    Tx Rate                : 1441.2 Mbps\n")
	if wdSpeeds["en0"] != 1441 {
		t.Fatalf("unexpected wdutil rate: %+v", wdSpeeds)
	}

	if mediaSpd := ParseDarwinNetworkMediaSpeed("Current Setting: autoselect\nActive: 1000baseT <full-duplex>\n"); mediaSpd != 1000 {
		t.Fatalf("expected 1000 from networksetup -getMedia, got %d", mediaSpd)
	}

	arpNeighbors, gws := ParseDarwinARP(`
? (192.168.1.1) at 0:11:22:33:44:55 on en0 ifscope [ethernet]
? (192.168.1.254) at (incomplete) on en0 ifscope [ethernet]
? (224.0.0.251) at 1:0:5e:0:0:fb on en0 ifscope permanent [ethernet]
`, `
   route to: default
destination: default
       mask: default
    gateway: 192.168.1.1
  interface: en0
`)
	if !gws["192.168.1.1"] || len(arpNeighbors) != 1 || arpNeighbors[0].MAC != "00:11:22:33:44:55" {
		t.Fatalf("unexpected arp/gw result: neighbors=%+v gws=%+v", arpNeighbors, gws)
	}

	tcpPorts := ParseDarwinLsofPorts("tcp", "p1234\ncbp-agent\nn127.0.0.1:18080\nn*:22\np567\ncremote\nn10.0.0.1:555->10.0.0.2:80\n")
	if len(tcpPorts) != 2 || tcpPorts[0].Port != 18080 || tcpPorts[1].Address != "0.0.0.0" {
		t.Fatalf("unexpected lsof ports: %+v", tcpPorts)
	}
	mergedPorts := MergeAndSortPortBindings(tcpPorts, ParseDarwinLsofPorts("udp", "p999\ncmdns\nn*:5353\n"))
	if len(mergedPorts) != 3 || mergedPorts[0].Port != 22 || mergedPorts[2].Port != 18080 {
		t.Fatalf("unexpected merged ports: %+v", mergedPorts)
	}

	sensors := ParseDarwinBatterySensors(`"Temperature" = 3015`)
	if len(sensors) != 1 || sensors[0].Value < 28.0 || sensors[0].Value > 29.0 {
		t.Fatalf("unexpected battery sensor: %+v", sensors)
	}

	svcCount := CountDarwinLaunchdServices("PID\tStatus\tLabel\n101\t0\tcn.itouc.backplane.bp-agent\n-\t0\tcom.apple.Finder\n")
	if svcCount != 2 {
		t.Fatalf("expected 2 services, got %d", svcCount)
	}
}
