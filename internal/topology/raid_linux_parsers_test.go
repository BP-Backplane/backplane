package topology

import (
	"os"
	"path/filepath"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestMegaRAIDLevelMatrix(t *testing.T) {
	cases := []struct {
		prl  byte
		span int
		want string
	}{
		{0, 1, "raid0"}, {1, 1, "raid1"}, {5, 1, "raid5"}, {6, 1, "raid6"},
		{0, 2, "raid00"}, {1, 2, "raid10"}, {5, 2, "raid50"}, {6, 2, "raid60"},
		{3, 1, "raid(3)"}, {7, 2, "raid(7)"},
	}
	for _, tc := range cases {
		if got := megaRAIDLevel(tc.prl, tc.span); got != tc.want {
			t.Fatalf("megaRAIDLevel(%d, %d) = %q, want %q", tc.prl, tc.span, got, tc.want)
		}
	}
}

func TestMegaRAIDLDState(t *testing.T) {
	cases := map[byte]string{
		0: "Offline", 1: "Partially Degraded", 2: "Degraded", 3: "Optimal", 9: "State(9)",
	}
	for code, want := range cases {
		if got := megaRAIDLDState(code); got != want {
			t.Fatalf("megaRAIDLDState(%d) = %q, want %q", code, got, want)
		}
	}
}

func TestMegaRAIDPDState(t *testing.T) {
	cases := map[uint16]string{
		0x0000: "Unconfigured Good", 0x0001: "Unconfigured Bad", 0x0002: "Hot Spare",
		0x0010: "Failed", 0x0011: "Rebuild", 0x0014: "Offline", 0x0018: "Online", 0x0020: "JBOD",
		0x0099: "0x0099",
	}
	for fw, want := range cases {
		if got := megaRAIDPDState(fw); got != want {
			t.Fatalf("megaRAIDPDState(%#04x) = %q, want %q", fw, got, want)
		}
	}
}

func TestMegaRAIDProtocol(t *testing.T) {
	cases := []struct {
		intf, media byte
		want        string
	}{
		{2, 0, "SAS HDD"}, {2, 1, "SAS SSD"}, {3, 1, "SATA SSD"}, {1, 0, "SCSI HDD"},
		{4, 1, "FC SSD"}, {7, 1, "NVMe SSD"}, {0, 0, "HDD"}, {9, 1, "SSD"},
	}
	for _, tc := range cases {
		if got := megaRAIDProtocol(tc.intf, tc.media); got != tc.want {
			t.Fatalf("megaRAIDProtocol(%d,%d) = %q, want %q", tc.intf, tc.media, got, tc.want)
		}
	}
}

func TestExtractMegaRAIDProduct(t *testing.T) {
	if got := extractMegaRAIDProduct(make([]byte, 16)); got != "Broadcom MegaRAID" {
		t.Fatalf("unexpected short-buffer product: %q", got)
	}
	buf := make([]byte, 128)
	copy(buf[24:104], "AVAGO MegaRAID 3108 PCIE\x00garbage\xff")
	if got := extractMegaRAIDProduct(buf); got != "AVAGO MegaRAID 3108 PCIE" {
		t.Fatalf("unexpected product: %q", got)
	}
	if got := extractMegaRAIDProduct(make([]byte, 128)); got != "Broadcom / LSI MegaRAID" {
		t.Fatalf("unexpected empty product: %q", got)
	}
}

func TestExpectedUsableCapacity(t *testing.T) {
	const unit = uint64(1 << 40)
	cases := []struct {
		level string
		n     int
		bytes uint64
		want  uint64
		ok    bool
	}{
		{"raid0", 3, unit, 3 * unit, true},
		{"raid0", 0, unit, 0, false},
		{"raid0", 3, 0, 0, false},
		{"raid1", 2, unit, unit, true},
		{"raid1", 1, unit, 0, false},
		{"raid10", 4, unit, 2 * unit, true},
		{"raid10", 3, unit, 0, false},
		{"raid5", 3, unit, 2 * unit, true},
		{"raid5", 2, unit, 0, false},
		{"raid4", 3, unit, 2 * unit, true},
		{"raid6", 4, unit, 2 * unit, true},
		{"raid6", 3, unit, 0, false},
		{"raid50", 6, unit, 4 * unit, true},
		{"raid50", 5, unit, 0, false},
		{"raid60", 8, unit, 4 * unit, true},
		{"raid60", 7, unit, 0, false},
		{"hotspare", 3, unit, 0, false},
	}
	for _, tc := range cases {
		got, ok := expectedUsableCapacity(tc.level, tc.n, tc.bytes)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("expectedUsableCapacity(%q,%d,%d) = %d,%v want %d,%v", tc.level, tc.n, tc.bytes, got, ok, tc.want, tc.ok)
		}
	}
}

func TestParseCISSVPDLVStatus(t *testing.T) {
	build := func(status byte) []byte {
		buf := make([]byte, 16)
		buf[1] = cissVPDLVStatus
		buf[4] = status
		return buf
	}
	cases := []struct {
		status byte
		want   string
	}{
		{0, "Optimal"}, {1, "Failed"}, {2, "Not Configured"}, {3, "Degraded"},
		{4, "Ready For Recovery"}, {5, "Recovering"}, {6, "Wrong Drive Replaced"},
		{7, "Connection Problem"}, {8, "Overheating"}, {9, "Overheating"},
		{10, "Expanding"}, {12, "Expanding"}, {0xFF, ""}, {11, ""}, {200, ""},
	}
	for _, tc := range cases {
		if got := ParseCISSVPDLVStatus(build(tc.status)); got != tc.want {
			t.Fatalf("ParseCISSVPDLVStatus(%d) = %q, want %q", tc.status, got, tc.want)
		}
	}
	if got := ParseCISSVPDLVStatus(make([]byte, 4)); got != "" {
		t.Fatalf("expected empty for short buffer")
	}
	wrongPage := make([]byte, 16)
	if got := ParseCISSVPDLVStatus(wrongPage); got != "" {
		t.Fatalf("expected empty for wrong VPD page")
	}
}

