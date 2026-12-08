//go:build linux && (amd64 || arm64)

package topology

import (
	"encoding/binary"
	"fmt"
	"os"
	"sort"
	"strings"
	"syscall"
	"unsafe"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const (
	megaraidIoctlDev     = "/dev/megaraid_sas_ioctl_node"
	megasasIocSize       = 404
	megasasIocFirmware   = 0xC1944D01 // _IOWR('M', 1, struct megasas_iocpacket)
	mfiCmdDCMD           = 5
	mfiFrameDirRead      = 0x0010
	mrDcmdCtrlGetInfo    = 0x01010000
	mrDcmdPDGetList      = 0x02010000
	mrDcmdPDGetInfo      = 0x02020000
	mrDcmdLDGetList      = 0x03010000
	mrDcmdLDGetInfo      = 0x03020000
	megasasDefaultHostNo = 0
)

func collectMegaRAIDIoctl() []protocol.RAIDArray {
	if _, err := os.Stat(megaraidIoctlDev); err != nil {
		return nil
	}
	f, err := os.OpenFile(megaraidIoctlDev, os.O_RDWR, 0)
	if err != nil {
		f, err = os.OpenFile(megaraidIoctlDev, os.O_RDONLY, 0)
		if err != nil {
			return nil
		}
	}
	defer f.Close()

	fd := f.Fd()
	dcmd := func(opcode uint32, bufSize int, mbox [12]byte) ([]byte, byte, error) {
		buf := make([]byte, bufSize)
		var pkt [megasasIocSize]byte

		binary.LittleEndian.PutUint16(pkt[0:2], megasasDefaultHostNo)
		binary.LittleEndian.PutUint32(pkt[4:8], 40) // sgl_off inside frame
		binary.LittleEndian.PutUint32(pkt[8:12], 1) // sge_count

		// DCMD frame header starts at offset 20
		pkt[20] = mfiCmdDCMD
		pkt[22] = 0xff // cmd_status
		pkt[27] = 1    // sge_count
		binary.LittleEndian.PutUint16(pkt[36:38], mfiFrameDirRead)
		binary.LittleEndian.PutUint32(pkt[40:44], uint32(bufSize))
		binary.LittleEndian.PutUint32(pkt[44:48], opcode)
		copy(pkt[48:60], mbox[:])

		// sgl[0] starts at offset 148 (20 + 128)
		ptr := uint64(uintptr(unsafe.Pointer(&buf[0])))
		binary.LittleEndian.PutUint64(pkt[148:156], ptr)
		binary.LittleEndian.PutUint64(pkt[156:164], uint64(bufSize))

		_, _, errno := syscall.Syscall(
			syscall.SYS_IOCTL,
			fd,
			uintptr(megasasIocFirmware),
			uintptr(unsafe.Pointer(&pkt[0])),
		)
		// Keep buf alive across the syscall so GC cannot collect or move its backing array.
		if errno != 0 {
			return nil, pkt[22], errno
		}
		if pkt[22] != 0 {
			return nil, pkt[22], fmt.Errorf("megasas dcmd 0x%08x failed with status 0x%02x", opcode, pkt[22])
		}
		_ = buf[0]
		return buf, pkt[22], nil
	}

	var emptyMbox [12]byte
	ctrlBuf, _, _ := dcmd(mrDcmdCtrlGetInfo, 2048, emptyMbox)
	ldListBuf, _, err := dcmd(mrDcmdLDGetList, 4096, emptyMbox)
	if err != nil {
		return nil
	}
	pdListBuf, _, _ := dcmd(mrDcmdPDGetList, 8192, emptyMbox)

	var ldInfos = make(map[uint8][]byte)
	ldCount := int(binary.LittleEndian.Uint32(ldListBuf[0:4]))
	for i := 0; i < ldCount && 8+(i+1)*24 <= len(ldListBuf); i++ {
		targetID := ldListBuf[8+i*24]
		var mbox [12]byte
		mbox[0] = targetID
		if info, _, err := dcmd(mrDcmdLDGetInfo, 2048, mbox); err == nil {
			ldInfos[targetID] = info
		}
	}

	var pdInfos [][]byte
	if len(pdListBuf) >= 8 {
		pdCount := int(binary.LittleEndian.Uint32(pdListBuf[4:8]))
		for i := 0; i < pdCount && 8+(i+1)*24 <= len(pdListBuf); i++ {
			off := 8 + i*24
			devID := binary.LittleEndian.Uint16(pdListBuf[off : off+2])
			scsiType := pdListBuf[off+6]
			if scsiType != 0 {
				continue // only physical disk drives
			}
			var mbox [12]byte
			binary.LittleEndian.PutUint16(mbox[0:2], devID)
			if info, _, err := dcmd(mrDcmdPDGetInfo, 1024, mbox); err == nil {
				pdInfos = append(pdInfos, info)
			}
		}
	}

	return DecodeMegaRAIDBuffers(ctrlBuf, ldListBuf, ldInfos, pdInfos)
}

// DecodeMegaRAIDBuffers decodes raw MR_DCMD_* ioctl payloads into RAIDArray records.
func DecodeMegaRAIDBuffers(ctrlBuf, ldListBuf []byte, ldInfos map[uint8][]byte, pdInfos [][]byte) []protocol.RAIDArray {
	if len(ldListBuf) < 8 {
		return nil
	}
	ldCount := int(binary.LittleEndian.Uint32(ldListBuf[0:4]))
	if ldCount <= 0 {
		return nil
	}

	ctrlName := extractMegaRAIDProduct(ctrlBuf)

	var members []protocol.RAIDMember
	onlinePDs, failedPDs, sparePDs := 0, 0, 0
	for _, pdi := range pdInfos {
		if len(pdi) < 264 {
			continue
		}
		slot := pdi[259]
		fwState := binary.LittleEndian.Uint16(pdi[184:186])
		model := sanitizeASCII(pdi[12:36])
		serial := sanitizeASCII(pdi[40:48])
		rawSectors := binary.LittleEndian.Uint64(pdi[232:240])
		sizeText := formatHumanBytes(rawSectors * 512)

		var protoText string
		var tempC int
		if len(pdi) > 0x192 {
			media := pdi[0x172]
			intf := pdi[0x191]
			protoText = megaRAIDProtocol(intf, media)
			if t := int(pdi[0x192]); t >= 5 && t <= 120 {
				tempC = t
			}
		}

		stateLabel := megaRAIDPDState(fwState)
		switch fwState {
		case 0x0018: // Online
			onlinePDs++
		case 0x0002: // Hot Spare
			sparePDs++
		case 0x0010, 0x0014, 0x0001: // Failed / Offline / Unconf Bad
			failedPDs++
		}
		devLabel := model
		if devLabel == "" {
			devLabel = fmt.Sprintf("PD Slot %d", slot)
		}
		members = append(members, protocol.RAIDMember{
			Slot:     fmt.Sprintf("%d", slot),
			Device:   devLabel,
			State:    stateLabel,
			Model:    model,
			Serial:   serial,
			SizeText: sizeText,
			Protocol: protoText,
			TempC:    tempC,
		})
	}
	sort.Slice(members, func(i, j int) bool {
		return members[i].Slot < members[j].Slot
	})

	var arrays []protocol.RAIDArray
	for i := 0; i < ldCount && 8+(i+1)*24 <= len(ldListBuf); i++ {
		off := 8 + i*24
		targetID := ldListBuf[off]
		ldStateCode := ldListBuf[off+4]
		blocks := binary.LittleEndian.Uint64(ldListBuf[off+8 : off+16])
		bytesTotal := blocks * 512

		level := "raid"
		chunkText := ""
		ldName := fmt.Sprintf("VD %d", targetID)
		numDrives := 0
		if ldi, ok := ldInfos[targetID]; ok && len(ldi) >= 40 {
			if name := sanitizeASCII(ldi[12:28]); name != "" {
				ldName = name
			}
			prl := ldi[32]
			stripeLog := ldi[35]
			drivesPerSpan := int(ldi[36])
			spanDepth := int(ldi[37])
			if spanDepth <= 0 {
				spanDepth = 1
			}
			numDrives = drivesPerSpan * spanDepth
			level = megaRAIDLevel(prl, spanDepth)
			if stripeLog > 0 && stripeLog < 20 {
				chunkKB := (uint64(512) << stripeLog) / 1024
				chunkText = fmt.Sprintf("%dK", chunkKB)
			}
		}

		totalDisks := numDrives
		if totalDisks == 0 {
			totalDisks = len(members)
		}
		activeDisks := onlinePDs
		if activeDisks > totalDisks {
			activeDisks = totalDisks
		}

		arr := protocol.RAIDArray{
			Device:      fmt.Sprintf("megaraid:vd%d", targetID),
			Name:        ldName,
			Kind:        "hwraid",
			Level:       level,
			State:       megaRAIDLDState(ldStateCode),
			SizeText:    formatHumanBytes(bytesTotal),
			ChunkSize:   chunkText,
			Layout:      ctrlName,
			TotalDisks:  totalDisks,
			ActiveDisks: activeDisks,
			FailedDisks: failedPDs,
			SpareDisks:  sparePDs,
		}
		if ldCount == 1 {
			arr.Members = members
		}
		arrays = append(arrays, arr)
	}
	return arrays
}

func extractMegaRAIDProduct(ctrlBuf []byte) string {
	if len(ctrlBuf) < 104 {
		return "Broadcom MegaRAID"
	}
	// Check standard product string area (often contains "3108", "PERC", "MegaRAID")
	if raw := sanitizeASCII(ctrlBuf[24:104]); raw != "" {
		return raw
	}
	return "Broadcom / LSI MegaRAID"
}

func megaRAIDLevel(prl byte, spanDepth int) string {
	if spanDepth > 1 {
		switch prl {
		case 0:
			return "raid00"
		case 1:
			return "raid10"
		case 5:
			return "raid50"
		case 6:
			return "raid60"
		}
	}
	switch prl {
	case 0:
		return "raid0"
	case 1:
		return "raid1"
	case 5:
		return "raid5"
	case 6:
		return "raid6"
	default:
		return fmt.Sprintf("raid(%d)", prl)
	}
}

func megaRAIDLDState(code byte) string {
	switch code {
	case 0:
		return "Offline"
	case 1:
		return "Partially Degraded"
	case 2:
		return "Degraded"
	case 3:
		return "Optimal"
	default:
		return fmt.Sprintf("State(%d)", code)
	}
}

func megaRAIDPDState(fwState uint16) string {
	switch fwState {
	case 0x0000:
		return "Unconfigured Good"
	case 0x0001:
		return "Unconfigured Bad"
	case 0x0002:
		return "Hot Spare"
	case 0x0010:
		return "Failed"
	case 0x0011:
		return "Rebuild"
	case 0x0014:
		return "Offline"
	case 0x0018:
		return "Online"
	case 0x0020:
		return "JBOD"
	default:
		return fmt.Sprintf("0x%04x", fwState)
	}
}

func megaRAIDProtocol(intf, media byte) string {
	bus := ""
	switch intf {
	case 1:
		bus = "SCSI"
	case 2:
		bus = "SAS"
	case 3:
		bus = "SATA"
	case 4:
		bus = "FC"
	case 7:
		bus = "NVMe"
	}
	mediaLabel := "HDD"
	if media == 1 {
		mediaLabel = "SSD"
	}
	return strings.TrimSpace(bus + " " + mediaLabel)
}

func sanitizeASCII(b []byte) string {
	var out strings.Builder
	for _, c := range b {
		if c == 0 {
			break
		}
		if c >= 32 && c < 127 {
			out.WriteByte(c)
		}
	}
	return strings.Join(strings.Fields(out.String()), " ")
}

func formatHumanBytes(b uint64) string {
	if b == 0 {
		return ""
	}
	const unit = 1024.0
	val := float64(b)
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	idx := 0
	for val >= unit && idx < len(units)-1 {
		val /= unit
		idx++
	}
	return fmt.Sprintf("%.2f %s", val, units[idx])
}
