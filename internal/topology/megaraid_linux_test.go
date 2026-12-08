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
