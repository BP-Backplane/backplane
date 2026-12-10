//go:build linux && (amd64 || arm64)

package topology

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

const (
	sgIOCtl         = 0x2285
	sgDxferFromDev  = -3
	cissReadOp      = 0xC0
	cissReportPhys  = 0xC3
	cissGetRaidMap  = 0xC8
	bmicReadOp      = 0x26
	bmicIdentifyPD  = 0x15
	scsiInquiryOp   = 0x12
	cissVPDLVStatus = 0xC1
	bmicIDPhysSize  = 2560
)

type smartPQIPhysDisk struct {
	BMICIndex     uint16
	AIOHandle     [4]byte
	Model         string
	Serial        string
	Firmware      string
	CapacityBytes uint64
	Slot          string
	Protocol      string
	State         string
	DeviceType    uint8
	IsSSD         bool
	TempC         int
	PowerOnHours  int
}

type smartPQIRaidMap struct {
	AIOHandles     [][4]byte
	StripSizeBytes uint64
}

type scsiRaidVol struct {
	hostNum  string
	procName string
	model    string
	fw       string
	sgPath   string
	volBytes uint64
	array    protocol.RAIDArray
}

// collectSCSIHostRAID discovers hardware RAID logical volumes exposed via Linux SCSI sysfs (e.g. smartpqi, hpsa).
func collectSCSIHostRAID() []protocol.RAIDArray {
	entries, err := os.ReadDir("/sys/bus/scsi/devices")
	if err != nil {
		return nil
	}

	hostVols := make(map[string][]scsiRaidVol)
	hostOrder := make([]string, 0)

	for _, entry := range entries {
		devKey := entry.Name()
		// Expected SCSI address format: host:channel:target:lun (e.g. 14:1:0:0)
		colonIdx := strings.IndexByte(devKey, ':')
		if colonIdx <= 0 {
			continue
		}
		hostNum := devKey[:colonIdx]
		hostDir := filepath.Join("/sys/class/scsi_host", "host"+hostNum)
		procName := readTrimmedFile(filepath.Join(hostDir, "proc_name"))
		if procName == "" || procName == "megaraid_sas" {
			// MegaRAID arrays are handled in richer detail by storcli / megaraid_sas ioctl.
			continue
		}

		devDir := filepath.Join("/sys/bus/scsi/devices", devKey)
		if readTrimmedFile(filepath.Join(devDir, "type")) != "0" {
			continue
		}
		rawRaid := readTrimmedFile(filepath.Join(devDir, "raid_level"))
		if rawRaid == "" || strings.EqualFold(rawRaid, "N/A") {
			continue
		}

		blockName := firstDirEntryName(filepath.Join(devDir, "block"))
		if blockName == "" {
			continue
		}
		sectorsStr := readTrimmedFile(filepath.Join("/sys/block", blockName, "size"))
		sectors, _ := strconv.ParseUint(sectorsStr, 10, 64)
		volBytes := sectors * 512
		sizeText := ""
		if volBytes > 0 {
			sizeText = formatHumanBytes(volBytes)
		}

		model := readTrimmedFile(filepath.Join(hostDir, "model"))
		if model == "" {
			model = procName
		}
		fw := readTrimmedFile(filepath.Join(hostDir, "firmware_version"))

		// SCSI "running" only means the LUN is reachable; it says nothing about RAID health.
		// Real volume status comes from the controller (CISS VPD) or is derived from member disks later.
		stateRaw := readTrimmedFile(filepath.Join(devDir, "state"))
		state := "Unknown"
		stateSource := ""
		switch strings.ToLower(stateRaw) {
		case "running", "":
		case "offline":
			state = "Offline"
			stateSource = "scsi"
		default:
			state = stateRaw
			stateSource = "scsi"
		}

		sgName := firstDirEntryName(filepath.Join(devDir, "scsi_generic"))
		sgPath := ""
		if sgName != "" {
			sgPath = "/dev/" + sgName
		}

		isCISS := procName == "smartpqi" || procName == "hpsa" || procName == "cciss"
		if isCISS && sgPath != "" && stateSource == "" {
			if lvState := queryCISSVPDLVStatus(sgPath); lvState != "" {
				state = lvState
				stateSource = "controller"
			}
		}

		var metaParts []string
		metaParts = append(metaParts, model)
		if fw != "" {
			metaParts = append(metaParts, "FW "+fw)
		}
		metaParts = append(metaParts, rawRaid)

		volName := readTrimmedFile(filepath.Join(devDir, "model"))
		if volName == "" {
			volName = "Logical Volume"
		}

		if _, exists := hostVols[hostNum]; !exists {
			hostOrder = append(hostOrder, hostNum)
		}
		hostVols[hostNum] = append(hostVols[hostNum], scsiRaidVol{
			hostNum:  hostNum,
			procName: procName,
			model:    model,
			fw:       fw,
			sgPath:   sgPath,
			volBytes: volBytes,
			array: protocol.RAIDArray{
				Device:   "/dev/" + blockName,
				Name:     fmt.Sprintf("%s (%s)", volName, blockName),
				Kind:     "hwraid",
				Level:    NormalizeSCSIRaidLevel(rawRaid),
				State:    state,
				SizeText: sizeText,
				Layout:   strings.Join(metaParts, " · "),

				StateSource: stateSource,
			},
		})
	}

	var arrays []protocol.RAIDArray
	for _, hostNum := range hostOrder {
		vols := hostVols[hostNum]
		if len(vols) == 0 {
			continue
		}
		if vols[0].procName == "smartpqi" || vols[0].procName == "hpsa" || vols[0].procName == "cciss" {
			physDisks := querySmartPQIPhysicalDisks(hostNum)
			raidMaps := make([]*smartPQIRaidMap, len(vols))
			for i := range vols {
				if vols[i].sgPath != "" {
					raidMaps[i] = queryCISSRaidMap(vols[i].sgPath)
				}
			}
			AssignSmartPQIDisksToArrays(vols, raidMaps, physDisks)
			for i := range vols {
				DeriveVolumeStateFromMembers(&vols[i].array)
			}
		}
		for _, v := range vols {
			arrays = append(arrays, v.array)
		}
	}

	sort.Slice(arrays, func(i, j int) bool {
		return arrays[i].Device < arrays[j].Device
	})
	return arrays
}

