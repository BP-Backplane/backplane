//go:build linux && (amd64 || arm64)

package topology

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

const nvmeIoctlAdminCmd = 0xC0484E41 // _IOWR('N', 0x41, struct nvme_passthru_cmd)

var (
	diskSmartMu    sync.Mutex
	diskSmartCache struct {
		collectedAt time.Time
		report      DiskManagementReport
	}
)

// CollectDiskManagement gathers mounted partition capacity/backing/temperature plus full
// physical disk inventory and S.M.A.R.T. health attributes (cached briefly for 4s to coalesce UI clicks).
func CollectDiskManagement(mounts []protocol.StoragePartition) DiskManagementReport {
	diskSmartMu.Lock()
	if !diskSmartCache.collectedAt.IsZero() && time.Since(diskSmartCache.collectedAt) < 4*time.Second && len(mounts) == 0 {
		cached := diskSmartCache.report
		diskSmartMu.Unlock()
		return cached
	}
	diskSmartMu.Unlock()

	_, lookErr := exec.LookPath("smartctl")
	hasSmartctl := lookErr == nil

	raidArrays := CollectRAIDArrays()
	hwRaidHosts := listHWRaidSCSIHosts()
	blkTree := readLSBLKTree()
	mergeSysfsSlavesIntoTree(&blkTree)

	// Map SCSI host numbers to a representative OS block device path (for smartctl -d megaraid,ID /dev/sdX).
	scsiHostDevPath := findSCSIHostBlockDev()
	// Map OS HW-RAID logical block device names (e.g. "sda") to their RAIDArray (works for both SmartPQI & MegaRAID).
	osDevToRAID := mapOSDevsToHWRaidArrays(raidArrays, hwRaidHosts)

	// Collect MegaRAID PD targets via ioctl so we can run smartctl -d megaraid,<devID>.
	megaTargets := collectMegaRAIDPDTargets()
	megaBySerial := make(map[string]MegaRAIDPDTarget)
	for _, t := range megaTargets {
		if t.Member.Serial != "" {
			megaBySerial[strings.ToUpper(t.Member.Serial)] = t
		}
	}

	var disks []PhysicalDiskDetail
	diskByDevName := make(map[string]PhysicalDiskDetail)
	diskTempByArray := make(map[string][]int)
	seenSerial := make(map[string]bool)

	// 1. OS physical block devices (skip only volumes mapped to a HW RAID array; keep JBOD / passthrough single drives).
	for _, devName := range listPhysicalBlockNames() {
		if _, isHWRaidVol := osDevToRAID[devName]; isHWRaidVol {
			continue
		}
		detail := collectOSPhysicalDisk(devName, hasSmartctl)
		detail.RaidArray = findMemberArrayLabel(raidArrays, "/dev/"+devName, detail.Serial)
		if detail.Serial != "" {
			seenSerial[strings.ToUpper(detail.Serial)] = true
		}
		disks = append(disks, detail)
		diskByDevName[devName] = detail
	}

	// 2. MegaRAID physical drives (directly behind MegaRAID SAS controller).
	for _, t := range megaTargets {
		devPath := scsiHostDevPath[strconv.Itoa(t.HostNo)]
		var detail PhysicalDiskDetail
		if hasSmartctl && devPath != "" {
			if out, err := runCmdWithTimeout(5*time.Second, "smartctl", "-x", "-j", "-d", fmt.Sprintf("megaraid,%d", t.DeviceID), devPath); err == nil || len(out) > 64 {
				if parsed, ok := ParseSmartctlJSON(out, t.Member.Protocol); ok {
					detail = parsed
				}
			}
		}
		if detail.Model == "" {
			detail.Model = t.Member.Model
		}
		if detail.Serial == "" {
			detail.Serial = t.Member.Serial
		}
		if detail.SizeText == "" {
			detail.SizeText = t.Member.SizeText
		}
		if detail.Protocol == "" {
			detail.Protocol = t.Member.Protocol
		}
		if detail.TempC == 0 {
			detail.TempC = t.Member.TempC
		}
		if detail.HealthStatus == "" || detail.HealthStatus == "Unknown" {
			detail.HealthStatus = t.Member.State
		}
		if detail.Source == "" {
			detail.Source = "megaraid-ioctl"
		}
		detail.ID = fmt.Sprintf("megaraid:h%d:pd%d", t.HostNo, t.DeviceID)
		detail.Device = fmt.Sprintf("PD %d", t.DeviceID)
		detail.Slot = t.Member.Slot
		detail.Controller = t.Controller
		detail.RaidArray = findArrayDisplay(raidArrays, t.ArrayID)
		if detail.Serial != "" {
			seenSerial[strings.ToUpper(detail.Serial)] = true
		}
		if t.ArrayID != "" && detail.TempC > 0 {
			diskTempByArray[t.ArrayID] = append(diskTempByArray[t.ArrayID], detail.TempC)
		}
		disks = append(disks, detail)
	}

	// 3. Hardware RAID member drives behind SmartPQI / HPSA / StorCLI (where OS hides physical drives).
	for _, arr := range raidArrays {
		if arr.Kind != "hwraid" {
			continue
		}
		if strings.HasPrefix(arr.Device, "megaraid:") && len(megaTargets) > 0 {
			continue
		}
		for idx, m := range arr.Members {
			serKey := strings.ToUpper(strings.TrimSpace(m.Serial))
			if serKey != "" {
				if _, isMegaDup := megaBySerial[serKey]; isMegaDup || seenSerial[serKey] {
					continue
				}
				seenSerial[serKey] = true
			}
			if m.TempC > 0 {
				diskTempByArray[arr.Device] = append(diskTempByArray[arr.Device], m.TempC)
			}
			d := PhysicalDiskDetail{
				ID:             fmt.Sprintf("raid:%s:%s:%d", arr.Device, m.Slot, idx),
				Device:         m.Device,
				Slot:           m.Slot,
				Model:          m.Model,
				Serial:         m.Serial,
				SizeText:       m.SizeText,
				Protocol:       m.Protocol,
				TempC:          m.TempC,
				PowerOnHours:   m.PowerOnHours,
				HealthStatus:   m.State,
				Source:         "bmic",
				Controller:     arr.Layout,
				RaidArray:      fmt.Sprintf("%s (%s)", arr.Device, strings.ToUpper(arr.Level)),
				SmartSupported: m.TempC > 0 || m.PowerOnHours > 0,
				Attributes:     buildControllerDiskAttributes(m),
				Note:           "由硬件 RAID 控制器带内带外监控接口 (BMIC/Controller) 实测；传统 ATA SMART 阈值表不透传至操作系统",
			}
			disks = append(disks, d)
		}
	}

	// Sort physical disks cleanly: OS devices first, then slot numeric order.
	sort.SliceStable(disks, func(i, j int) bool {
		aOS := strings.HasPrefix(disks[i].Device, "/dev/")
		bOS := strings.HasPrefix(disks[j].Device, "/dev/")
		if aOS != bOS {
			return aOS
		}
		if disks[i].Controller != disks[j].Controller {
			return disks[i].Controller < disks[j].Controller
		}
		ai, aErr := strconv.Atoi(strings.TrimPrefix(disks[i].Slot, "#"))
		bi, bErr := strconv.Atoi(strings.TrimPrefix(disks[j].Slot, "#"))
		if aErr == nil && bErr == nil && ai != bi {
			return ai < bi
		}
		return disks[i].ID < disks[j].ID
	})

	// 4. Build detailed Partition -> Backing Disk/Array -> Temp mapping.
	partitions := buildPartitionDetails(mounts, blkTree, diskByDevName, raidArrays, osDevToRAID, diskTempByArray)

	report := DiskManagementReport{
		CollectedAtUnix: time.Now().UTC().Unix(),
		HasSmartctl:     hasSmartctl,
		Partitions:      partitions,
		PhysicalDisks:   disks,
	}

	diskSmartMu.Lock()
	diskSmartCache.collectedAt = time.Now()
	diskSmartCache.report = report
	diskSmartMu.Unlock()
	return report
}

