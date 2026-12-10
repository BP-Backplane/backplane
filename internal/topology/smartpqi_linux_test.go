//go:build linux && (amd64 || arm64)

package topology

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

func TestNormalizeSCSIRaidLevel(t *testing.T) {
	cases := map[string]string{
		"RAID-1(1+0)": "raid10",
		"RAID-5":      "raid5",
		"RAID 6":      "raid6",
		"RAID-0":      "raid0",
		"RAID-1":      "raid1",
	}
	for in, want := range cases {
		if got := NormalizeSCSIRaidLevel(in); got != want {
			t.Fatalf("NormalizeSCSIRaidLevel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseCISSExtendedPhysicalLUNCountAndHandles(t *testing.T) {
	buf := make([]byte, 8+7*24)
	binary.BigEndian.PutUint32(buf[0:4], uint32(7*24))
	for i := 0; i < 6; i++ {
		off := 8 + i*24
		buf[off+6] = byte(i)
		buf[off+7] = 0x01
		buf[off+16] = 1 // physical disk
		buf[off+20] = byte(i + 2)
		buf[off+23] = byte(i)
	}
	buf[8+6*24+16] = 6 // controller

	if got := ParseCISSExtendedPhysicalLUNCount(buf); got != 6 {
		t.Fatalf("expected 6 physical disks, got %d", got)
	}
	luns := ParseCISSExtendedPhysicalLUNs(buf)
	if luns[3].BMICIndex != 3 || luns[3].AIOHandle != ([4]byte{5, 0, 0, 3}) {
		t.Fatalf("unexpected LUN[3]: %+v", luns[3])
	}
}

func TestParseBMICIdentifyPhysicalDevice(t *testing.T) {
	buf := make([]byte, bmicIDPhysSize)
	binary.LittleEndian.PutUint16(buf[2:4], 512)
	binary.LittleEndian.PutUint32(buf[4:8], 0xFFFFFFFF)
	copy(buf[0x0C:0x34], "ATA     ST16000NM000J-2T                ")
	copy(buf[0x34:0x5C], "            ZR5BKN21                    ")
	copy(buf[0x5C:0x64], "SN02    ")
	buf[0x66] = 0
	copy(buf[0x70:0x72], "C1")
	buf[0x72] = 0
	buf[0x73] = 4
	binary.LittleEndian.PutUint32(buf[0x74:0x78], 7200)
	buf[0x78] = 1 // SATA
	// ~16 TB = 31251759104 blocks * 512
	binary.LittleEndian.PutUint64(buf[0x7A:0x82], 31251759104)
	buf[0x700] = 36
	binary.LittleEndian.PutUint16(buf[0x742:0x744], 12450)

	pd := ParseBMICIdentifyPhysicalDevice(buf)
	if pd == nil {
		t.Fatal("expected parsed physical disk")
	}
	if pd.Model != "ST16000NM000J-2T" || pd.Serial != "ZR5BKN21" || pd.Firmware != "SN02" {
		t.Fatalf("unexpected identity: %+v", pd)
	}
	if pd.Slot != "C1 · Bay 4" || pd.Protocol != "SATA HDD · 7200 RPM" {
		t.Fatalf("unexpected slot/protocol: %+v", pd)
	}
	if pd.TempC != 36 || pd.PowerOnHours != 12450 || pd.State != "Online" {
		t.Fatalf("unexpected telemetry: %+v", pd)
	}
	if pd.CapacityBytes != 31251759104*512 {
		t.Fatalf("unexpected capacity: %d", pd.CapacityBytes)
	}

	// Verify rpm=1 (non-rotating media per ACS/SBC standard) classifies as SSD, and VPD 0xFF falls back cleanly.
	ssdBuf := make([]byte, bmicIDPhysSize)
	binary.LittleEndian.PutUint16(ssdBuf[2:4], 512)
	copy(ssdBuf[0x0C:0x34], "ATA     SAMSUNG MZ7L3960")
	binary.LittleEndian.PutUint32(ssdBuf[0x74:0x78], 1)
	ssdBuf[0x78] = 1
	ssd := ParseBMICIdentifyPhysicalDevice(ssdBuf)
	if ssd == nil || !ssd.IsSSD || ssd.Protocol != "SATA SSD" {
		t.Fatalf("expected SATA SSD for rpm=1, got %+v", ssd)
	}
	if got := ParseCISSVPDLVStatus([]byte{0, cissVPDLVStatus, 0, 8, 0xFF, 0, 0, 0}); got != "" {
		t.Fatalf("expected empty fallback for VPD status 0xFF, got %q", got)
	}
}

func TestParseCISSRaidMapAndAssign(t *testing.T) {
	// Build a raid_map with 2 unique AIO handles and 512-sector (256 KiB) strip
	rmBuf := make([]byte, 64+4*8)
	binary.LittleEndian.PutUint32(rmBuf[0:4], uint32(len(rmBuf)))
	binary.LittleEndian.PutUint32(rmBuf[4:8], 512)
	binary.LittleEndian.PutUint16(rmBuf[18:20], 512) // 256 KiB
	binary.LittleEndian.PutUint16(rmBuf[36:38], 1)   // data
	binary.LittleEndian.PutUint16(rmBuf[38:40], 1)   // mirror
	binary.LittleEndian.PutUint16(rmBuf[40:42], 2)   // rows
	binary.LittleEndian.PutUint16(rmBuf[42:44], 1)   // layout maps
	copy(rmBuf[64:68], []byte{0x04, 0x00, 0x11, 0x02})
	copy(rmBuf[72:76], []byte{0x06, 0x00, 0x11, 0x04})
	copy(rmBuf[80:84], []byte{0x04, 0x00, 0x11, 0x02})
	copy(rmBuf[88:92], []byte{0x06, 0x00, 0x11, 0x04})

	rm := ParseCISSRaidMap(rmBuf)
	if rm == nil || len(rm.AIOHandles) != 2 || rm.StripSizeBytes != 262144 {
		t.Fatalf("unexpected raid map: %+v", rm)
	}

	phys := []smartPQIPhysDisk{
		{BMICIndex: 0, AIOHandle: [4]byte{0x04, 0x00, 0x11, 0x02}, Model: "SAMSUNG MZ7L3960", Serial: "S0", CapacityBytes: 960197124096, Protocol: "SATA SSD", DeviceType: 1, IsSSD: true, State: "Online", Slot: "C0 · Bay 0"},
		{BMICIndex: 1, AIOHandle: [4]byte{0x06, 0x00, 0x11, 0x04}, Model: "SAMSUNG MZ7L3960", Serial: "S1", CapacityBytes: 960197124096, Protocol: "SATA SSD", DeviceType: 1, IsSSD: true, State: "Online", Slot: "C0 · Bay 1"},
		{BMICIndex: 2, Model: "ST16000NM000J-2T", Serial: "Z2", CapacityBytes: 16000900661248, Protocol: "SATA HDD · 7200 RPM", DeviceType: 1, IsSSD: false, State: "Online", Slot: "C0 · Bay 2"},
		{BMICIndex: 3, Model: "ST16000NM000J-2T", Serial: "Z3", CapacityBytes: 16000900661248, Protocol: "SATA HDD · 7200 RPM", DeviceType: 1, IsSSD: false, State: "Online", Slot: "C0 · Bay 3"},
		{BMICIndex: 4, Model: "ST16000NM000J-2T", Serial: "Z4", CapacityBytes: 16000900661248, Protocol: "SATA HDD · 7200 RPM", DeviceType: 1, IsSSD: false, State: "Online", Slot: "C1 · Bay 4"},
		{BMICIndex: 5, Model: "ST16000NM000J-2T", Serial: "Z5", CapacityBytes: 16000900661248, Protocol: "SATA HDD · 7200 RPM", DeviceType: 1, IsSSD: false, State: "Online", Slot: "C1 · Bay 5"},
	}

	vols := []scsiRaidVol{
		{volBytes: 960156950528, array: protocol.RAIDArray{Device: "/dev/sda", Kind: "hwraid", Level: "raid10", State: "Optimal"}},
		{volBytes: 48002634874880, array: protocol.RAIDArray{Device: "/dev/sdb", Kind: "hwraid", Level: "raid5", State: "Optimal"}},
	}

	// Simulate sda using CISS_GET_RAID_MAP and sdb using geometry fallback (nil raidMap)
	AssignSmartPQIDisksToArrays(vols, []*smartPQIRaidMap{rm, nil}, phys)

	if vols[0].array.TotalDisks != 2 || vols[0].array.Members[0].Serial != "S0" || vols[0].array.Members[1].Serial != "S1" {
		t.Fatalf("unexpected sda members: %+v", vols[0].array)
	}
	if vols[0].array.ChunkSize != "256.00 KiB" {
		t.Fatalf("unexpected sda chunk size: %q", vols[0].array.ChunkSize)
	}
	if vols[1].array.TotalDisks != 4 || vols[1].array.Members[0].Serial != "Z2" || vols[1].array.Members[3].Serial != "Z5" {
		t.Fatalf("unexpected sdb members: %+v", vols[1].array)
	}
}

func TestSmartPQIInferredMembersAndDerivedState(t *testing.T) {
	phys := []smartPQIPhysDisk{
		{BMICIndex: 0, AIOHandle: [4]byte{1, 0, 0, 1}, CapacityBytes: 960197124096, State: "Online"},
		{BMICIndex: 1, AIOHandle: [4]byte{1, 0, 0, 2}, CapacityBytes: 960197124096, State: "Fault (3)"},
		{BMICIndex: 2, CapacityBytes: 16000900661248, State: "Online"},
		{BMICIndex: 3, CapacityBytes: 16000900661248, State: "Online"},
	}
	rm := &smartPQIRaidMap{AIOHandles: [][4]byte{{1, 0, 0, 1}, {1, 0, 0, 2}}}
	vols := []scsiRaidVol{
		{volBytes: 960156950528, array: protocol.RAIDArray{Device: "/dev/sda", Level: "raid1", State: "Unknown"}},
		{volBytes: 16000900661248, array: protocol.RAIDArray{Device: "/dev/sdb", Level: "raid1", State: "Unknown"}},
	}
	AssignSmartPQIDisksToArrays(vols, []*smartPQIRaidMap{rm, nil}, phys)
	for i := range vols {
		DeriveVolumeStateFromMembers(&vols[i].array)
	}
	a := vols[0].array
	if a.State != "Degraded" || a.StateSource != "members" || a.ActiveDisks != 1 || a.FailedDisks != 1 {
		t.Fatalf("expected degraded derived state for sda, got %+v", a)
	}
	b := vols[1].array
	if len(b.Members) == 0 || !b.Members[0].Inferred {
		t.Fatalf("expected inferred members for sdb, got %+v", b.Members)
	}
	if b.State != "Unknown" || b.StateSource != "" {
		t.Fatalf("inferred members must not produce a derived state, got %+v", b)
	}

	none := []scsiRaidVol{
		{volBytes: 0, array: protocol.RAIDArray{Device: "/dev/sdc"}},
		{volBytes: 0, array: protocol.RAIDArray{Device: "/dev/sdd"}},
	}
	AssignSmartPQIDisksToArrays(none, []*smartPQIRaidMap{nil, nil}, phys[:1])
	if none[0].array.ControllerDisks != 1 || strings.Contains(none[0].array.Layout, "块") {
		t.Fatalf("expected structured controller disk count, got %+v", none[0].array)
	}
}