// AssignSmartPQIDisksToArrays maps physical drives from SmartPQI BMIC onto logical volumes,
// using CISS_GET_RAID_MAP handles first and deterministic capacity/RAID-geometry matching as fallback.
func AssignSmartPQIDisksToArrays(vols []scsiRaidVol, raidMaps []*smartPQIRaidMap, physDisks []smartPQIPhysDisk) {
	if len(vols) == 0 {
		return
	}
	if len(physDisks) == 0 {
		return
	}

	byAIO := make(map[[4]byte]int, len(physDisks))
	for idx, pd := range physDisks {
		if pd.AIOHandle != ([4]byte{}) {
			byAIO[pd.AIOHandle] = idx
		}
	}

	used := make([]bool, len(physDisks))

	// Pass 1: exact hardware aio_handle matching from CISS_GET_RAID_MAP.
	for i := range vols {
		if i >= len(raidMaps) || raidMaps[i] == nil {
			continue
		}
		rm := raidMaps[i]
		if rm.StripSizeBytes > 0 {
			vols[i].array.ChunkSize = formatHumanBytes(rm.StripSizeBytes)
		}
		var matched []int
		seenIdx := make(map[int]bool)
		for _, h := range rm.AIOHandles {
			pdIdx, ok := byAIO[h]
			if !ok || seenIdx[pdIdx] {
				continue
			}
			seenIdx[pdIdx] = true
			matched = append(matched, pdIdx)
		}
		if len(matched) > 0 {
			for _, idx := range matched {
				used[idx] = true
			}
			applyMembersToVolume(&vols[i].array, physDisks, matched, false)
		}
	}

	// Pass 2: geometry/capacity matching for unassigned logical volumes when AIO/SmartPath map isn't exposed.
	// These assignments are heuristic and flagged as inferred.
	for i := range vols {
		if len(vols[i].array.Members) > 0 || vols[i].volBytes == 0 {
			continue
		}
		matched := matchUnassignedDisksByGeometry(vols[i].array.Level, vols[i].volBytes, physDisks, used)
		if len(matched) > 0 {
			for _, idx := range matched {
				used[idx] = true
			}
			applyMembersToVolume(&vols[i].array, physDisks, matched, true)
		}
	}

	// Pass 3: if exactly one unassigned volume remains and unused physical disks remain, attach them
	// (heuristic: they may include spares/JBOD, so they are flagged as inferred).
	unassignedVolIdx := -1
	unassignedVolCount := 0
	for i := range vols {
		if len(vols[i].array.Members) == 0 {
			unassignedVolIdx = i
			unassignedVolCount++
		}
	}
	if unassignedVolCount == 1 {
		var rem []int
		for idx := range physDisks {
			if !used[idx] {
				rem = append(rem, idx)
			}
		}
		if len(rem) > 0 {
			applyMembersToVolume(&vols[unassignedVolIdx].array, physDisks, rem, true)
			return
		}
	}

	// Volumes whose members could not be resolved only get the controller-wide disk count;
	// the frontend renders the label.
	for i := range vols {
		if len(vols[i].array.Members) == 0 {
			vols[i].array.ControllerDisks = len(physDisks)
		}
	}
}