func collectOSPhysicalDisk(devName string, hasSmartctl bool) PhysicalDiskDetail {
	devPath := "/dev/" + devName
	var detail PhysicalDiskDetail
	parsedOK := false

	if hasSmartctl {
		if out, err := runCmdWithTimeout(5*time.Second, "smartctl", "-x", "-j", devPath); err == nil || len(out) > 64 {
			if parsed, ok := ParseSmartctlJSON(out, ""); ok {
				detail = parsed
				parsedOK = true
			}
		}
	}

	// Zero-dependency NVMe Admin SMART log ioctl fallback when smartctl isn't installed or skipped attributes.
	if strings.HasPrefix(devName, "nvme") && (!parsedOK || len(detail.Attributes) == 0) {
		if nvLog, ok := readNVMeSmartIoctl(devName); ok {
			detail.SmartSupported = true
			detail.Attributes = BuildNVMeSMARTAttributes(nvLog)
			if detail.TempC == 0 && nvLog.TempC > 0 {
				detail.TempC = nvLog.TempC
			}
			if detail.PowerOnHours == 0 && nvLog.PowerOnHours > 0 {
				detail.PowerOnHours = int(nvLog.PowerOnHours)
			}
			if detail.HealthStatus == "" || detail.HealthStatus == "Unknown" {
				if nvLog.CriticalWarning == 0 {
					detail.HealthStatus = "PASSED"
				} else {
					detail.HealthStatus = "WARNING"
				}
			}
			if detail.Source == "" {
				detail.Source = "nvme-ioctl"
			}
		}
	}

	// Enrich baseline model/serial/size/protocol/temp from sysfs.
	sysProbe := protocol.RAIDMember{Device: devPath}
	enrichRAIDMemberFromSysfs(&sysProbe)
	detail.ID = devPath
	detail.Device = devPath
	if detail.Model == "" {
		detail.Model = sysProbe.Model
	}
	if detail.Serial == "" {
		detail.Serial = sysProbe.Serial
	}
	if detail.Firmware == "" && strings.HasPrefix(devName, "nvme") {
		detail.Firmware = readTrimmedFile(filepath.Join("/sys/block", devName, "device/firmware_rev"))
	}
	if detail.SizeText == "" {
		detail.SizeText = sysProbe.SizeText
	}
	if detail.Protocol == "" {
		detail.Protocol = sysProbe.Protocol
	}
	if detail.TempC == 0 && sysProbe.TempC > 0 {
		detail.TempC = sysProbe.TempC
	}
	if detail.HealthStatus == "" {
		detail.HealthStatus = "Unknown"
	}
	if detail.Source == "" {
		detail.Source = "sysfs"
	}
	if !hasSmartctl && len(detail.Attributes) == 0 {
		detail.Note = "目标主机未安装 smartmontools (smartctl)，无法读取完整 ATA/SAS S.M.A.R.T. 属性表"
	}
	return detail
}

