//go:build linux && (amd64 || arm64)

package topology

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const (
	megaraidIoctlDev   = "/dev/megaraid_sas_ioctl_node"
	megasasIocSize     = 404
	megasasIocFirmware = 0xC1944D01 // _IOWR('M', 1, struct megasas_iocpacket)
	mfiCmdDCMD         = 5
	mfiFrameDirRead    = 0x0010
	mrDcmdCtrlGetInfo  = 0x01010000
	mrDcmdPDGetList    = 0x02010000
	mrDcmdPDGetInfo    = 0x02020000
	mrDcmdLDGetList    = 0x03010000
	mrDcmdLDGetInfo    = 0x03020000
	mrDcmdCfgRead      = 0x04010000
)

func findMegaRAIDHostNumbers() []int {
	entries, err := os.ReadDir("/sys/class/scsi_host")
	if err != nil {
		return []int{0}
	}
	var hosts []int
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "host") {
			continue
		}
		num, err := strconv.Atoi(strings.TrimPrefix(name, "host"))
		if err != nil {
			continue
		}
		procName := readTrimmedFile(filepath.Join("/sys/class/scsi_host", name, "proc_name"))
		switch procName {
		case "megaraid_sas", "megaraid_mbox", "megaraid2":
			hosts = append(hosts, num)
		}
	}
	sort.Ints(hosts)
	return hosts
}

// MegaRAIDPDTarget identifies one physical drive behind a MegaRAID controller along with decoded baseline metadata.
type MegaRAIDPDTarget struct {
	HostNo     int
	DeviceID   uint16
	Controller string
	ArrayID    string
	Member     protocol.RAIDMember
}

func collectMegaRAIDIoctl() []protocol.RAIDArray {
	f, hostNos := openMegaRAIDIoctl()
	if f == nil {
		return nil
	}
	defer f.Close()

	fd := f.Fd()
	var all []protocol.RAIDArray
	for idx, hostNo := range hostNos {
		arrays, _ := collectMegaRAIDControllerAndTargets(fd, hostNo, idx, len(hostNos))
		all = append(all, arrays...)
	}
	return all
}

func collectMegaRAIDPDTargets() []MegaRAIDPDTarget {
	f, hostNos := openMegaRAIDIoctl()
	if f == nil {
		return nil
	}
	defer f.Close()

	fd := f.Fd()
	var targets []MegaRAIDPDTarget
	for idx, hostNo := range hostNos {
		_, ctrlTargets := collectMegaRAIDControllerAndTargets(fd, hostNo, idx, len(hostNos))
		targets = append(targets, ctrlTargets...)
	}
	return targets
}

func openMegaRAIDIoctl() (*os.File, []int) {
	if _, err := os.Stat(megaraidIoctlDev); err != nil {
		return nil, nil
	}
	hostNos := findMegaRAIDHostNumbers()
	if len(hostNos) == 0 {
		return nil, nil
	}
	f, err := os.OpenFile(megaraidIoctlDev, os.O_RDWR, 0)
	if err != nil {
		f, err = os.OpenFile(megaraidIoctlDev, os.O_RDONLY, 0)
		if err != nil {
			return nil, nil
		}
	}
	return f, hostNos
}