// DeriveVolumeStateFromMembers fills in a volume state the controller did not report, using only
// member disks whose assignment came from the controller's own mapping table (not inferred ones).
func DeriveVolumeStateFromMembers(arr *protocol.RAIDArray) {
	if arr.StateSource != "" || len(arr.Members) == 0 {
		return
	}
	online, faulted := 0, 0
	for _, m := range arr.Members {
		if m.Inferred {
			return
		}
		switch {
		case strings.EqualFold(m.State, "Online"):
			online++
		case strings.HasPrefix(strings.ToLower(m.State), "fault"):
			faulted++
		default:
			return // a member in an unknown state means we can't conclude anything
		}
	}
	switch {
	case faulted == 0 && online == len(arr.Members):
		arr.State = "Optimal"
	case online == 0:
		arr.State = "Failed"
	default:
		arr.State = "Degraded"
	}
	arr.StateSource = "members"
}

func applyMembersToVolume(arr *protocol.RAIDArray, physDisks []smartPQIPhysDisk, indices []int, inferred bool) {
	sort.Slice(indices, func(i, j int) bool {
		return physDisks[indices[i]].BMICIndex < physDisks[indices[j]].BMICIndex
	})
	members := make([]protocol.RAIDMember, 0, len(indices))
	active := 0
	failed := 0
	for _, idx := range indices {
		pd := physDisks[idx]
		slot := pd.Slot
		if slot == "" {
			slot = fmt.Sprintf("PD%d", pd.BMICIndex)
		}
		devLabel := fmt.Sprintf("PD %d", pd.BMICIndex)
		if pd.Model != "" {
			devLabel = pd.Model
		}
		members = append(members, protocol.RAIDMember{
			Slot:         slot,
			Device:       devLabel,
			State:        pd.State,
			Model:        pd.Model,
			Serial:       pd.Serial,
			SizeText:     formatHumanBytes(pd.CapacityBytes),
			Protocol:     pd.Protocol,
			TempC:        pd.TempC,
			PowerOnHours: pd.PowerOnHours,
			Inferred:     inferred,
		})
		switch {
		case strings.EqualFold(pd.State, "Online"):
			active++
		case strings.HasPrefix(strings.ToLower(pd.State), "fault"):
			failed++
		}
	}
	arr.Members = members
	arr.TotalDisks = len(members)
	arr.ActiveDisks = active
	arr.FailedDisks = failed
}

type pdGroup struct {
	capGiB   uint64
	devType  uint8
	isSSD    bool
	avgBytes uint64
	indices  []int
}

func matchUnassignedDisksByGeometry(level string, volBytes uint64, physDisks []smartPQIPhysDisk, used []bool) []int {
	var groups []*pdGroup
	groupMap := make(map[string]*pdGroup)

	for idx, pd := range physDisks {
		if used[idx] || pd.CapacityBytes == 0 {
			continue
		}
		capGiB := pd.CapacityBytes / (1 << 30)
		key := fmt.Sprintf("%d:%d:%v", capGiB, pd.DeviceType, pd.IsSSD)
		g, ok := groupMap[key]
		if !ok {
			g = &pdGroup{capGiB: capGiB, devType: pd.DeviceType, isSSD: pd.IsSSD}
			groupMap[key] = g
			groups = append(groups, g)
		}
		g.indices = append(g.indices, idx)
	}

	bestScore := math.MaxFloat64
	var bestIndices []int
	ambiguous := false

	for _, g := range groups {
		var total uint64
		for _, idx := range g.indices {
			total += physDisks[idx].CapacityBytes
		}
		avgCap := total / uint64(len(g.indices))
		usable, ok := expectedUsableCapacity(level, len(g.indices), avgCap)
		if !ok || usable == 0 {
			continue
		}
		relErr := math.Abs(float64(usable)-float64(volBytes)) / float64(volBytes)
		if relErr <= 0.12 {
			if math.Abs(relErr-bestScore) < 0.005 {
				ambiguous = true
			} else if relErr < bestScore {
				bestScore = relErr
				bestIndices = append([]int(nil), g.indices...)
				ambiguous = false
			}
		}
	}

	if ambiguous {
		return nil
	}
	return bestIndices
}