func readNVMeSmartIoctl(devName string) (NVMeHealthLog, bool) {
	// /dev/nvme0n1 -> controller char device /dev/nvme0
	ctrlName := devName
	if idx := strings.Index(devName, "n"); idx > 4 {
		// Find the second 'n' (e.g. nvme0n1 -> nvme0)
		rest := devName[4:]
		if nPos := strings.IndexByte(rest, 'n'); nPos > 0 {
			ctrlName = "nvme" + rest[:nPos]
		}
	}
	ctrlPath := "/dev/" + ctrlName
	f, err := os.OpenFile(ctrlPath, os.O_RDONLY, 0)
	if err != nil {
		return NVMeHealthLog{}, false
	}
	defer f.Close()

	var cmd [72]byte
	buf := make([]byte, 512)
	cmd[0] = 0x02                                         // NVMe Admin Get Log Page
	binary.LittleEndian.PutUint32(cmd[4:8], 0xFFFFFFFF)   // NSID = controller global
	binary.LittleEndian.PutUint64(cmd[24:32], uint64(uintptr(unsafe.Pointer(&buf[0]))))
	binary.LittleEndian.PutUint32(cmd[36:40], 512)        // data_len
	binary.LittleEndian.PutUint32(cmd[40:44], 0x007F0002) // LID=0x02 (SMART), NUMDL=127 (128 dwords = 512B)
	binary.LittleEndian.PutUint32(cmd[64:68], 3000)       // timeout_ms

	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		f.Fd(),
		uintptr(nvmeIoctlAdminCmd),
		uintptr(unsafe.Pointer(&cmd[0])),
	)
	runtime.KeepAlive(buf)
	runtime.KeepAlive(&cmd)
	if errno != 0 {
		return NVMeHealthLog{}, false
	}
	return ParseNVMeHealthLog(buf)
}

