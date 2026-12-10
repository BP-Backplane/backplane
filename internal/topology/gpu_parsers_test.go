package topology

import (
	"testing"
)

func TestParseNvidiaSMIQueryInterconnectColumns(t *testing.T) {
	// 18-column layout: ..., driver_version, cur_gen, max_gen, cur_width, max_width
	out := `0, 00000000:1C:00.0, Tesla V100-SXM2-32GB, 88.00.80.00.01, 42, 15, 32470, 32768, 36, 300.00, 400.00, 0, 0, 550.90, 5, 5, 16, 16
1, 00000000:1D:00.0, Tesla V100-SXM2-32GB, 88.00.80.00.01, 0, 0, 100, 32768, 34, 300.00, 400.00, 0, 0, [N/A], 3, 4, 8, 16
2, 00000000:1E:00.0, Tesla V100-SXM2-32GB, 88.00.80.00.01, 0, 0, 0, 32768, 30, 300.00, 400.00, 5, 3, 550.90, 5, 5, 16, 16`

	gpus := ParseNvidiaSMIQuery(out)
	if len(gpus) != 3 {
		t.Fatalf("expected 3 GPUs, got %d", len(gpus))
	}

	if gpus[0].DriverVersion != "550.90" {
		t.Fatalf("driver version mismatch: %+v", gpus[0])
	}
	ic0 := gpus[0].Interconnect
	if ic0 == nil || ic0.HealthStatus != "OK" || ic0.Protocol != "PCIe" || ic0.LinkDetail != "Gen5 x16" {
		t.Fatalf("unexpected healthy interconnect: %+v", ic0)
	}
	if ic0.ActiveLinks != 16 || ic0.TotalLinks != 16 {
		t.Fatalf("unexpected link counts: %+v", ic0)
	}
	// Gen5 x16 unidirectional ≈ 63.0 GB/s -> 504 Gbps, 63.0 / 126.0 GB/s bidi.
	if ic0.SpeedGbps != 504 || ic0.BandwidthUniGBs != 63.0 || ic0.BandwidthBidiGBs != 126.0 {
		t.Fatalf("unexpected bandwidth: %+v", ic0)
	}
	if gpus[1].DriverVersion != "" {
		t.Fatalf("[N/A] driver version should be cleaned, got %q", gpus[1].DriverVersion)
	}
	if gpus[1].Interconnect == nil || gpus[1].Interconnect.HealthStatus != "Degraded" {
		t.Fatalf("expected degraded (gen/width downgraded): %+v", gpus[1].Interconnect)
	}
	if gpus[2].Interconnect == nil || gpus[2].Interconnect.HealthStatus != "Degraded" {
		t.Fatalf("expected degraded (ecc uncorrected): %+v", gpus[2].Interconnect)
	}
	if gpus[2].Interconnect.TotalRetries != 5 || gpus[2].Interconnect.TotalErrors != 3 {
		t.Fatalf("unexpected ecc counters in interconnect: %+v", gpus[2].Interconnect)
	}
}

func TestPCIeEffectiveGBsPerLane(t *testing.T) {
	cases := []struct {
		gen  int
		want float64
	}{
		{1, 0.25}, {2, 0.5}, {3, 0.9846}, {4, 1.9692}, {5, 3.9385}, {6, 7.56},
		{0, 0.9846}, {7, 0.9846}, {-1, 0.9846},
	}
	for _, tc := range cases {
		if got := pcieEffectiveGBsPerLane(tc.gen); got != tc.want {
			t.Fatalf("pcieEffectiveGBsPerLane(%d) = %v, want %v", tc.gen, got, tc.want)
		}
	}
}