func expectedUsableCapacity(level string, n int, driveBytes uint64) (uint64, bool) {
	if n <= 0 || driveBytes == 0 {
		return 0, false
	}
	switch level {
	case "raid0":
		return uint64(n) * driveBytes, true
	case "raid1":
		if n < 2 {
			return 0, false
		}
		return driveBytes, true
	case "raid10":
		if n < 2 || n%2 != 0 {
			return 0, false
		}
		return uint64(n/2) * driveBytes, true
	case "raid5", "raid4":
		if n < 3 {
			return 0, false
		}
		return uint64(n-1) * driveBytes, true
	case "raid6":
		if n < 4 {
			return 0, false
		}
		return uint64(n-2) * driveBytes, true
	case "raid50":
		if n < 6 {
			return 0, false
		}
		return uint64(n-2) * driveBytes, true
	case "raid60":
		if n < 8 {
			return 0, false
		}
		return uint64(n-4) * driveBytes, true
	default:
		return 0, false
	}
}

// NormalizeSCSIRaidLevel maps sysfs raid_level labels (e.g. "RAID-1(1+0)", "RAID-5") into canonical levels.
func NormalizeSCSIRaidLevel(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, " ", "")
	switch {
	case strings.HasPrefix(s, "raid-1(1+0)") || strings.HasPrefix(s, "raid1(1+0)") || strings.HasPrefix(s, "raid-10") || s == "raid10":
		return "raid10"
	case strings.HasPrefix(s, "raid-50") || s == "raid50":
		return "raid50"
	case strings.HasPrefix(s, "raid-60") || s == "raid60":
		return "raid60"
	case strings.HasPrefix(s, "raid-0") || s == "raid0":
		return "raid0"
	case strings.HasPrefix(s, "raid-1") || s == "raid1":
		return "raid1"
	case strings.HasPrefix(s, "raid-5") || s == "raid5":
		return "raid5"
	case strings.HasPrefix(s, "raid-6") || s == "raid6":
		return "raid6"
	default:
		return strings.ReplaceAll(s, "-", "")
	}
}

func readTrimmedFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func firstDirEntryName(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return ""
	}
	return entries[0].Name()
}

func findSmartPQICtrlSG(hostNum string) (raidSG, adapterSG string) {
	entries, err := os.ReadDir("/sys/bus/scsi/devices")
	if err != nil {
		return "", ""
	}
	prefix := hostNum + ":"
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		devDir := filepath.Join("/sys/bus/scsi/devices", entry.Name())
		scsiType := readTrimmedFile(filepath.Join(devDir, "type"))
		if scsiType != "12" && scsiType != "13" {
			continue
		}
		sgName := firstDirEntryName(filepath.Join(devDir, "scsi_generic"))
		if sgName == "" {
			continue
		}
		sgPath := "/dev/" + sgName
		if scsiType == "12" && raidSG == "" {
			raidSG = sgPath
		} else if scsiType == "13" && adapterSG == "" {
			adapterSG = sgPath
		}
	}
	if raidSG == "" {
		raidSG = adapterSG
	}
	if adapterSG == "" {
		adapterSG = raidSG
	}
	return raidSG, adapterSG
}

type cissPhysLUN struct {
	BMICIndex uint16
	AIOHandle [4]byte
}

