package topology

import (
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestPCIEGenFromGTS(t *testing.T) {
	cases := []struct {
		gts  float64
		want int
	}{
		{64, 6}, {60, 6}, {59.9, 5}, {32, 5}, {30, 5}, {16, 4}, {15, 4},
		{8, 3}, {7.5, 3}, {5, 2}, {4.5, 2}, {2.5, 1}, {0.1, 1}, {0, 0}, {-1, 0},
	}
	for _, tc := range cases {
		if got := pcieGenFromGTS(tc.gts); got != tc.want {
			t.Fatalf("pcieGenFromGTS(%v) = %d, want %d", tc.gts, got, tc.want)
		}
	}
}

func TestMergeMXSMIPCIeHealthAndProtocol(t *testing.T) {
	pcieOut := `GPU#0 0000:34:00.0
    Current Speed: 32.0 GT/s
    Max Speed: 32.0 GT/s
    Current Width: x16
    Max Width: x16
GPU#1 0000:35:00.0
    Current Speed: 16.0 GT/s
    Max Speed: 32.0 GT/s
    Current Width: x8
    Max Width: x16
`
	bwOut := `GPU#0 0000:34:00.0
    RX: 27500 MB/s
    TX: 27500 MB/s
GPU#1 0000:35:00.0
    RX: 10000 MB/s
    TX: 9000 MB/s
`
	metrics := []protocol.GPUDynamicMetric{
		{Index: 0, BDF: "0000:34:00.0"},
		{Index: 1, BDF: "0000:35:00.0", ECCUncorrected: 2},
	}
	links := []GPUTopoLink{
		{Vendor: "metax", FromIndex: 0, ToIndex: 1, LinkType: "MXL"},
	}
	MergeMXSMIPCIe(metrics, pcieOut, bwOut, links)

	ic0 := metrics[0].Interconnect
	if ic0 == nil || ic0.Protocol != "MetaXLink" || ic0.HealthStatus != "OK" || ic0.LinkDetail != "Gen5 x16" {
		t.Fatalf("unexpected GPU0 interconnect: %+v", ic0)
	}
	if ic0.ActiveLinks != 16 || ic0.TotalLinks != 16 || ic0.LiveRxMBs != 27500 || ic0.LiveTxMBs != 27500 {
		t.Fatalf("unexpected GPU0 live counters: %+v", ic0)
	}

	ic1 := metrics[1].Interconnect
	if ic1 == nil || ic1.HealthStatus != "Degraded" {
		t.Fatalf("expected degraded GPU1 (width downgraded + ecc): %+v", ic1)
	}
	if ic1.ActiveLinks != 8 || ic1.TotalLinks != 16 {
		t.Fatalf("unexpected GPU1 links: %+v", ic1)
	}
}

func TestMergeMXSMIPCIeSkipsUnknownGPU(t *testing.T) {
	metrics := []protocol.GPUDynamicMetric{{Index: 9, BDF: "0000:34:00.0"}}
	MergeMXSMIPCIe(metrics, "", "", nil)
	if metrics[0].Interconnect != nil {
		t.Fatalf("expected no interconnect for GPU absent from pcie output")
	}
	// MetaX link alone still yields an entry even without PCIe counters.
	metrics2 := []protocol.GPUDynamicMetric{{Index: 0, BDF: "0000:34:00.0"}}
	MergeMXSMIPCIe(metrics2, "", "", []GPUTopoLink{{FromIndex: 0, ToIndex: 1, LinkType: "MXL"}})
	if metrics2[0].Interconnect == nil || metrics2[0].Interconnect.Protocol != "MetaXLink" {
		t.Fatalf("expected MetaXLink interconnect, got %+v", metrics2[0].Interconnect)
	}
}

func TestMergeMXSMIJSONNestedRAS(t *testing.T) {
	jsonOut := `mx-smi version 1.2.3
{"0000:34:00.0": {"vbios_version":"1.0.7","hotspot":"61","ras_count":{"corrected_error":{"sbe":"3","sub":{"mbE":4}},"uncorrected_error":{"dbE":1}}}}`
	metrics := []protocol.GPUDynamicMetric{{Index: 0, BDF: "0000:34:00.0", TempC: 50}}
	MergeMXSMIJSON(metrics, jsonOut)
	m := metrics[0]
	if m.VBIOS != "1.0.7" || m.TempC != 61 || m.ECCCorrected != 7 || m.ECCUncorrected != 1 {
		t.Fatalf("unexpected merged JSON: %+v", m)
	}
	// No JSON body at all: no change, no panic.
	metrics2 := []protocol.GPUDynamicMetric{{Index: 0, BDF: "0000:34:00.0"}}
	MergeMXSMIJSON(metrics2, "no braces here")
	if metrics2[0].VBIOS != "" {
		t.Fatalf("expected untouched metric")
	}
}

func TestParseMXSMITableEdgeRows(t *testing.T) {
	out := `+------+----------+
| rows | ignored  |
| 0     MetaX C500 | 0           Off | 0000:34:00.0        | 12%         Disabled |
| 39W / 350W       | 48C          P0 | 861/65536 MiB       | Available            |
| not-a-number     | x | 0000:35:00.0        | 0% |
`
	metrics := ParseMXSMITable(out)
	if len(metrics) != 1 {
		t.Fatalf("expected 1 metric, got %+v", metrics)
	}
	m := metrics[0]
	if m.Index != 0 || m.Name != "MetaX C500" || m.UtilGPU != 12 || m.PowerW != 39 || m.PowerLimitW != 350 ||
		m.TempC != 48 || m.MemUsedMB != 861 || m.MemTotalMB != 65536 {
		t.Fatalf("unexpected parsed metric: %+v", m)
	}
	if m.UtilMem <= 1 || m.UtilMem >= 2 {
		t.Fatalf("unexpected util mem: %v", m.UtilMem)
	}
}