func collectMegaRAIDControllerAndTargets(fd uintptr, hostNo, ctrlIdx, ctrlCount int) ([]protocol.RAIDArray, []MegaRAIDPDTarget) {
	dcmd := func(opcode uint32, bufSize int, mbox [12]byte) ([]byte, byte, error) {
		buf := make([]byte, bufSize)
		var pkt [megasasIocSize]byte

		binary.LittleEndian.PutUint16(pkt[0:2], uint16(hostNo))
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
		// Keep DMA buffers reachable until after SYS_IOCTL returns.
		runtime.KeepAlive(buf)
		runtime.KeepAlive(&pkt)
		if errno != 0 {
			return nil, pkt[22], errno
		}
		if pkt[22] != 0 {
			return nil, pkt[22], fmt.Errorf("megasas dcmd 0x%08x failed with status 0x%02x", opcode, pkt[22])
		}
		return buf, pkt[22], nil
	}

	var emptyMbox [12]byte
	ctrlBuf, _, _ := dcmd(mrDcmdCtrlGetInfo, 2048, emptyMbox)
	ldListBuf, _, err := dcmd(mrDcmdLDGetList, 4096, emptyMbox)
	if err != nil {
		return nil, nil
	}
	pdListBuf, _, _ := dcmd(mrDcmdPDGetList, 8192, emptyMbox)
	cfgBuf, _, _ := dcmd(mrDcmdCfgRead, 65536, emptyMbox)
	if len(cfgBuf) >= 4 {
		if totalSize := int(binary.LittleEndian.Uint32(cfgBuf[0:4])); totalSize > len(cfgBuf) && totalSize <= 1024*1024 {
			if bigger, _, err := dcmd(mrDcmdCfgRead, totalSize, emptyMbox); err == nil {
				cfgBuf = bigger
			}
		}
	}

	ldInfos := make(map[uint8][]byte)
	ldCount := int(binary.LittleEndian.Uint32(ldListBuf[0:4]))
	for i := 0; i < ldCount && 8+(i+1)*24 <= len(ldListBuf); i++ {
		targetID := ldListBuf[8+i*24]
		var mbox [12]byte
		mbox[0] = targetID
		if info, _, err := dcmd(mrDcmdLDGetInfo, 2048, mbox); err == nil {
			ldInfos[targetID] = info
		}
	}

	pdInfos := make(map[uint16][]byte)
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
				pdInfos[devID] = info
			}
		}
	}

	arrays, pdArrays := decodeMegaRAIDWithPDMap(ctrlIdx, ctrlCount, ctrlBuf, ldListBuf, cfgBuf, ldInfos, pdInfos)
	ctrlName := extractMegaRAIDProduct(ctrlBuf)
	targets := make([]MegaRAIDPDTarget, 0, len(pdArrays.all))
	for _, dpd := range pdArrays.all {
		targets = append(targets, MegaRAIDPDTarget{
			HostNo:     hostNo,
			DeviceID:   dpd.devID,
			Controller: ctrlName,
			ArrayID:    pdArrays.devToArray[dpd.devID],
			Member:     dpd.member,
		})
	}
	return arrays, targets
}

type megaRAIDDecodeExtra struct {
	all        []decodedMegaRAIDPD
	devToArray map[uint16]string
}

type decodedMegaRAIDPD struct {
	devID   uint16
	fwState uint16
	slotNum int
	member  protocol.RAIDMember
}

// DecodeMegaRAIDBuffers decodes raw MR_DCMD_* ioctl payloads (single controller, without CFG_READ).
func DecodeMegaRAIDBuffers(ctrlBuf, ldListBuf []byte, ldInfos map[uint8][]byte, pdInfos [][]byte) []protocol.RAIDArray {
	pdByID := make(map[uint16][]byte, len(pdInfos))
	for i, pdi := range pdInfos {
		devID := uint16(i)
		if len(pdi) >= 2 {
			if rawID := binary.LittleEndian.Uint16(pdi[0:2]); rawID != 0 || len(pdInfos) == 1 {
				devID = rawID
			}
		}
		for {
			if _, exists := pdByID[devID]; !exists {
				break
			}
			devID++
		}
		pdByID[devID] = pdi
	}
	return DecodeMegaRAIDBuffersWithConfig(0, 1, ctrlBuf, ldListBuf, nil, ldInfos, pdByID)
}

// DecodeMegaRAIDBuffersWithConfig decodes MegaRAID controller, LD list, MR_DCMD_CFG_READ spans, and PD info payloads.
func DecodeMegaRAIDBuffersWithConfig(ctrlIdx, ctrlCount int, ctrlBuf, ldListBuf, cfgBuf []byte, ldInfos map[uint8][]byte, pdInfos map[uint16][]byte) []protocol.RAIDArray {
	arrays, _ := decodeMegaRAIDWithPDMap(ctrlIdx, ctrlCount, ctrlBuf, ldListBuf, cfgBuf, ldInfos, pdInfos)
	return arrays
}