func TestDeriveVolumeStateFromMembers(t *testing.T) {
	// Controller-reported state wins: never overridden.
	arr0 := &protocol.RAIDArray{State: "Optimal", StateSource: "controller"}
	DeriveVolumeStateFromMembers(arr0)
	if arr0.State != "Optimal" || arr0.StateSource != "controller" {
		t.Fatalf("controller state should win: %+v", arr0)
	}
	// Empty members: untouched.
	arr1 := &protocol.RAIDArray{}
	DeriveVolumeStateFromMembers(arr1)
	if arr1.State != "" {
		t.Fatalf("expected untouched state, got %q", arr1.State)
	}
	// All online -> Optimal.
	arr2 := &protocol.RAIDArray{Members: []protocol.RAIDMember{
		{Device: "PD0", State: "Online"}, {Device: "PD1", State: "ONLINE"},
	}}
	DeriveVolumeStateFromMembers(arr2)
	if arr2.State != "Optimal" || arr2.StateSource != "members" {
		t.Fatalf("expected Optimal, got %+v", arr2)
	}
	// All faulted -> Failed.
	arr3 := &protocol.RAIDArray{Members: []protocol.RAIDMember{
		{Device: "PD0", State: "Fault (1)"}, {Device: "PD1", State: "Fault (2)"},
	}}
	DeriveVolumeStateFromMembers(arr3)
	if arr3.State != "Failed" {
		t.Fatalf("expected Failed, got %+v", arr3)
	}
	// Mixed -> Degraded.
	arr4 := &protocol.RAIDArray{Members: []protocol.RAIDMember{
		{Device: "PD0", State: "Online"}, {Device: "PD1", State: "Fault (3)"},
	}}
	DeriveVolumeStateFromMembers(arr4)
	if arr4.State != "Degraded" {
		t.Fatalf("expected Degraded, got %+v", arr4)
	}
	// Unknown member state: no conclusion.
	arr5 := &protocol.RAIDArray{Members: []protocol.RAIDMember{
		{Device: "PD0", State: "Online"}, {Device: "PD1", State: "Rebuild"},
	}}
	DeriveVolumeStateFromMembers(arr5)
	if arr5.State != "" || arr5.StateSource != "" {
		t.Fatalf("expected untouched state for unknown member, got %+v", arr5)
	}
	// Inferred members: no conclusion.
	arr6 := &protocol.RAIDArray{Members: []protocol.RAIDMember{
		{Device: "PD0", State: "Online", Inferred: true},
	}}
	DeriveVolumeStateFromMembers(arr6)
	if arr6.State != "" {
		t.Fatalf("expected untouched state for inferred members, got %+v", arr6)
	}
}

func TestReadBlockTempFromSysfs(t *testing.T) {
	dir := t.TempDir()
	hwmon := filepath.Join(dir, "device", "hwmon", "hwmon0")
	if err := os.MkdirAll(hwmon, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := readBlockTempFromSysfs(dir); got != 0 {
		t.Fatalf("expected 0 for missing sensors, got %d", got)
	}
	if err := os.WriteFile(filepath.Join(hwmon, "temp1_input"), []byte("37250\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readBlockTempFromSysfs(dir); got != 37 {
		t.Fatalf("expected 37°C, got %d", got)
	}
	// Implausible readings are skipped.
	if err := os.WriteFile(filepath.Join(hwmon, "temp1_input"), []byte("1000"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readBlockTempFromSysfs(dir); got != 0 {
		t.Fatalf("expected 0 for out-of-range temp, got %d", got)
	}
}

func TestReadBlockSerialFromSysfs(t *testing.T) {
	dir := t.TempDir()
	dev := filepath.Join(dir, "device")
	if err := os.MkdirAll(dev, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := readBlockSerialFromSysfs(dir); got != "" {
		t.Fatalf("expected empty serial, got %q", got)
	}
	if err := os.WriteFile(filepath.Join(dev, "serial"), []byte(" WIRE-123 \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readBlockSerialFromSysfs(dir); got != "WIRE-123" {
		t.Fatalf("expected WIRE-123, got %q", got)
	}
	// wwid fallback when serial file is missing.
	dir2 := t.TempDir()
	dev2 := filepath.Join(dir2, "device")
	if err := os.MkdirAll(dev2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dev2, "wwid"), []byte("naa.abc123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readBlockSerialFromSysfs(dir2); got != "naa.abc123" {
		t.Fatalf("expected wwid fallback, got %q", got)
	}
}

func TestSummarizeTempSliceAndContainsStr(t *testing.T) {
	if v, txt := summarizeTempSlice(nil); v != 0 || txt != "" {
		t.Fatalf("expected empty summary, got %d %q", v, txt)
	}
	if v, txt := summarizeTempSlice([]int{40}); v != 40 || txt != "40°C" {
		t.Fatalf("unexpected single temp: %d %q", v, txt)
	}
	if v, txt := summarizeTempSlice([]int{40, 33, 47, 39}); v != 47 || txt != "33–47°C" {
		t.Fatalf("unexpected range: %d %q", v, txt)
	}
	if !containsStr([]string{"a", "b"}, "b") || containsStr([]string{"a"}, "c") || containsStr(nil, "a") {
		t.Fatalf("unexpected containsStr result")
	}
}