func TestMergeNvidiaNVLinkMetricsStates(t *testing.T) {
	nv := ParseNvidiaSMIQuery("0, 00000000:1C:00.0, GPU, vb, 0, 0, 0, 1, 0, 0, 0, 0, 0, drv\n")
	status := "GPU 0:\n\tLink 0: 25.781 GB/s\n\tLink 1: Inactive\n\tLink 2: 25.781 GB/s\n"
	errs := "GPU 0:\n\tLink 0: Replay Errors: 0\n\tLink 1: Recovery Errors: 0\n\tLink 2: CRC Errors: 7\n"
	MergeNvidiaNVLinkMetrics(nv, status, errs)
	if len(nv) != 1 || nv[0].Interconnect == nil {
		t.Fatalf("expected interconnect attached, got %+v", nv)
	}
	ic := nv[0].Interconnect
	if ic.Protocol != "NVLink" || ic.HealthStatus != "Degraded" {
		t.Fatalf("expected Degraded (inactive link + crc), got %+v", ic)
	}
	if ic.ActiveLinks != 2 || ic.TotalLinks != 3 || ic.TotalErrors != 7 || ic.TotalRetries != 0 {
		t.Fatalf("unexpected counters: %+v", ic)
	}
	if ic.LinkDetail != "25.8 GB/s/L" {
		t.Fatalf("unexpected link detail: %q", ic.LinkDetail)
	}

	// All links down -> Down.
	nv2 := ParseNvidiaSMIQuery("0, 00000000:1C:00.0, GPU, vb, 0, 0, 0, 1, 0, 0, 0, 0, 0, drv\n")
	MergeNvidiaNVLinkMetrics(nv2, "GPU 0:\n\tLink 0: N/A\n", "")
	if nv2[0].Interconnect == nil || nv2[0].Interconnect.HealthStatus != "Down" {
		t.Fatalf("expected Down state, got %+v", nv2[0].Interconnect)
	}

	// Healthy links, recovery errors present -> Degraded.
	nv3 := ParseNvidiaSMIQuery("0, 00000000:1C:00.0, GPU, vb, 0, 0, 0, 1, 0, 0, 0, 0, 0, drv\n")
	MergeNvidiaNVLinkMetrics(nv3, "GPU 0:\n\tLink 0: 25.781 GB/s\n\tLink 1: 25.781 GB/s\n",
		"GPU 0:\n\tLink 0: Recovery Errors: 1\n")
	if nv3[0].Interconnect == nil || nv3[0].Interconnect.HealthStatus != "Degraded" {
		t.Fatalf("expected Degraded (recovery errors), got %+v", nv3[0].Interconnect)
	}
}

func TestParseNvidiaTopoMatrixEdgeCases(t *testing.T) {
	// No header -> no links.
	if links := ParseNvidiaTopoMatrix("GPU0\t X \tNV2\n"); len(links) != 0 {
		t.Fatalf("expected no links without header, got %+v", links)
	}
	// SYS/Node/SOX links are not interesting peer links.
	out := "\tGPU0\tGPU1\tGPU2\n" +
		"GPU0\t X \tSYS\tNode\n" +
		"GPU1\tSYS\t X \tPIX\n"
	links := ParseNvidiaTopoMatrix(out)
	if len(links) != 1 || links[0].LinkType != "PIX" || links[0].FromIndex != 1 || links[0].ToIndex != 2 {
		t.Fatalf("unexpected links: %+v", links)
	}
}

