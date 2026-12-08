//go:build linux && (amd64 || arm64)

package topology

import (
	"encoding/binary"
	"testing"
)

func TestDecodeMegaRAIDBuffers(t *testing.T) {
	ctrlBuf := make([]byte, 128)
	copy(ctrlBuf[24:104], "AVAGO MegaRAID SAS 9361-8i\x00")

	ldListBuf := make([]byte, 64)
	binary.LittleEndian.PutUint32(ldListBuf[0:4], 1)
	off := 8
	ldListBuf[off] = 0   // targetID
	ldListBuf[off+4] = 3 // Optimal
	const blocks uint64 = 5855313920
	binary.LittleEndian.PutUint64(ldListBuf[off+8:off+16], blocks)

	ldInfo := make([]byte, 64)
	copy(ldInfo[12:28], "RAID6_VOL\x00")
	ldInfo[32] = 6 // PRL = raid6
	ldInfo[35] = 9 // 512 << 9 = 256K
	ldInfo[36] = 7 // drivesPerSpan
	ldInfo[37] = 1 // spanDepth

	pd1 := make([]byte, 512)
	copy(pd1[12:36], "SEAGATE ST600MM0208\x00")
	copy(pd1[40:48], "W0M03206")
	binary.LittleEndian.PutUint64(pd1[232:240], 1172123568) // ~558.91 GiB
	binary.LittleEndian.PutUint16(pd1[184:186], 0x0018)     // Online
	pd1[259] = 1
	pd1[0x172] = 0  // HDD
	pd1[0x191] = 2  // SAS
	pd1[0x192] = 22 // 22 C

	pd2 := make([]byte, 272)
	copy(pd2[12:44], "SEAGATE ST600MM0208\x00")
	binary.LittleEndian.PutUint16(pd2[184:186], 0x0002) // Hot Spare
	pd2[259] = 7

	arrays := DecodeMegaRAIDBuffers(ctrlBuf, ldListBuf, map[uint8][]byte{0: ldInfo}, [][]byte{pd1, pd2})
	if len(arrays) != 1 {
		t.Fatalf("expected 1 array, got %d", len(arrays))
	}

	got := arrays[0]
	if got.Device != "megaraid:vd0" || got.Name != "RAID6_VOL" {
		t.Fatalf("unexpected device/name: %+v", got)
	}
	if got.Kind != "hwraid" || got.Level != "raid6" || got.State != "Optimal" {
		t.Fatalf("unexpected array metadata: %+v", got)
	}
	if got.ChunkSize != "256K" || got.SizeText != "2.73 TiB" || got.Layout != "AVAGO MegaRAID SAS 9361-8i" {
		t.Fatalf("unexpected size/chunk/layout: %+v", got)
	}
	if got.TotalDisks != 7 || got.ActiveDisks != 1 || got.SpareDisks != 1 {
		t.Fatalf("unexpected disk counts: %+v", got)
	}
	if len(got.Members) != 2 {
		t.Fatalf("expected 2 members, got %d", len(got.Members))
	}
	if got.Members[0].Slot != "1" || got.Members[0].Device != "SEAGATE ST600MM0208" || got.Members[0].State != "Online" {
		t.Fatalf("unexpected member 0: %+v", got.Members[0])
	}
	if got.Members[0].Serial != "W0M03206" || got.Members[0].Protocol != "SAS HDD" || got.Members[0].TempC != 22 || got.Members[0].SizeText != "558.91 GiB" {
		t.Fatalf("unexpected member 0 rich fields: %+v", got.Members[0])
	}
	if got.Members[1].Slot != "7" || got.Members[1].State != "Hot Spare" {
		t.Fatalf("unexpected member 1: %+v", got.Members[1])
	}
}

