package topology

import (
	"testing"

	"github.com/BP-Backplane/backplane/pkg/graph"
	"github.com/BP-Backplane/backplane/pkg/protocol"
)

const sampleAscend910B4Topo = `
        NPU0       NPU1       NPU2       NPU3       NPU4       NPU5       NPU6       NPU7       CPU Affinity
NPU0       X          HCCS       HCCS       HCCS       HCCS       HCCS       HCCS       HCCS       144-167
NPU1       HCCS       X          HCCS       HCCS       HCCS       HCCS       HCCS       HCCS       144-167
NPU2       HCCS       HCCS       X          HCCS       HCCS       HCCS       HCCS       HCCS       96-119
NPU3       HCCS       HCCS       HCCS       X          HCCS       HCCS       HCCS       HCCS       96-119
NPU4       HCCS       HCCS       HCCS       HCCS       X          HCCS       HCCS       HCCS       0-23
NPU5       HCCS       HCCS       HCCS       HCCS       HCCS       X          HCCS       HCCS       0-23
NPU6       HCCS       HCCS       HCCS       HCCS       HCCS       HCCS       X          HCCS       48-71
NPU7       HCCS       HCCS       HCCS       HCCS       HCCS       HCCS       HCCS       X          48-71

Legend:

  X    = Self
  SYS  = Path traversing PCIe and NUMA nodes. Nodes are connected through SMP, such as QPI, UPI.
  PHB  = Path traversing PCIe and the PCIe host bridge of a CPU.
  PIX  = Path traversing a single PCIe switch
  PXB  = Path traversing multipul PCIe switches
  HCCS = Connection traversing HCCS.
  NA   = Unknown relationship.
`

const sampleAscend910B4HCCS = `
	hccs health status             : OK
	hccs lane mode                 : [4                    4                    4                    4                    4                    4                    4                    ]
	hccs link lane list            : [1111                 1111                 1111                 1111                 1111                 1111                 1111                 ]
	hccs link speed                : [224                  224                  224                  224                  224                  224                  224                  ]
	hccs tx packets                : [33783559789025       7511574702475        1074486316           1074486316           1074486316           33959914985276       33869397342151       ]
	hccs tx bytes                  : [675671195780500      150231494049500      21489726320          21489726320          21489726320          679198299705520      677387946843020      ]
	hccs rx packets                : [33787006201913       474346838564         193087081            193087081            193087081            33938804395218       33861358113079       ]
	hccs rx bytes                  : [675740124038260      9486936771280        3861741620           3861741620           3861741620           678776087904360      677227162261580      ]
	hccs retry count               : [0                    0                    0                    0                    0                    0                    0                    ]
	hccs error count               : [0                    0                    0                    0                    0                    0                    0                    ]
	hccs first error lane          : NA
`

func TestParseNPUTopoMatrix(t *testing.T) {
	links, aff := ParseNPUTopoMatrix(sampleAscend910B4Topo)
	// 8-card full mesh = 8*7/2 = 28 undirected HCCS links
	if len(links) != 28 {
		t.Fatalf("expected 28 undirected HCCS links for 8-card full mesh, got %d", len(links))
	}
	for _, lk := range links {
		if lk.LinkType != "HCCS" {
			t.Fatalf("expected HCCS link type, got %+v", lk)
		}
		if lk.FromIndex >= lk.ToIndex {
			t.Fatalf("expected undirected canonical order FromIndex < ToIndex, got %+v", lk)
		}
	}
	if aff[0] != "144-167" || aff[4] != "0-23" || aff[7] != "48-71" {
		t.Fatalf("unexpected CPU affinity map: %+v", aff)
	}
}