func TestParseROCmSMIJSON(t *testing.T) {
	raw := []byte(`garbage prefix {"card1": {
		"PCI Bus": "0000:65:00.0",
		"Card Series": "AMD Instinct MI250X",
		"node": 1,
		"Temperature (Sensor edge) (C)": "45.5",
		"Average Graphics Package Power (W)": "250.123",
		"GPU use (%)": "33.5%",
		"VRAM Total Used Memory (B)": 1073741824,
		"VRAM Total Memory (B)": 17179869184
	}, "card0": {
		"PCI Bus": "0000:64:00.0",
		"Card Model": " Radeon RX 7900 ",
		"Temperature": "30",
		"GPU use (%)": 0
	}}`)
	metrics := ParseROCmSMIJSON(raw)
	if len(metrics) != 2 {
		t.Fatalf("expected 2 ROCm metrics, got %+v", metrics)
	}
	m0, m1 := metrics[0], metrics[1]
	if m0.Index != 0 || m1.Index != 1 {
		t.Fatalf("expected metrics sorted by index, got %+v", metrics)
	}
	if m1.Name != "AMD Instinct MI250X" || m1.BDF != "0000:65:00.0" || m1.TempC != 45.5 || m1.PowerW != 250.123 || m1.UtilGPU != 33.5 {
		t.Fatalf("unexpected card1 metric: %+v", m1)
	}
	if m1.MemUsedMB != 1024 || m1.MemTotalMB != 16384 {
		t.Fatalf("unexpected vram: %+v", m1)
	}
	if m1.UtilMem < 6 || m1.UtilMem > 7 {
		t.Fatalf("expected ~6.25%% util mem, got %v", m1.UtilMem)
	}
	if m0.Name != "Radeon RX 7900" || m0.TempC != 30 {
		t.Fatalf("unexpected card0 metric: %+v", m0)
	}

	if got := ParseROCmSMIJSON([]byte("no json here")); got != nil {
		t.Fatalf("expected nil for non-json, got %+v", got)
	}
	if got := ParseROCmSMIJSON([]byte("{invalid")); got != nil {
		t.Fatalf("expected nil for invalid json, got %+v", got)
	}
}

func TestGPUStringHelpers(t *testing.T) {
	if got := asString("plain"); got != "plain" {
		t.Fatalf("asString(string) = %q", got)
	}
	if got := asString(12.5); got != "12.5" {
		t.Fatalf("asString(float64) = %q", got)
	}
	if got := asString([]int{1}); got != "0" {
		t.Fatalf("asString(other) = %q", got)
	}
	if got := asFloat(3.25); got != 3.25 {
		t.Fatalf("asFloat(float64) = %v", got)
	}
	if got := asFloat("x"); got != 0 {
		t.Fatalf("asFloat(other) = %v", got)
	}

	for _, tc := range []struct{ in, want string }{
		{"", ""}, {"[N/A]", ""}, {"N/A", ""}, {"550.90", "550.90"},
	} {
		if got := cleanNA(tc.in); got != tc.want {
			t.Fatalf("cleanNA(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := parseFloatSafe("N/A"); got != 0 {
		t.Fatalf("parseFloatSafe(N/A) = %v", got)
	}
	if got := parseFloatSafe("12.5"); got != 12.5 {
		t.Fatalf("parseFloatSafe(12.5) = %v", got)
	}
	if got := parseUintSafe(""); got != 0 {
		t.Fatalf("parseUintSafe empty = %v", got)
	}
	if got := parseUintSafe("7"); got != 7 {
		t.Fatalf("parseUintSafe(7) = %v", got)
	}
}

func TestPCIVendorShortName(t *testing.T) {
	cases := map[string]string{
		"0x10de": "nvidia", "0x1002": "amd", "0x8086": "intel", "0x9999": "metax",
		"0x19E5": "huawei", "0x1D94": "hygon", "0xCAbc": "cambricon", "0x8086x": "drm", "": "drm",
	}
	for in, want := range cases {
		if got := pciVendorShortName(in); got != want {
			t.Fatalf("pciVendorShortName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTagVendorHelpers(t *testing.T) {
	ms := ParseNvidiaSMIQuery("0, 00000000:1C:00.0, GPU, vb, 0, 0, 0, 1, 0, 0, 0, 0, 0, drv\n")
	tagVendor(ms, "nvidia")
	if len(ms) != 1 || ms[0].Vendor != "nvidia" {
		t.Fatalf("tagVendor failed: %+v", ms)
	}
	links := tagLinkVendor([]GPUTopoLink{{FromIndex: 0, ToIndex: 1, LinkType: "NV2"}}, "metax")
	if len(links) != 1 || links[0].Vendor != "metax" {
		t.Fatalf("tagLinkVendor failed: %+v", links)
	}
}
