package topology

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseLspciMM(t *testing.T) {
	out := `0000:00:02.0 "VGA compatible controller" "NVIDIA Corporation" "GV100 [Tesla P40]"
0000:00:17.0 "SATA controller" "Intel Corporation" "C620 Series Chipset SATA Controller"
0000:33:00.0 "PCI bridge" "PLX Technology" "PEX 8747"
`
	m := ParseLspciMM(out)
	if len(m) != 3 {
		t.Fatalf("expected 3 lspci entries, got %d: %+v", len(m), m)
	}
	e := m["0000:00:02.0"]
	if e.ClassName != "VGA compatible controller" || e.VendorName != "NVIDIA Corporation" || e.DeviceName != "GV100 [Tesla P40]" {
		t.Fatalf("unexpected entry: %+v", e)
	}

	// Malformed / degenerate lines must be skipped, not panic.
	bad := "\n   \nnoseparator\nshort \"only two\"\n0000:00:03.0 \"Host bridge\" \"Intel\"\n"
	m2 := ParseLspciMM(bad)
	if len(m2) != 0 {
		t.Fatalf("expected malformed lines skipped, got %+v", m2)
	}
}

func TestParseQuotedFields(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"simple", `"Class" "Vendor" "Device"`, []string{"Class", "Vendor", "Device"}},
		{"with spaces", `"Host bridge" "Intel Corporation" "Xeon E5 v4"`, []string{"Host bridge", "Intel Corporation", "Xeon E5 v4"}},
		{"unquoted ignored", `prefix "Vendor" "Device" suffix`, []string{"Vendor", "Device"}},
		{"empty quotes", `"" "" ""`, []string{"", "", ""}},
		{"unclosed quote drops tail", `"Class" "Vendor`, []string{"Class"}},
		{"escaped quote inside", `"a\"b" "V" "D"`, []string{`a"b`, "V", "D"}},
		{"backslash outside quotes literal", `C:\path "V" "D"`, []string{"V", "D"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseQuotedFields(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d fields %q, want %d %q", len(got), got, len(tc.want), tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("field %d: got %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestCalculatePCIeMaxGBps(t *testing.T) {
	cases := []struct {
		name  string
		speed string
		width int
		want  float64
	}{
		{"gen6", "64.0 GT/s PCIe", 16, 7.877 * 16},
		{"gen5", "32.0 GT/s", 16, 3.938 * 16},
		{"gen4 lowercase", "16.0 gt/s", 8, 1.969 * 8},
		{"gen3", "8.0 GT/s PCIe", 16, 0.985 * 16},
		{"gen2", "5.0 GT/s", 4, 0.5 * 4},
		{"gen1", "2.5 GT/s", 1, 0.25},
		{"unknown speed", "Unknown", 16, 0},
		{"empty speed", "", 16, 0},
		{"zero width", "8.0 GT/s", 0, 0},
		{"negative width", "8.0 GT/s", -4, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CalculatePCIeMaxGBps(tc.speed, tc.width)
			if diff := got - tc.want; diff > 1e-9 || diff < -1e-9 {
				t.Fatalf("CalculatePCIeMaxGBps(%q,%d) = %v, want %v", tc.speed, tc.width, got, tc.want)
			}
		})
	}
}

func TestShortSwitchName(t *testing.T) {
	cases := []struct {
		name string
		dev  PCIDevice
		want string
	}{
		{
			"full product name",
			PCIDevice{DeviceName: "PEX9781 97-Lane, 25-Port PCIe Gen 3 (8.0 GT/s) ExpressFabric Switch"},
			"PEX9781",
		},
		{
			"generic device hex with vendor",
			PCIDevice{VendorName: "PLX Technology, Inc.", DeviceName: "Device 9781"},
			"PLX Switch 9781",
		},
		{
			"short name kept",
			PCIDevice{DeviceName: "PEX8796"},
			"PEX8796",
		},
		{
			"empty name falls back to bdf",
			PCIDevice{BDF: "0000:18:00.0"},
			"PCIe Switch 0000:18:00.0",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShortSwitchName(tc.dev); got != tc.want {
				t.Fatalf("ShortSwitchName(%+v) = %q, want %q", tc.dev, got, tc.want)
			}
		})
	}
}

func TestIsPCIeSwitchBridge(t *testing.T) {
	cases := []struct {
		name string
		dev  PCIDevice
		want bool
	}{
		{"plx by vendor id", PCIDevice{Class: "0x060400", VendorID: "0x10b5"}, true},
		{"broadcom by vendor id", PCIDevice{Class: "0x0604", VendorID: "0x1000"}, true},
		{"name keyword pex", PCIDevice{Class: "0x060400", VendorID: "0x8086", DeviceName: "Xeon PCIe Switch"}, true},
		{"name keyword expressfabric", PCIDevice{Class: "0x060400", DeviceName: "ExpressFabric Switch", VendorName: "Broadcom"}, true},
		{"name keyword pci express switch", PCIDevice{Class: "0x060400", VendorName: "ACME", DeviceName: "PCI Express Switch Upstream"}, true},
		{"wrong class", PCIDevice{Class: "0x030200", VendorID: "0x10b5"}, false},
		{"bridge class unknown vendor", PCIDevice{Class: "0x060400", VendorID: "0x8086", VendorName: "Intel", DeviceName: "Xeon E5 Root Port"}, false},
		{"empty", PCIDevice{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsPCIeSwitchBridge(tc.dev); got != tc.want {
				t.Fatalf("IsPCIeSwitchBridge(%+v) = %v, want %v", tc.dev, got, tc.want)
			}
		})
	}
}

func TestParseDMIDIMMsPMemDetection(t *testing.T) {
	out := `Handle 0x1100, DMI type 17, 84 bytes
Memory Device
	Locator: CPU_D1
	Size: 128 GB
	Type: NVDIMM
	Memory Technology: Persistent
	Non-volatile Size: 128 GB
	Volatile Size: 0 GB

Memory Device
	Locator: CPU_A1
	Size: 32 GB
	Type: DDR4
	Memory Technology: DRAM
	Non-volatile Size: None

Memory Device
	Locator: CPU_B1
	Size: 64 GB
	Type: DDR5
	Memory Technology: DRAM
	Non-volatile Size: 0 Byte

Memory Device
	Locator: CPU_C1
	Size: 32 GB
	Type: DDR5
	Non-volatile Size: 64 GB
`
	dimms := ParseDMIDIMMs(out)
	if len(dimms) != 4 {
		t.Fatalf("expected 4 DIMMs, got %d", len(dimms))
	}
	if !dimms[0].IsPMem {
		t.Fatalf("NVDIMM type should be pmem: %+v", dimms[0])
	}
	if dimms[1].IsPMem {
		t.Fatalf("plain DRAM should not be pmem: %+v", dimms[1])
	}
	if dimms[2].IsPMem {
		t.Fatalf("0-byte non-volatile size should not be pmem: %+v", dimms[2])
	}
	if !dimms[3].IsPMem {
		t.Fatalf("non-zero non-volatile size should be pmem: %+v", dimms[3])
	}
}

func TestMatchSlotForDeviceNoMatch(t *testing.T) {
	dev := PCIDevice{BDF: "0000:99:00.0", AncestorBDFs: []string{"0000:98:00.0"}}
	if got := MatchSlotForDevice(dev, nil); got != nil {
		t.Fatalf("expected nil for empty slots, got %+v", got)
	}
	slots := []PCIeSlot{{Designation: "S1", BusAddress: "0000:00:00.0"}}
	if got := MatchSlotForDevice(dev, slots); got != nil {
		t.Fatalf("expected nil for unrelated slot, got %+v", got)
	}
}

func TestReadTrimmedAndReadInt(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	if got := readTrimmed(filepath.Join(dir, "missing")); got != "" {
		t.Fatalf("missing file should read empty, got %q", got)
	}
	if got := readTrimmed(write("pad", "  0x1234\n")); got != "0x1234" {
		t.Fatalf("expected trimmed value, got %q", got)
	}
	if got := readInt(filepath.Join(dir, "missing"), -1); got != -1 {
		t.Fatalf("missing file should fall back, got %d", got)
	}
	if got := readInt(write("num", " 42 \n"), -1); got != 42 {
		t.Fatalf("expected 42, got %d", got)
	}
	if got := readInt(write("garbage", "not-a-number"), 7); got != 7 {
		t.Fatalf("garbage should fall back, got %d", got)
	}
}