func TestParseNPUSMIHCCS(t *testing.T) {
	st := ParseNPUSMIHCCS(sampleAscend910B4HCCS)
	if st == nil {
		t.Fatal("expected parsed HCCSCardStatus, got nil")
	}
	if st.HealthStatus != "OK" {
		t.Fatalf("expected OK health, got %q", st.HealthStatus)
	}
	if st.ActiveLinks != 7 || st.TotalLinks != 7 {
		t.Fatalf("expected 7/7 active links, got %d/%d", st.ActiveLinks, st.TotalLinks)
	}
	if st.LaneMode != 4 || st.SpeedPerLink != 224 || st.TotalSpeedGbps != 7*224 {
		t.Fatalf("unexpected speed/lane summary: %+v", st)
	}
	if st.TotalRetries != 0 || st.TotalErrors != 0 || st.FirstErrorLane != "NA" {
		t.Fatalf("unexpected reliability summary: %+v", st)
	}
	if st.TotalTxBytes == 0 || st.TotalRxBytes == 0 {
		t.Fatalf("expected non-zero cumulative TX/RX bytes, got tx=%d rx=%d", st.TotalTxBytes, st.TotalRxBytes)
	}
	if len(st.Links) != 7 || st.Links[0].PortIndex != 1 || st.Links[0].ActiveLanes != 4 || st.Links[0].LinkLaneMask != "1111" {
		t.Fatalf("unexpected port[0] link detail: %+v", st.Links[0])
	}
}

func TestParseNPUSMIHCCSDegradedAndErrors(t *testing.T) {
	degraded := `
	hccs health status             : WARN
	hccs lane mode                 : [4 4]
	hccs link lane list            : [1111 1101]
	hccs link speed                : [224 168]
	hccs tx bytes                  : [1000 2000]
	hccs rx bytes                  : [3000 4000]
	hccs retry count               : [0 5]
	hccs error count               : [0 2]
	hccs first error lane          : 2
`
	st := ParseNPUSMIHCCS(degraded)
	if st == nil {
		t.Fatal("expected HCCSCardStatus")
	}
	if st.HealthStatus != "WARN" || st.TotalRetries != 5 || st.TotalErrors != 2 || st.FirstErrorLane != "2" {
		t.Fatalf("unexpected degraded status: %+v", st)
	}
	if st.Links[1].ActiveLanes != 3 || st.Links[1].LaneMode != 4 || st.TotalSpeedGbps != 392 {
		t.Fatalf("expected degraded 3/4 lanes and 392 Gbps total, got %+v", st)
	}
}

func TestBuildGraphIncludesHCCSPeerLinksAndMetadata(t *testing.T) {
	st0 := ParseNPUSMIHCCS(sampleAscend910B4HCCS)
	snap := HardwareSnapshot{
		Host:       protocol.HostSummary{Hostname: "ascend-node"},
		CPUSockets: []int{0},
		PCIDevices: []PCIDevice{
			{BDF: "0000:c1:00.0", VendorID: "0x19e5", DeviceID: "0xd802", Class: "0x120000", DeviceName: "Ascend 910B4"},
			{BDF: "0000:c2:00.0", VendorID: "0x19e5", DeviceID: "0xd802", Class: "0x120000", DeviceName: "Ascend 910B4"},
		},
		GPUMetrics: []protocol.GPUDynamicMetric{
			{Vendor: "huawei", Index: 0, BDF: "0000:c1:00.0", Name: "Ascend 910B4", HCCS: st0},
			{Vendor: "huawei", Index: 1, BDF: "0000:c2:00.0", Name: "Ascend 910B4", HCCS: st0},
		},
		GPULinks: []GPUTopoLink{
			{Vendor: "huawei", FromIndex: 0, ToIndex: 1, LinkType: "HCCS", SpeedGbps: 224, LaneMode: 4},
		},
	}

	g := BuildNodeGraph("node-ascend", snap)
	var hccsEdges []graph.Edge
	for _, e := range g.Edges {
		if e.Relation == graph.RelPeerLink && e.Metadata["link_type"] == "HCCS" {
			hccsEdges = append(hccsEdges, e)
		}
	}
	if len(hccsEdges) != 1 {
		t.Fatalf("expected 1 HCCS PEER_LINK edge, got %+v", hccsEdges)
	}
	if hccsEdges[0].Metadata["speed_gbps"] != 224 || hccsEdges[0].Metadata["lane_mode"] != 4 {
		t.Fatalf("expected HCCS speed_gbps=224 lane_mode=4, got %+v", hccsEdges[0].Metadata)
	}
	var gpu0 *graph.Node
	for i := range g.Nodes {
		if g.Nodes[i].ID == "node-ascend:gpu:0000:c1:00.0" {
			gpu0 = &g.Nodes[i]
			break
		}
	}
	if gpu0 == nil || gpu0.Metadata["hccs_health"] != "OK" || gpu0.Metadata["hccs_links"] != "7/7" {
		t.Fatalf("expected HCCS metadata on NPU node, got %+v", gpu0)
	}
}