func decodeMegaRAIDWithPDMap(ctrlIdx, ctrlCount int, ctrlBuf, ldListBuf, cfgBuf []byte, ldInfos map[uint8][]byte, pdInfos map[uint16][]byte) ([]protocol.RAIDArray, megaRAIDDecodeExtra) {
	extra := megaRAIDDecodeExtra{devToArray: make(map[uint16]string)}
	if len(ldListBuf) < 8 {
		return nil, extra
	}
	ldCount := int(binary.LittleEndian.Uint32(ldListBuf[0:4]))
	if ldCount <= 0 {
		return nil, extra
	}

	ctrlName := extractMegaRAIDProduct(ctrlBuf)
	vdPDMap := parseMegaRAIDConfigVDMembers(cfgBuf)

	decodedPDs := make(map[uint16]decodedMegaRAIDPD, len(pdInfos))
	var allPDs []decodedMegaRAIDPD
	for devID, pdi := range pdInfos {
		if len(pdi) < 264 {
			continue
		}
		slot := int(pdi[259])
		fwState := binary.LittleEndian.Uint16(pdi[184:186])
		model := sanitizeASCII(pdi[12:36])
		serial := sanitizeASCII(pdi[40:60])

		// MR_PD_INFO.rawSize is reported in logical userDataBlockSize sectors (404..406 when exposed, else 512).
		sectorBytes := uint64(512)
		if len(pdi) >= 406 {
			if uds := binary.LittleEndian.Uint16(pdi[404:406]); uds == 4096 || uds == 512 {
				sectorBytes = uint64(uds)
			}
		}
		rawSectors := binary.LittleEndian.Uint64(pdi[232:240])
		sizeText := formatHumanBytes(rawSectors * sectorBytes)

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

		devLabel := model
		if devLabel == "" {
			devLabel = fmt.Sprintf("PD Slot %d", slot)
		}
		dpd := decodedMegaRAIDPD{
			devID:   devID,
			fwState: fwState,
			slotNum: slot,
			member: protocol.RAIDMember{
				Slot:     fmt.Sprintf("%d", slot),
				Device:   devLabel,
				State:    megaRAIDPDState(fwState),
				Model:    model,
				Serial:   serial,
				SizeText: sizeText,
				Protocol: protoText,
				TempC:    tempC,
			},
		}
		decodedPDs[devID] = dpd
		allPDs = append(allPDs, dpd)
	}
	sort.Slice(allPDs, func(i, j int) bool {
		if allPDs[i].slotNum != allPDs[j].slotNum {
			return allPDs[i].slotNum < allPDs[j].slotNum
		}
		return allPDs[i].devID < allPDs[j].devID
	})
	extra.all = allPDs

	var arrays []protocol.RAIDArray
	for i := 0; i < ldCount && 8+(i+1)*24 <= len(ldListBuf); i++ {
		off := 8 + i*24
		targetID := ldListBuf[off]
		ldStateCode := ldListBuf[off+4]
		blocks := binary.LittleEndian.Uint64(ldListBuf[off+8 : off+16])
		// LD_LIST size is in 512B blocks unless LD_INFO exposes 4K userDataBlockSize; handle both gracefully.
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

		// Prefer exact per-VD PD list from MR_DCMD_CFG_READ; fall back to all PDs only for single-VD hosts without CFG_READ.
		var vdPDs []decodedMegaRAIDPD
		if mappedIDs, ok := vdPDMap[targetID]; ok && len(mappedIDs) > 0 {
			for _, id := range mappedIDs {
				if dpd, exists := decodedPDs[id]; exists {
					vdPDs = append(vdPDs, dpd)
				}
			}
			sort.Slice(vdPDs, func(a, b int) bool {
				if vdPDs[a].slotNum != vdPDs[b].slotNum {
					return vdPDs[a].slotNum < vdPDs[b].slotNum
				}
				return vdPDs[a].devID < vdPDs[b].devID
			})
		} else if ldCount == 1 {
			vdPDs = allPDs
		}

		onlinePDs, failedPDs, sparePDs := 0, 0, 0
		members := make([]protocol.RAIDMember, 0, len(vdPDs))
		for _, dpd := range vdPDs {
			members = append(members, dpd.member)
			switch dpd.fwState {
			case 0x0018:
				onlinePDs++
			case 0x0002:
				sparePDs++
			case 0x0010, 0x0014, 0x0001:
				failedPDs++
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

		devIDStr := fmt.Sprintf("megaraid:vd%d", targetID)
		if ctrlCount > 1 {
			devIDStr = fmt.Sprintf("megaraid:c%d:vd%d", ctrlIdx, targetID)
		}
		for _, dpd := range vdPDs {
			extra.devToArray[dpd.devID] = devIDStr
		}

		arr := protocol.RAIDArray{
			Device:      devIDStr,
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
			Members:     members,
		}
		arrays = append(arrays, arr)
	}
	return arrays, extra
}

// parseMegaRAIDConfigVDMembers parses MR_CONFIG_DATA returned by MR_DCMD_CFG_READ (0x04010000)
// to map each LD targetId -> slice of member physical deviceIds across all spans.
func parseMegaRAIDConfigVDMembers(cfg []byte) map[uint8][]uint16 {
	if len(cfg) < 32 {
		return nil
	}
	arrayCount := int(binary.LittleEndian.Uint16(cfg[4:6]))
	arrayLen := int(binary.LittleEndian.Uint16(cfg[6:8]))
	logDrvCount := int(binary.LittleEndian.Uint16(cfg[8:10]))
	logDrvLen := int(binary.LittleEndian.Uint16(cfg[10:12]))
	if arrayCount <= 0 || arrayLen < 64 || logDrvCount <= 0 || logDrvLen < 88 {
		return nil
	}

	const headerLen = 32
	arraysStart := headerLen
	ldsStart := arraysStart + arrayCount*arrayLen
	if ldsStart+logDrvCount*logDrvLen > len(cfg) {
		return nil
	}

	arrPDs := make(map[uint16][]uint16, arrayCount)
	for a := 0; a < arrayCount; a++ {
		abuf := cfg[arraysStart+a*arrayLen : arraysStart+(a+1)*arrayLen]
		numDrives := int(abuf[8])
		arrayRef := binary.LittleEndian.Uint16(abuf[10:12])
		var pdIDs []uint16
		maxSlots := (len(abuf) - 32) / 8
		if numDrives > 0 && numDrives < maxSlots {
			maxSlots = numDrives
		}
		for p := 0; p < maxSlots; p++ {
			off := 32 + p*8
			devID := binary.LittleEndian.Uint16(abuf[off : off+2])
			if devID == 0xFFFF {
				continue
			}
			pdIDs = append(pdIDs, devID)
		}
		arrPDs[arrayRef] = pdIDs
	}

	out := make(map[uint8][]uint16, logDrvCount)
	for l := 0; l < logDrvCount; l++ {
		lbuf := cfg[ldsStart+l*logDrvLen : ldsStart+(l+1)*logDrvLen]
		targetID := lbuf[0]
		spanDepth := int(lbuf[37])
		if spanDepth <= 0 {
			spanDepth = 1
		}
		maxSpans := (len(lbuf) - 64) / 24
		if spanDepth > maxSpans {
			spanDepth = maxSpans
		}
		seen := make(map[uint16]bool)
		var devIDs []uint16
		for s := 0; s < spanDepth; s++ {
			spanOff := 64 + s*24
			arrRef := binary.LittleEndian.Uint16(lbuf[spanOff+16 : spanOff+18])
			for _, id := range arrPDs[arrRef] {
				if !seen[id] {
					seen[id] = true
					devIDs = append(devIDs, id)
				}
			}
		}
		if len(devIDs) > 0 {
			out[targetID] = devIDs
		}
	}
	return out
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
