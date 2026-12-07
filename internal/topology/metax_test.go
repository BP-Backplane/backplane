package topology

import (
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// Captured from Inspur NF5468M6 (c500) with 5x MetaX C500, mx-smi 3.100.1.
const mxSMITableSample = `mx-smi  version: 3.100.1

=================== MetaX System Management Interface Log ===================
Attached GPUs                                     : 2
+---------------------------------------------------------------------------------+
| MX-SMI 3.100.1                     Kernel Mode Driver Version: 3.100.1          |
| MACA Version: 3.10.2.6             BIOS Version: 1.38.5.0                       |
|------------------+-----------------+---------------------+----------------------|
| Board       Name | GPU   Persist-M | Bus-id              | GPU-Util      sGPU-M |
| Pwr:Usage/Cap    | Temp       Perf | Memory-Usage        | GPU-State            |
|==================+=================+=====================+======================|
| 0     MetaX C500 | 0           Off | 0000:34:00.0        | 37%         Disabled |
| 39W / 350W       | 48C          P0 | 861/65536 MiB       | Available            |
+------------------+-----------------+---------------------+----------------------+
| 4     MetaX C500 | 4           Off | 0000:9e:00.0        | 0%          Disabled |
| 40W / 350W       | 48C          P0 | 32768/65536 MiB     | Available            |
+------------------+-----------------+---------------------+----------------------+

+---------------------------------------------------------------------------------+
| Process:                                                                        |
|  GPU                    PID         Process Name                 GPU Memory     |
|=================================================================================|
|  no process found                                                               |
+---------------------------------------------------------------------------------+
`

const mxSMIJSONSample = `mx-smi  version: 3.100.1
{
    "attached_gpus": 2,
    "0000:34:00.0": {
        "device_id": 0,
        "vbios_version": "1.38.5.0",
        "hotspot": "51.250",
        "utilization": 37,
        "ras_count": {
            "uncorrected_error": {},
            "corrected_error": {"DRAM": 3, "SRAM": "2"}
        }
    },
    "0000:9e:00.0": {
        "device_id": 4,
        "vbios_version": "1.38.5.0",
        "hotspot": "47.000",
        "ras_count": {"uncorrected_error": {"DRAM": {"ch0": 1}}, "corrected_error": {}}
    }
}`

const mxSMITopoSample = `mx-smi  version: 3.100.1
Device link type matrix
        GPU0    GPU1    GPU2    GPU3    GPU4    Node Affinity  CPU Affinity
GPU0    X       PIX     PIX     PIX     SYS     0              0-31,64-95
GPU1    PIX     X       PIX     PIX     SYS     0              0-31,64-95
GPU2    PIX     PIX     X       PIX     SYS     0              0-31,64-95
GPU3    PIX     PIX     PIX     X       SYS     0              0-31,64-95
GPU4    SYS     SYS     SYS     SYS     X       1              32-63,96-127
`

func TestParseMXSMITableAndJSON(t *testing.T) {
	ms := ParseMXSMITable(mxSMITableSample)
	if len(ms) != 2 {
		t.Fatalf("expected 2 MetaX cards, got %d: %+v", len(ms), ms)
	}
	c0 := ms[0]
	if c0.Index != 0 || c0.BDF != "0000:34:00.0" || c0.Name != "MetaX C500" {
		t.Fatalf("unexpected card0 identity: %+v", c0)
	}
	if c0.UtilGPU != 37 || c0.PowerW != 39 || c0.PowerLimitW != 350 || c0.TempC != 48 ||
		c0.MemUsedMB != 861 || c0.MemTotalMB != 65536 {
		t.Fatalf("unexpected card0 metrics: %+v", c0)
	}
	if ms[1].Index != 4 || ms[1].BDF != "0000:9e:00.0" || ms[1].UtilMem != 50 {
		t.Fatalf("unexpected card4: %+v", ms[1])
	}

	MergeMXSMIJSON(ms, mxSMIJSONSample)
	if ms[0].VBIOS != "1.38.5.0" || ms[0].TempC != 51.25 || ms[0].ECCCorrected != 5 || ms[0].ECCUncorrected != 0 {
		t.Fatalf("unexpected JSON enrichment card0: %+v", ms[0])
	}
	if ms[1].ECCUncorrected != 1 || ms[1].TempC != 48 {
		t.Fatalf("unexpected JSON enrichment card4 (hotspot lower than board temp must not override): %+v", ms[1])
	}

	links := ParseNvidiaTopoMatrix(mxSMITopoSample)
	if len(links) != 6 {
		t.Fatalf("expected 6 PIX links among GPU0-3, got %d: %+v", len(links), links)
	}
}

func TestPeerLinksDoNotCrossVendors(t *testing.T) {
	snap := HardwareSnapshot{
		Host:       protocol.HostSummary{Hostname: "mixed"},
		CPUSockets: []int{0},
		PCIDevices: []PCIDevice{
			{BDF: "0000:10:00.0", Class: "0x030200", VendorID: "0x10de"},
			{BDF: "0000:11:00.0", Class: "0x030200", VendorID: "0x10de"},
			{BDF: "0000:34:00.0", Class: "0x038000", VendorID: "0x9999"},
		},
		GPUMetrics: []protocol.GPUDynamicMetric{
			{Vendor: "nvidia", Index: 0, BDF: "0000:10:00.0"},
			{Vendor: "nvidia", Index: 1, BDF: "0000:11:00.0"},
			{Vendor: "metax", Index: 0, BDF: "0000:34:00.0"},
		},
		GPULinks: []GPUTopoLink{
			{Vendor: "nvidia", FromIndex: 0, ToIndex: 1, LinkType: "NV2"},
		},
	}
	g := BuildNodeGraph("n", snap)
	if err := g.Validate(); err != nil {
		t.Fatalf("invalid graph: %v", err)
	}
	var peers []graph.Edge
	for _, e := range g.Edges {
		if e.Relation == graph.RelPeerLink {
			peers = append(peers, e)
		}
	}
	if len(peers) != 1 || peers[0].From != "n:gpu:0000:10:00.0" || peers[0].To != "n:gpu:0000:11:00.0" {
		t.Fatalf("expected a single NVIDIA-only NV2 peer edge, got %+v", peers)
	}
}