func TestDecodeMegaRAIDMultiVDAndMultiControllerWithCFGRead(t *testing.T) {
	ctrlBuf := make([]byte, 128)
	copy(ctrlBuf[24:104], "Broadcom 9560-16i\x00")

	// 2 logical drives: VD 0 (2 disks) and VD 1 (2 disks, including slot 10 to test numeric sort)
	ldListBuf := make([]byte, 8+2*24)
	binary.LittleEndian.PutUint32(ldListBuf[0:4], 2)
	ldListBuf[8] = 0
	ldListBuf[8+4] = 3
	binary.LittleEndian.PutUint64(ldListBuf[16:24], 2000000)
	ldListBuf[32] = 1
	ldListBuf[32+4] = 2 // Degraded
	binary.LittleEndian.PutUint64(ldListBuf[40:48], 4000000)

	ld0 := make([]byte, 64)
	copy(ld0[12:28], "OS_MIRROR\x00")
	ld0[32] = 1
	ld0[36] = 2
	ld0[37] = 1
	ld1 := make([]byte, 64)
	copy(ld1[12:28], "DATA_VOL\x00")
	ld1[32] = 1
	ld1[36] = 2
	ld1[37] = 1

	mkPD := func(devID uint16, slot byte, fw uint16, uds uint16, blocks uint64, serial string) []byte {
		b := make([]byte, 512)
		binary.LittleEndian.PutUint16(b[0:2], devID)
		copy(b[12:36], "SAMSUNG MZQL2\x00")
		copy(b[40:60], serial)
		binary.LittleEndian.PutUint16(b[184:186], fw)
		binary.LittleEndian.PutUint64(b[232:240], blocks)
		b[259] = slot
		if uds > 0 {
			binary.LittleEndian.PutUint16(b[404:406], uds)
		}
		return b
	}

	pdByID := map[uint16][]byte{
		10: mkPD(10, 0, 0x0018, 512, 2000000, "S10"),
		11: mkPD(11, 1, 0x0018, 512, 2000000, "S11"),
		20: mkPD(20, 2, 0x0018, 4096, 250000000, "S20_4KN"), // 4Kn drive
		21: mkPD(21, 10, 0x0010, 4096, 250000000, "S21_FAIL"),
	}

	// Build MR_CONFIG_DATA: 2 arrays (288B each) + 2 LDs (256B each)
	const arrLen, ldLen = 288, 256
	cfg := make([]byte, 32+2*arrLen+2*ldLen)
	binary.LittleEndian.PutUint32(cfg[0:4], uint32(len(cfg)))
	binary.LittleEndian.PutUint16(cfg[4:6], 2)
	binary.LittleEndian.PutUint16(cfg[6:8], arrLen)
	binary.LittleEndian.PutUint16(cfg[8:10], 2)
	binary.LittleEndian.PutUint16(cfg[10:12], ldLen)

	// Array 0 (arrayRef=0) -> devID 10, 11
	a0 := cfg[32:]
	a0[8] = 2
	binary.LittleEndian.PutUint16(a0[10:12], 0)
	binary.LittleEndian.PutUint16(a0[32:34], 10)
	binary.LittleEndian.PutUint16(a0[40:42], 11)

	// Array 1 (arrayRef=1) -> devID 20, 21
	a1 := cfg[32+arrLen:]
	a1[8] = 2
	binary.LittleEndian.PutUint16(a1[10:12], 1)
	binary.LittleEndian.PutUint16(a1[32:34], 21)
	binary.LittleEndian.PutUint16(a1[40:42], 20)

	// LD 0 -> target 0, arrayRef 0; LD 1 -> target 1, arrayRef 1
	l0 := cfg[32+2*arrLen:]
	l0[0] = 0
	l0[37] = 1
	binary.LittleEndian.PutUint16(l0[64+16:64+18], 0)
	l1 := cfg[32+2*arrLen+ldLen:]
	l1[0] = 1
	l1[37] = 1
	binary.LittleEndian.PutUint16(l1[64+16:64+18], 1)

	arrays := DecodeMegaRAIDBuffersWithConfig(1, 2, ctrlBuf, ldListBuf, cfg, map[uint8][]byte{0: ld0, 1: ld1}, pdByID)
	if len(arrays) != 2 {
		t.Fatalf("expected 2 arrays on multi-VD CFG_READ, got %d", len(arrays))
	}
	if arrays[0].Device != "megaraid:c1:vd0" || len(arrays[0].Members) != 2 || arrays[0].FailedDisks != 0 {
		t.Fatalf("unexpected VD 0: %+v", arrays[0])
	}
	if arrays[1].Device != "megaraid:c1:vd1" || len(arrays[1].Members) != 2 || arrays[1].FailedDisks != 1 || arrays[1].ActiveDisks != 1 {
		t.Fatalf("unexpected VD 1: %+v", arrays[1])
	}
	// Verify numeric slot sorting ("2" before "10") and 4Kn size (250000000 * 4096 = ~953.67 GiB)
	if arrays[1].Members[0].Slot != "2" || arrays[1].Members[1].Slot != "10" || arrays[1].Members[0].SizeText != "953.67 GiB" {
		t.Fatalf("expected numeric slot order + 4Kn size, got %+v", arrays[1].Members)
	}
}