func buildControllerDiskAttributes(m protocol.RAIDMember) []SMARTAttribute {
	var attrs []SMARTAttribute
	if m.TempC > 0 {
		isSSD := strings.Contains(strings.ToUpper(m.Protocol), "SSD")
		warnAt, critAt := 55, 65
		if isSSD {
			warnAt, critAt = 65, 75
		}
		attrs = append(attrs, SMARTAttribute{
			ID:             "bmic_temp",
			Name:           "Controller Thermal Sensor",
			Label:          "盘体实时温度",
			CurrentDisplay: fmt.Sprintf("%d °C", m.TempC),
			RawValue:       int64(m.TempC),
			HealthyRange:   fmt.Sprintf("< %d °C", warnAt),
			UnhealthyRule:  fmt.Sprintf("≥ %d °C", warnAt),
			Status:         classifyTempStatus(m.TempC, warnAt, critAt),
		})
	}
	if m.PowerOnHours > 0 {
		attrs = append(attrs, SMARTAttribute{
			ID:             "bmic_poh",
			Name:           "Power On Hours",
			Label:          "累计通电时间",
			CurrentDisplay: fmt.Sprintf("%d 小时", m.PowerOnHours),
			RawValue:       int64(m.PowerOnHours),
			HealthyRange:   "-",
			UnhealthyRule:  "-",
			Status:         "info",
		})
	}
	st := "healthy"
	low := strings.ToLower(m.State)
	if strings.Contains(low, "fault") || strings.Contains(low, "fail") || strings.Contains(low, "offline") {
		st = "critical"
	} else if !strings.Contains(low, "online") && !strings.Contains(low, "optimal") {
		st = "warn"
	}
	attrs = append(attrs, SMARTAttribute{
		ID:             "bmic_state",
		Name:           "Controller Drive Health",
		Label:          "控制器固件盘态",
		CurrentDisplay: m.State,
		RawValue:       0,
		HealthyRange:   "Online",
		UnhealthyRule:  "Fault / Failed / Offline",
		Status:         st,
	})
	return attrs
}

type lsblkNode struct {
	KName      string `json:"kname"`
	PKName     string `json:"pkname"`
	Type       string `json:"type"`
	MountPoint string `json:"mountpoint"`
}

type lsblkTree struct {
	parentsByKName   map[string][]string
	knameByMount     map[string]string
	typeByKName      map[string]string
}

func readLSBLKTree() lsblkTree {
	tree := lsblkTree{
		parentsByKName: make(map[string][]string),
		knameByMount:   make(map[string]string),
		typeByKName:    make(map[string]string),
	}
	out, err := runCmdWithTimeout(4*time.Second, "lsblk", "-J", "-l", "-o", "KNAME,PKNAME,TYPE,MOUNTPOINT")
	if err != nil {
		return tree
	}
	var parsed struct {
		BlockDevices []lsblkNode `json:"blockdevices"`
	}
	if json.Unmarshal(out, &parsed) != nil {
		return tree
	}
	for _, b := range parsed.BlockDevices {
		if b.KName == "" {
			continue
		}
		tree.typeByKName[b.KName] = b.Type
		if b.PKName != "" && !containsStr(tree.parentsByKName[b.KName], b.PKName) {
			tree.parentsByKName[b.KName] = append(tree.parentsByKName[b.KName], b.PKName)
		}
		if b.MountPoint != "" {
			tree.knameByMount[b.MountPoint] = b.KName
		}
	}
	return tree
}