// querySmartPQIPhysicalDisks queries physical drive inventory via CISS_REPORT_PHYSICAL_LUNS (0xC3)
// and BMIC_IDENTIFY_PHYSICAL_DEVICE (0x15).
func querySmartPQIPhysicalDisks(hostNum string) []smartPQIPhysDisk {
	raidSG, adapterSG := findSmartPQICtrlSG(hostNum)
	if raidSG == "" && adapterSG == "" {
		return nil
	}

	var luns []cissPhysLUN
	for _, sg := range []string{raidSG, adapterSG} {
		if sg == "" {
			continue
		}
		luns = queryCISSPhysicalLUNs(sg)
		if len(luns) > 0 {
			break
		}
	}
	if len(luns) == 0 {
		return nil
	}

	out := make([]smartPQIPhysDisk, 0, len(luns))
	for _, lun := range luns {
		pd, ok := queryBMICIdentifyPhysicalDevice(raidSG, lun.BMICIndex)
		if !ok {
			pd = &smartPQIPhysDisk{
				BMICIndex: lun.BMICIndex,
				State:     "Unknown",
			}
		}
		pd.BMICIndex = lun.BMICIndex
		pd.AIOHandle = lun.AIOHandle
		out = append(out, *pd)
	}
	return out
}

type sgIoHdr struct {
	InterfaceID    int32
	DxferDirection int32
	CmdLen         uint8
	MxSbLen        uint8
	IovecCount     uint16
	DxferLen       uint32
	Dxferp         uintptr
	Cmdp           uintptr
	Sbp            uintptr
	Timeout        uint32
	Flags          uint32
	PackID         int32
	Pad0           [4]byte
	UsrPtr         uintptr
	Status         uint8
	MaskedStatus   uint8
	MsgStatus      uint8
	SbLenWr        uint8
	HostStatus     uint16
	DriverStatus   uint16
	Resid          int32
	Duration       uint32
	Info           uint32
	Pad1           [4]byte
}

func execSGRead(sgPath string, cdb []byte, bufSize int) ([]byte, bool) {
	f, err := os.OpenFile(sgPath, os.O_RDWR, 0)
	if err != nil {
		f, err = os.OpenFile(sgPath, os.O_RDONLY, 0)
		if err != nil {
			return nil, false
		}
	}
	defer f.Close()

	buf := make([]byte, bufSize)
	sense := make([]byte, 64)
	hdr := sgIoHdr{
		InterfaceID:    'S',
		DxferDirection: sgDxferFromDev,
		CmdLen:         uint8(len(cdb)),
		MxSbLen:        uint8(len(sense)),
		DxferLen:       uint32(bufSize),
		Dxferp:         uintptr(unsafe.Pointer(&buf[0])),
		Cmdp:           uintptr(unsafe.Pointer(&cdb[0])),
		Sbp:            uintptr(unsafe.Pointer(&sense[0])),
		Timeout:        5000,
	}

	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		f.Fd(),
		uintptr(sgIOCtl),
		uintptr(unsafe.Pointer(&hdr)),
	)
	runtime.KeepAlive(buf)
	runtime.KeepAlive(cdb)
	runtime.KeepAlive(sense)
	runtime.KeepAlive(&hdr)
	if errno != 0 || hdr.Status != 0 || hdr.HostStatus != 0 {
		return nil, false
	}
	return buf, true
}

func queryCISSPhysicalLUNs(sgPath string) []cissPhysLUN {
	const bufSize = 8192
	var cdb [12]byte
	cdb[0] = cissReportPhys
	cdb[1] = 0x02
	binary.BigEndian.PutUint32(cdb[6:10], bufSize)
	buf, ok := execSGRead(sgPath, cdb[:], bufSize)
	if !ok {
		return nil
	}
	return ParseCISSExtendedPhysicalLUNs(buf)
}

// ParseCISSExtendedPhysicalLUNs extracts BMIC drive indices and AIO handles from CISS_REPORT_PHYSICAL_LUNS (ext=2).
func ParseCISSExtendedPhysicalLUNs(buf []byte) []cissPhysLUN {
	if len(buf) < 8 {
		return nil
	}
	plen := int(binary.BigEndian.Uint32(buf[0:4]))
	if plen <= 0 || 8+plen > len(buf) {
		if len(buf) <= 8 {
			return nil
		}
		plen = len(buf) - 8
	}
	var out []cissPhysLUN
	for off := 8; off+24 <= 8+plen; off += 24 {
		// Byte 16 is physical device type: 1 = physical disk drive, 6 = controller
		if buf[off+16] != 1 {
			continue
		}
		bus := int(buf[off+7]&0x3f) - 1
		if bus < 0 {
			bus = 0
		}
		idx := uint16((bus << 8) + int(buf[off+6]))
		var aio [4]byte
		copy(aio[:], buf[off+20:off+24])
		out = append(out, cissPhysLUN{
			BMICIndex: idx,
			AIOHandle: aio,
		})
	}
	return out
}