func resolveRootDisks(kname string, tree lsblkTree) []string {
	if kname == "" {
		return nil
	}
	visited := make(map[string]bool)
	var queue = []string{kname}
	var roots []string
	seenRoot := make(map[string]bool)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if visited[cur] {
			continue
		}
		visited[cur] = true
		parents := tree.parentsByKName[cur]
		if len(parents) == 0 {
			if !seenRoot[cur] && !isVirtualBlockName(cur) {
				seenRoot[cur] = true
				roots = append(roots, cur)
			}
			continue
		}
		for _, p := range parents {
			queue = append(queue, p)
		}
	}
	sort.Strings(roots)
	return roots
}

func buildPartitionDetails(mounts []protocol.StoragePartition, tree lsblkTree, osDisks map[string]PhysicalDiskDetail, raidArrays []protocol.RAIDArray, osDevToRAID map[string]protocol.RAIDArray, diskTempByArray map[string][]int) []DiskPartitionDetail {
	arrByDev := make(map[string]protocol.RAIDArray, len(raidArrays))
	for _, arr := range raidArrays {
		arrByDev[arr.Device] = arr
	}

	out := make([]DiskPartitionDetail, 0, len(mounts))
	for _, m := range mounts {
		var usedPct float64
		if m.TotalBytes > 0 {
			usedPct = float64(m.UsedBytes) * 100.0 / float64(m.TotalBytes)
		}
		kname := tree.knameByMount[m.MountPoint]
		if kname == "" && strings.HasPrefix(m.Device, "/dev/") {
			if resolved, err := filepath.EvalSymlinks(m.Device); err == nil {
				kname = filepath.Base(resolved)
			} else {
				kname = filepath.Base(m.Device)
			}
		}
		roots := resolveRootDisks(kname, tree)

		// Identify whether a partition sits on a RAID volume (HW RAID, mdadm, ZFS pool, Btrfs).
		var backingLabels []string
		var temps []int
		mediaTypes := make(map[string]bool)

		// 1. Direct ZFS pool check
		if m.FSType == "zfs" {
			poolName, _, _ := strings.Cut(m.Device, "/")
			if arr, ok := arrByDev["zpool:"+poolName]; ok {
				backingLabels = append(backingLabels, fmt.Sprintf("ZFS %s (%s · %d 盘)", arr.Name, strings.ToUpper(arr.Level), arr.TotalDisks))
				mediaTypes["ZFS 存储池"] = true
				for _, mem := range arr.Members {
					if mem.TempC > 0 {
						temps = append(temps, mem.TempC)
					} else if d, ok := osDisks[filepath.Base(mem.Device)]; ok && d.TempC > 0 {
						temps = append(temps, d.TempC)
					}
				}
			}
		}

		// 2. mdadm array anywhere along the path
		for devName, arr := range arrByDev {
			if strings.HasPrefix(devName, "/dev/md") && (kname == filepath.Base(devName) || containsStr(tree.parentsByKName[kname], filepath.Base(devName))) {
				backingLabels = append(backingLabels, fmt.Sprintf("%s (%s · %d 盘)", filepath.Base(devName), strings.ToUpper(arr.Level), arr.TotalDisks))
				mediaTypes["软 RAID ("+strings.ToUpper(arr.Level)+")"] = true
				for _, mem := range arr.Members {
					base := resolveBaseBlockDev(strings.TrimPrefix(mem.Device, "/dev/"))
					if d, ok := osDisks[base]; ok && d.TempC > 0 {
						temps = append(temps, d.TempC)
					} else if mem.TempC > 0 {
						temps = append(temps, mem.TempC)
					}
				}
			}
		}

		// 3. Hardware RAID root / physical root disks
		for _, r := range roots {
			rDev := "/dev/" + r
			arr, isHWRaid := osDevToRAID[r]
			if !isHWRaid {
				arr, isHWRaid = arrByDev[rDev]
			}
			if isHWRaid {
				ctrlShort := arr.Layout
				if idx := strings.Index(ctrlShort, "·"); idx > 0 {
					ctrlShort = strings.TrimSpace(ctrlShort[:idx])
				}
				backingLabels = append(backingLabels, fmt.Sprintf("%s (%s · %s)", arr.Device, strings.ToUpper(arr.Level), ctrlShort))
				mediaTypes["硬 RAID ("+strings.ToUpper(arr.Level)+")"] = true
				if ts := diskTempByArray[arr.Device]; len(ts) > 0 {
					temps = append(temps, ts...)
				} else {
					for _, mem := range arr.Members {
						if mem.TempC > 0 {
							temps = append(temps, mem.TempC)
						}
					}
				}
				continue
			}
			if d, ok := osDisks[r]; ok {
				lbl := r
				if d.Model != "" {
					lbl = fmt.Sprintf("%s (%s)", r, d.Model)
				}
				if len(backingLabels) == 0 || !strings.Contains(strings.Join(backingLabels, ","), "md") {
					backingLabels = append(backingLabels, lbl)
				}
				if d.Protocol != "" {
					mediaTypes[d.Protocol] = true
				}
				if d.TempC > 0 {
					temps = append(temps, d.TempC)
				}
			} else {
				backingLabels = append(backingLabels, r)
			}
		}

		maxTemp, tempRange := summarizeTempSlice(temps)
		var mediaList []string
		for mt := range mediaTypes {
			mediaList = append(mediaList, mt)
		}
		sort.Strings(mediaList)

		out = append(out, DiskPartitionDetail{
			Device:         m.Device,
			MountPoint:     m.MountPoint,
			FSType:         m.FSType,
			TotalBytes:     m.TotalBytes,
			UsedBytes:      m.UsedBytes,
			UsedPct:        usedPct,
			BackingDisks:   roots,
			BackingSummary: strings.Join(backingLabels, ", "),
			MediaType:      strings.Join(mediaList, " / "),
			TempC:          maxTemp,
			TempRange:      tempRange,
		})
	}
	return out
}

// mergeSysfsSlavesIntoTree supplements `lsblk` parent edges using kernel `/sys/class/block/<dev>/slaves`
// and partition->disk hierarchy, ensuring striped LVM (multi-PV) and mdadm arrays expose ALL backing disks.
func mergeSysfsSlavesIntoTree(tree *lsblkTree) {
	entries, err := os.ReadDir("/sys/class/block")
	if err != nil {
		return
	}
	for _, e := range entries {
		kname := e.Name()
		if isVirtualBlockName(kname) && !strings.HasPrefix(kname, "dm-") {
			continue
		}
		// 1. Virtual block layers (dm-*, md*) list slaves directly in /sys/class/block/<k>/slaves/
		if slaves, err := os.ReadDir(filepath.Join("/sys/class/block", kname, "slaves")); err == nil {
			for _, sl := range slaves {
				if slName := sl.Name(); slName != "" && !containsStr(tree.parentsByKName[kname], slName) {
					tree.parentsByKName[kname] = append(tree.parentsByKName[kname], slName)
				}
			}
		}
		// 2. Partition -> base disk link in /sys/class/block/<part> -> .../block/<disk>/<part>
		if _, err := os.Stat(filepath.Join("/sys/block", kname)); err != nil {
			if base := resolveBaseBlockDev(kname); base != "" && base != kname && !containsStr(tree.parentsByKName[kname], base) {
				tree.parentsByKName[kname] = append(tree.parentsByKName[kname], base)
			}
		}
	}
}

func mapOSDevsToHWRaidArrays(raidArrays []protocol.RAIDArray, hwHosts map[string]string) map[string]protocol.RAIDArray {
	out := make(map[string]protocol.RAIDArray)
	byDev := make(map[string]protocol.RAIDArray, len(raidArrays))
	var megaArrays []protocol.RAIDArray
	for _, arr := range raidArrays {
		byDev[arr.Device] = arr
		if strings.HasPrefix(arr.Device, "megaraid:") {
			megaArrays = append(megaArrays, arr)
		}
	}

	for _, devName := range listPhysicalBlockNames() {
		if arr, ok := byDev["/dev/"+devName]; ok && arr.Kind == "hwraid" {
			out[devName] = arr
			continue
		}
		// Check MegaRAID SCSI tuple (e.g. host0/target0:2:0/0:2:0:0 -> channel=2, target=0 -> megaraid:vd0).
		resolved, err := filepath.EvalSymlinks(filepath.Join("/sys/block", devName, "device"))
		if err != nil {
			continue
		}
		scsiTuple := filepath.Base(resolved) // H:C:T:L
		parts := strings.Split(scsiTuple, ":")
		if len(parts) != 4 {
			continue
		}
		proc := hwHosts[parts[0]]
		if proc == "megaraid_sas" || proc == "megaraid_mbox" || proc == "megaraid2" {
			target := parts[2]
			// Channel 2 on megaraid_sas is logical virtual drives; match vd<target> against discovered MegaRAID arrays.
			if parts[1] == "2" {
				for _, arr := range megaArrays {
					if strings.HasSuffix(arr.Device, "vd"+target) {
						out[devName] = arr
						break
					}
				}
			}
		}
	}
	return out
}