// ParseCISSExtendedPhysicalLUNCount counts type=1 physical disk entries in CISS_REPORT_PHYSICAL_LUNS (ext=2).
func ParseCISSExtendedPhysicalLUNCount(buf []byte) int {
	return len(ParseCISSExtendedPhysicalLUNs(buf))
}

func queryBMICIdentifyPhysicalDevice(sgPath string, drvIndex uint16) (*smartPQIPhysDisk, bool) {
	var cdb [16]byte
	cdb[0] = bmicReadOp
	cdb[2] = byte(drvIndex)
	cdb[6] = bmicIdentifyPD
	binary.BigEndian.PutUint16(cdb[7:9], bmicIDPhysSize)
	cdb[9] = byte(drvIndex >> 8)

	buf, ok := execSGRead(sgPath, cdb[:], bmicIDPhysSize)
	if !ok {
		return nil, false
	}
	return ParseBMICIdentifyPhysicalDevice(buf), true
}

// ParseBMICIdentifyPhysicalDevice decodes Linux struct bmic_identify_physical_device (2560 bytes).
func ParseBMICIdentifyPhysicalDevice(buf []byte) *smartPQIPhysDisk {
	if len(buf) < 150 {
		return nil
	}
	blockSize := uint64(binary.LittleEndian.Uint16(buf[2:4]))
	if blockSize == 0 {
		blockSize = 512
	}
	blocks := binary.LittleEndian.Uint64(buf[0x7A:0x82])
	if blocks == 0 {
		blocks = uint64(binary.LittleEndian.Uint32(buf[4:8]))
	}

	rawModel := strings.Join(strings.Fields(cleanASCIIField(buf[0x0C:0x34])), " ")
	rawSerial := cleanASCIIField(buf[0x34:0x5C])
	rawFW := cleanASCIIField(buf[0x5C:0x64])

	devType := buf[0x78]
	rpm := binary.LittleEndian.Uint32(buf[0x74:0x78])

	busName := ""
	switch devType {
	case 1:
		busName = "SATA"
	case 2:
		busName = "SAS"
	case 9:
		busName = "NVMe"
	}

	isSSD := rpm <= 1 || devType == 9
	mediaLabel := "SSD"
	if !isSSD {
		if rpm >= 1000 {
			mediaLabel = fmt.Sprintf("HDD · %d RPM", rpm)
		} else {
			mediaLabel = "HDD"
		}
	}
	protoText := strings.TrimSpace(busName + " " + mediaLabel)

	model := rawModel
	if devType == 1 && strings.HasPrefix(strings.ToUpper(model), "ATA ") {
		model = strings.TrimSpace(model[4:])
	}

	connector := cleanASCIIField(buf[0x70:0x72])
	box := buf[0x72]
	bay := buf[0x73]
	slot := ""
	if connector != "" {
		slot = fmt.Sprintf("%s · Bay %d", connector, bay)
	} else {
		slot = fmt.Sprintf("Box %d · Bay %d", box, bay)
	}

	state := "Online"
	if failCode := buf[0x66]; failCode != 0 {
		state = fmt.Sprintf("Fault (%d)", failCode)
	}

	tempC := 0
	poh := 0
	if len(buf) > 0x700 {
		t := int(buf[0x700])
		if t >= 5 && t <= 120 {
			tempC = t
		}
	}
	if len(buf) >= 0x744 {
		poh = int(binary.LittleEndian.Uint16(buf[0x742:0x744]))
	}

	return &smartPQIPhysDisk{
		Model:         model,
		Serial:        rawSerial,
		Firmware:      rawFW,
		CapacityBytes: blocks * blockSize,
		Slot:          slot,
		Protocol:      protoText,
		State:         state,
		DeviceType:    devType,
		IsSSD:         isSSD,
		TempC:         tempC,
		PowerOnHours:  poh,
	}
}