func listPhysicalBlockNames() []string {
	entries, err := os.ReadDir("/sys/block")
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		name := e.Name()
		if isVirtualBlockName(name) || strings.HasPrefix(name, "md") {
			continue
		}
		if _, err := os.Stat(filepath.Join("/sys/block", name, "device")); err != nil {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func listHWRaidSCSIHosts() map[string]string {
	out := make(map[string]string)
	entries, err := os.ReadDir("/sys/class/scsi_host")
	if err != nil {
		return out
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "host") {
			continue
		}
		proc := readTrimmedFile(filepath.Join("/sys/class/scsi_host", e.Name(), "proc_name"))
		switch proc {
		case "megaraid_sas", "megaraid_mbox", "megaraid2", "smartpqi", "hpsa", "cciss":
			out[strings.TrimPrefix(e.Name(), "host")] = proc
		}
	}
	return out
}

func scsiBlockHWHostProc(devName string, hwHosts map[string]string) string {
	resolved, err := filepath.EvalSymlinks(filepath.Join("/sys/block", devName, "device"))
	if err != nil {
		return ""
	}
	// Walk path components for ".../hostN/targetN:B:T/N:B:T:L"
	for _, part := range strings.Split(resolved, string(filepath.Separator)) {
		if strings.HasPrefix(part, "host") {
			if proc, ok := hwHosts[strings.TrimPrefix(part, "host")]; ok {
				return proc
			}
		}
	}
	return ""
}

func findSCSIHostBlockDev() map[string]string {
	out := make(map[string]string)
	for _, devName := range listPhysicalBlockNames() {
		resolved, err := filepath.EvalSymlinks(filepath.Join("/sys/block", devName, "device"))
		if err != nil {
			continue
		}
		for _, part := range strings.Split(resolved, string(filepath.Separator)) {
			if strings.HasPrefix(part, "host") {
				hnum := strings.TrimPrefix(part, "host")
				if _, exists := out[hnum]; !exists {
					out[hnum] = "/dev/" + devName
				}
			}
		}
	}
	return out
}

func findMemberArrayLabel(arrays []protocol.RAIDArray, devPath, serial string) string {
	for _, arr := range arrays {
		for _, m := range arr.Members {
			if (devPath != "" && strings.HasPrefix(m.Device, devPath)) ||
				(serial != "" && strings.EqualFold(m.Serial, serial)) {
				return fmt.Sprintf("%s (%s)", arr.Device, strings.ToUpper(arr.Level))
			}
		}
	}
	return ""
}

func findArrayDisplay(arrays []protocol.RAIDArray, devID string) string {
	for _, arr := range arrays {
		if arr.Device == devID {
			return fmt.Sprintf("%s (%s)", arr.Device, strings.ToUpper(arr.Level))
		}
	}
	return devID
}

func summarizeTempSlice(temps []int) (int, string) {
	if len(temps) == 0 {
		return 0, ""
	}
	minT, maxT := temps[0], temps[0]
	for _, t := range temps[1:] {
		if t < minT {
			minT = t
		}
		if t > maxT {
			maxT = t
		}
	}
	if minT == maxT {
		return maxT, fmt.Sprintf("%d°C", maxT)
	}
	return maxT, fmt.Sprintf("%d–%d°C", minT, maxT)
}

func containsStr(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}