func cleanASCIIField(b []byte) string {
	var sb strings.Builder
	for _, c := range b {
		if c == 0 {
			break
		}
		if c >= 32 && c < 127 {
			sb.WriteByte(c)
		}
	}
	return strings.TrimSpace(sb.String())
}

func queryCISSVPDLVStatus(sgPath string) string {
	cdb := [6]byte{scsiInquiryOp, 0x01, cissVPDLVStatus, 0, 252, 0}
	buf, ok := execSGRead(sgPath, cdb[:], 252)
	if !ok {
		return ""
	}
	return ParseCISSVPDLVStatus(buf)
}

// ParseCISSVPDLVStatus translates CISS VPD 0xC1 logical volume status codes into human labels.
func ParseCISSVPDLVStatus(buf []byte) string {
	if len(buf) < 8 || buf[1] != cissVPDLVStatus {
		return ""
	}
	switch buf[4] {
	case 0:
		return "Optimal"
	case 1:
		return "Failed"
	case 2:
		return "Not Configured"
	case 3:
		return "Degraded"
	case 4:
		return "Ready For Recovery"
	case 5:
		return "Recovering"
	case 6:
		return "Wrong Drive Replaced"
	case 7:
		return "Connection Problem"
	case 8, 9:
		return "Overheating"
	case 10, 12:
		return "Expanding"
	case 0xFF:
		// 0xFF = CISS_LV_STATUS_UNAVAILABLE (not reported by some Adaptec PM8204 firmwares)
		return ""
	default:
		return ""
	}
}

func queryCISSRaidMap(sgPath string) *smartPQIRaidMap {
	const initialSize = 4096
	var cdb [12]byte
	cdb[0] = cissReadOp
	cdb[1] = cissGetRaidMap
	binary.BigEndian.PutUint32(cdb[6:10], initialSize)

	buf, ok := execSGRead(sgPath, cdb[:], initialSize)
	if !ok || len(buf) < 64 {
		return nil
	}
	structSize := int(binary.LittleEndian.Uint32(buf[0:4]))
	if structSize > initialSize && structSize <= 1024*1024 {
		binary.BigEndian.PutUint32(cdb[6:10], uint32(structSize))
		buf2, ok2 := execSGRead(sgPath, cdb[:], structSize)
		if !ok2 {
			return nil
		}
		buf = buf2
	}
	return ParseCISSRaidMap(buf)
}

// ParseCISSRaidMap decodes Linux struct raid_map returned by CISS_GET_RAID_MAP (0xC8).
func ParseCISSRaidMap(buf []byte) *smartPQIRaidMap {
	if len(buf) < 64 {
		return nil
	}
	structSize := int(binary.LittleEndian.Uint32(buf[0:4]))
	if structSize < 64 {
		return nil
	}
	if structSize > len(buf) {
		structSize = len(buf)
	}
	volBlkSize := uint64(binary.LittleEndian.Uint32(buf[4:8]))
	if volBlkSize == 0 {
		volBlkSize = 512
	}
	stripBlocks := uint64(binary.LittleEndian.Uint16(buf[18:20]))
	dataDisks := int(binary.LittleEndian.Uint16(buf[36:38]))
	metaDisks := int(binary.LittleEndian.Uint16(buf[38:40]))
	rowCnt := int(binary.LittleEndian.Uint16(buf[40:42]))
	layoutCnt := int(binary.LittleEndian.Uint16(buf[42:44]))
	if layoutCnt <= 0 {
		layoutCnt = 1
	}

	entriesAvail := (structSize - 64) / 8
	expected := (dataDisks + metaDisks) * rowCnt * layoutCnt
	if expected <= 0 || expected > entriesAvail {
		expected = entriesAvail
	}

	seen := make(map[[4]byte]bool)
	handles := make([][4]byte, 0, expected)
	for i := 0; i < expected; i++ {
		off := 64 + i*8
		var h [4]byte
		copy(h[:], buf[off:off+4])
		if h == ([4]byte{}) || h == ([4]byte{0xff, 0xff, 0xff, 0xff}) {
			continue
		}
		if seen[h] {
			continue
		}
		seen[h] = true
		handles = append(handles, h)
	}

	return &smartPQIRaidMap{
		AIOHandles:     handles,
		StripSizeBytes: stripBlocks * volBlkSize,
	}
}
