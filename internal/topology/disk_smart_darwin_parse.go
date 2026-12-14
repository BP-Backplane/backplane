package topology

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// DarwinSPDrive holds drive metadata parsed from `system_profiler SPNVMeDataType SPSerialATADataType SPUSBDataType -json`.
type DarwinSPDrive struct {
	BSDName     string
	Model       string
	Serial      string
	Firmware    string
	Protocol    string
	Controller  string
	SizeBytes   uint64
	SizeText    string
	SMARTStatus string
	LinkSpeed   string
	LinkWidth   string
	Detachable  bool
	Removable   bool
}

// DarwinDiskutilInfo holds parsed key-value fields from `diskutil info`.
type DarwinDiskutilInfo struct {
	DeviceIdentifier   string
	DeviceNode         string
	PartOfWhole        string
	MediaName          string
	Protocol           string
	SolidState         bool
	HasSolidState      bool
	Virtual            bool
	Internal           bool
	HasInternal        bool
	Removable          bool
	DiskSizeBytes      uint64
	SMARTStatus        string
	APFSPhysicalStores []string
}

var darwinDiskSizeBytesRE = regexp.MustCompile(`\((\d+)\s+Bytes\)`)
var darwinWholeDiskRE = regexp.MustCompile(`^disk(\d+)$`)

// DarwinBaseDiskName normalizes "/dev/disk3s1s1", "rdisk0s2", or "disk0" into "disk3" or "disk0".
func DarwinBaseDiskName(dev string) string {
	s := strings.TrimSpace(dev)
	s = strings.TrimPrefix(s, "/dev/")
	s = strings.TrimPrefix(s, "r")
	if !strings.HasPrefix(s, "disk") {
		return ""
	}
	rest := s[len("disk"):]
	digitsEnd := 0
	for digitsEnd < len(rest) && rest[digitsEnd] >= '0' && rest[digitsEnd] <= '9' {
		digitsEnd++
	}
	if digitsEnd == 0 {
		return ""
	}
	// Accept either exact "diskN" or slice suffix "diskNs..." so strings like "disk0foo" do not match.
	if digitsEnd < len(rest) && rest[digitsEnd] != 's' {
		return ""
	}
	return "disk" + rest[:digitsEnd]
}

func sortDarwinDiskNames(names []string) {
	sort.Slice(names, func(i, j int) bool {
		ni, oki := parseDarwinDiskIndex(names[i])
		nj, okj := parseDarwinDiskIndex(names[j])
		if oki && okj && ni != nj {
			return ni < nj
		}
		return names[i] < names[j]
	})
}

func parseDarwinDiskIndex(name string) (int, bool) {
	m := darwinWholeDiskRE.FindStringSubmatch(name)
	if len(m) != 2 {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

// ParseDarwinPhysicalDiskList extracts physical whole-disk BSD names (e.g. "disk0", "disk4")
// from `diskutil list physical` (or `diskutil list`) output, skipping synthesized APFS containers and disk images.
func ParseDarwinPhysicalDiskList(raw string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "/dev/disk") {
			continue
		}
		head, rest, hasParen := strings.Cut(trimmed, "(")
		if hasParen {
			tags := strings.ToLower(rest)
			if strings.Contains(tags, "disk image") || strings.Contains(tags, "synthesized") || strings.Contains(tags, "virtual") {
				continue
			}
		}
		devPath := strings.TrimSpace(strings.TrimSuffix(head, ":"))
		bsd := strings.TrimPrefix(devPath, "/dev/")
		if !darwinWholeDiskRE.MatchString(bsd) {
			continue
		}
		if !seen[bsd] {
			seen[bsd] = true
			out = append(out, bsd)
		}
	}
	sortDarwinDiskNames(out)
	return out
}

// ParseDarwinSystemProfilerDrives parses `system_profiler SPNVMeDataType SPSerialATADataType SPUSBDataType -json`
// into a map keyed by whole-disk BSD name (e.g. "disk0").
func ParseDarwinSystemProfilerDrives(raw []byte) map[string]DarwinSPDrive {
	out := make(map[string]DarwinSPDrive)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return out
	}

	walkType := func(key, defaultProto string) {
		val, ok := doc[key]
		if !ok {
			return
		}
		collectSPDriveItems(val, defaultProto, "", out)
	}
	walkType("SPNVMeDataType", "NVMe SSD")
	walkType("SPSerialATADataType", "SATA")
	walkType("SPUSBDataType", "USB")
	return out
}

func collectSPDriveItems(node any, defaultProto, controller string, out map[string]DarwinSPDrive) {
	switch v := node.(type) {
	case []any:
		for _, item := range v {
			collectSPDriveItems(item, defaultProto, controller, out)
		}
	case map[string]any:
		curCtrl := controller
		name := spString(v, "_name")
		bsdRaw := spString(v, "bsd_name")
		isWhole := darwinWholeDiskRE.MatchString(strings.TrimPrefix(bsdRaw, "/dev/"))

		// Use parent controller/enclosure names when descending into _items/Media, ignoring leaf drive names.
		if !isWhole && name != "" && !strings.HasPrefix(strings.ToLower(name), "usb ") && name != "Built-in" {
			curCtrl = name
		} else if isWhole && curCtrl == "" && defaultProto == "NVMe SSD" {
			curCtrl = "Apple NVMe Controller"
		}

		if isWhole {
			bsd := strings.TrimPrefix(bsdRaw, "/dev/")
			drv := DarwinSPDrive{
				BSDName:     bsd,
				Model:       firstNonEmpty(spString(v, "device_model"), name),
				Serial:      firstNonEmpty(spString(v, "device_serial"), spString(v, "serial_num")),
				Firmware:    firstNonEmpty(spString(v, "device_revision"), spString(v, "revision"), spString(v, "bcd_device")),
				Protocol:    defaultProto,
				Controller:  curCtrl,
				SizeBytes:   spUint64(v, "size_in_bytes"),
				SizeText:    spString(v, "size"),
				SMARTStatus: firstNonEmpty(spString(v, "smart_status"), spString(v, "spnvme_smart_status")),
				LinkSpeed:   spString(v, "spnvme_linkspeed"),
				LinkWidth:   spString(v, "spnvme_linkwidth"),
				Detachable:  spBoolWord(v, "detachable_drive"),
				Removable:   spBoolWord(v, "removable_media"),
			}
			out[bsd] = mergeSPDrive(out[bsd], drv)
		}

		for k, child := range v {
			// Skip APFS/partition "volumes" arrays so partition entries don't pollute controller/disk extraction.
			if strings.EqualFold(k, "volumes") {
				continue
			}
			collectSPDriveItems(child, defaultProto, curCtrl, out)
		}
	}
}

func mergeSPDrive(prev, next DarwinSPDrive) DarwinSPDrive {
	if prev.BSDName == "" {
		return next
	}
	if prev.Model == "" {
		prev.Model = next.Model
	}
	if prev.Serial == "" {
		prev.Serial = next.Serial
	}
	if prev.Firmware == "" {
		prev.Firmware = next.Firmware
	}
	if prev.Protocol == "" || prev.Protocol == "USB" {
		if next.Protocol != "" {
			prev.Protocol = next.Protocol
		}
	}
	if prev.Controller == "" {
		prev.Controller = next.Controller
	}
	if prev.SizeBytes == 0 {
		prev.SizeBytes = next.SizeBytes
	}
	if prev.SizeText == "" {
		prev.SizeText = next.SizeText
	}
	if prev.SMARTStatus == "" {
		prev.SMARTStatus = next.SMARTStatus
	}
	if prev.LinkSpeed == "" {
		prev.LinkSpeed = next.LinkSpeed
	}
	if prev.LinkWidth == "" {
		prev.LinkWidth = next.LinkWidth
	}
	return prev
}

func spString(m map[string]any, key string) string {
	raw, ok := m[key]
	if !ok || raw == nil {
		return ""
	}
	if s, ok := raw.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func spUint64(m map[string]any, key string) uint64 {
	raw, ok := m[key]
	if !ok || raw == nil {
		return 0
	}
	switch n := raw.(type) {
	case float64:
		if n > 0 {
			return uint64(n)
		}
	case string:
		v, _ := strconv.ParseUint(strings.TrimSpace(n), 10, 64)
		return v
	}
	return 0
}

func spBoolWord(m map[string]any, key string) bool {
	s := strings.ToLower(spString(m, key))
	return s == "yes" || s == "true" || s == "1"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// ParseDarwinDiskutilInfo parses plain-text `diskutil info <target>` output.
func ParseDarwinDiskutilInfo(raw string) DarwinDiskutilInfo {
	var info DarwinDiskutilInfo
	for _, line := range strings.Split(raw, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		switch key {
		case "Device Identifier":
			info.DeviceIdentifier = val
		case "Device Node":
			info.DeviceNode = val
		case "Part of Whole":
			info.PartOfWhole = val
		case "Device / Media Name":
			info.MediaName = val
		case "Media Name":
			if info.MediaName == "" {
				info.MediaName = val
			}
		case "Protocol":
			info.Protocol = val
		case "Solid State":
			info.HasSolidState = true
			info.SolidState = strings.EqualFold(val, "yes")
		case "Virtual":
			info.Virtual = strings.EqualFold(val, "yes")
		case "Device Location":
			info.HasInternal = true
			info.Internal = strings.EqualFold(val, "internal")
		case "Removable Media":
			low := strings.ToLower(val)
			info.Removable = strings.Contains(low, "removable")
		case "Disk Size", "Container Total Space":
			if info.DiskSizeBytes == 0 {
				if m := darwinDiskSizeBytesRE.FindStringSubmatch(val); len(m) == 2 {
					if b, err := strconv.ParseUint(m[1], 10, 64); err == nil {
						info.DiskSizeBytes = b
					}
				}
			}
		case "SMART Status":
			info.SMARTStatus = val
		case "APFS Physical Store":
			store := strings.TrimPrefix(val, "/dev/")
			if store != "" && !containsStr(info.APFSPhysicalStores, store) {
				info.APFSPhysicalStores = append(info.APFSPhysicalStores, store)
			}
		}
	}
	return info
}

// NormalizeDarwinSMARTHealth maps macOS SMART Status values into canonical UI badges.
func NormalizeDarwinSMARTHealth(raw string) string {
	low := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case low == "":
		return "Unknown"
	case strings.Contains(low, "fail"), strings.Contains(low, "bad"), strings.Contains(low, "error"), strings.Contains(low, "critical"):
		return "Critical"
	case strings.Contains(low, "verified"), strings.Contains(low, "passed"), low == "ok", strings.Contains(low, "healthy"), strings.Contains(low, "good"):
		return "Healthy"
	case strings.Contains(low, "not supported"), strings.Contains(low, "unsupported"):
		return "Unknown"
	default:
		return "Unknown"
	}
}

func inferDarwinDiskProtocol(spProto, utilProto string, solidState, hasSolidState bool) string {
	upUtil := strings.ToUpper(utilProto)
	upSP := strings.ToUpper(spProto)
	switch {
	case strings.Contains(upSP, "NVME") || strings.Contains(upUtil, "NVME") || strings.Contains(upUtil, "APPLE FABRIC") || strings.Contains(upUtil, "PCI-EXPRESS"):
		return "NVMe SSD"
	case strings.Contains(upSP, "SATA") || strings.Contains(upUtil, "SATA"):
		if hasSolidState && solidState {
			return "SATA SSD"
		}
		if hasSolidState && !solidState {
			return "SATA HDD"
		}
		return "SATA"
	case strings.Contains(upSP, "USB") || strings.Contains(upUtil, "USB") || strings.Contains(upUtil, "THUNDERBOLT"):
		base := "USB"
		if strings.Contains(upUtil, "THUNDERBOLT") {
			base = "Thunderbolt"
		}
		if hasSolidState && solidState {
			return base + " SSD"
		}
		if hasSolidState && !solidState {
			return base + " HDD"
		}
		return base
	case utilProto != "":
		if hasSolidState && solidState {
			return utilProto + " SSD"
		}
		return utilProto
	case spProto != "":
		return spProto
	case hasSolidState && solidState:
		return "SSD"
	default:
		return "Disk"
	}
}

// BuildDarwinDiskManagementReport combines `diskutil list physical`, `system_profiler`, `diskutil info`,
// and optional `smartctl -j` outputs into a unified DiskManagementReport for macOS hosts.
func BuildDarwinDiskManagementReport(
	nowUnix int64,
	mounts []protocol.StoragePartition,
	physicalDisks []string,
	spDrives map[string]DarwinSPDrive,
	diskInfos map[string]DarwinDiskutilInfo,
	smartctlRawByDisk map[string][]byte,
	smartctlAvailable bool,
) DiskManagementReport {
	diskNames := collectDarwinPhysicalDiskSet(physicalDisks, spDrives, diskInfos)
	diskByName := make(map[string]PhysicalDiskDetail, len(diskNames))
	outDisks := make([]PhysicalDiskDetail, 0, len(diskNames))

	internalIdx, externalIdx := 0, 0
	for _, bsd := range diskNames {
		sp := spDrives[bsd]
		info := diskInfos[bsd]

		// Skip any virtual image or synthesized APFS container disk accidentally included.
		if info.Virtual {
			continue
		}

		proto := inferDarwinDiskProtocol(sp.Protocol, info.Protocol, info.SolidState, info.HasSolidState)
		smartRaw, hasSmartRaw := smartctlRawByDisk[bsd]
		var d PhysicalDiskDetail
		var parsedSmart bool
		if hasSmartRaw && len(smartRaw) > 0 {
			d, parsedSmart = ParseSmartctlJSON(smartRaw, proto)
		}

		d.ID = "darwin-" + bsd
		d.Device = "/dev/" + bsd
		if d.Model == "" {
			d.Model = firstNonEmpty(info.MediaName, sp.Model, bsd)
		}
		if d.Serial == "" {
			d.Serial = sp.Serial
		}
		if d.Firmware == "" {
			d.Firmware = sp.Firmware
		}
		if d.Protocol == "" || d.Protocol == proto {
			d.Protocol = proto
		}
		if d.SizeText == "" {
			switch {
			case info.DiskSizeBytes > 0:
				d.SizeText = formatHumanBytes(info.DiskSizeBytes)
			case sp.SizeBytes > 0:
				d.SizeText = formatHumanBytes(sp.SizeBytes)
			case sp.SizeText != "":
				d.SizeText = sp.SizeText
			}
		}

		isInternal := true
		if info.HasInternal {
			isInternal = info.Internal
		} else if sp.Detachable || sp.Removable {
			isInternal = false
		}
		if isInternal {
			internalIdx++
			d.Slot = fmt.Sprintf("内置 #%d", internalIdx)
		} else {
			externalIdx++
			d.Slot = fmt.Sprintf("外置 #%d", externalIdx)
		}

		ctrlParts := make([]string, 0, 2)
		if sp.Controller != "" {
			ctrlParts = append(ctrlParts, sp.Controller)
		} else if info.Protocol != "" {
			ctrlParts = append(ctrlParts, info.Protocol)
		}
		if sp.LinkWidth != "" || sp.LinkSpeed != "" {
			link := strings.TrimSpace(sp.LinkWidth + " " + sp.LinkSpeed)
			if link != "" {
				ctrlParts = append(ctrlParts, link)
			}
		}
		d.Controller = strings.Join(ctrlParts, " · ")

		nativeSMART := firstNonEmpty(info.SMARTStatus, sp.SMARTStatus)
		nativeHealth := NormalizeDarwinSMARTHealth(nativeSMART)
		if parsedSmart && len(d.Attributes) > 0 {
			d.Source = "smartctl + diskutil"
			if d.HealthStatus == "Unknown" && nativeHealth != "Unknown" {
				d.HealthStatus = nativeHealth
			}
			d.SmartSupported = true
		} else {
			d.Source = "diskutil / system_profiler"
			if nativeHealth != "Unknown" {
				d.HealthStatus = nativeHealth
				d.SmartSupported = true
			} else if d.HealthStatus == "" {
				d.HealthStatus = "Unknown"
			}

			if len(d.Attributes) == 0 && nativeSMART != "" {
				st := "info"
				switch nativeHealth {
				case "Healthy":
					st = "healthy"
				case "Critical":
					st = "critical"
				}
				d.Attributes = append(d.Attributes, SMARTAttribute{
					ID:             "darwin_smart_status",
					Name:           "macOS IOKit SMART Status",
					Label:          "macOS S.M.A.R.T. 状态",
					CurrentDisplay: nativeSMART,
					RawValue:       0,
					HealthyRange:   "Verified",
					UnhealthyRule:  "Failing",
					Status:         st,
				})
			}
			if d.Note == "" {
				switch {
				case !smartctlAvailable:
					d.Note = "当前已通过 macOS diskutil / system_profiler 采集硬盘健康与基本信息；如需 NVMe 温度、寿命损耗与通电时长，请安装 smartmontools (brew install smartmontools)"
				case nativeHealth == "Unknown" && !isInternal:
					d.Note = "部分外置 USB 硬盘盒桥接芯片屏蔽了 S.M.A.R.T. 透传"
				default:
					d.Note = "smartctl 未返回该设备详细属性页，当前展示 macOS 内核报告的基础 S.M.A.R.T. 状态"
				}
			}
		}

		diskByName[bsd] = d
		outDisks = append(outDisks, d)
	}

	partitions := buildDarwinPartitionDetails(mounts, diskByName, diskInfos)
	return DiskManagementReport{
		CollectedAtUnix: nowUnix,
		HasSmartctl:     smartctlAvailable,
		Partitions:      partitions,
		PhysicalDisks:   outDisks,
	}
}

func collectDarwinPhysicalDiskSet(physical []string, spDrives map[string]DarwinSPDrive, infos map[string]DarwinDiskutilInfo) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(name string) {
		if !darwinWholeDiskRE.MatchString(name) || seen[name] {
			return
		}
		if info, ok := infos[name]; ok && info.Virtual {
			return
		}
		seen[name] = true
		out = append(out, name)
	}
	for _, n := range physical {
		add(n)
	}
	for n := range spDrives {
		add(n)
	}
	sortDarwinDiskNames(out)
	return out
}

func buildDarwinPartitionDetails(mounts []protocol.StoragePartition, disks map[string]PhysicalDiskDetail, infos map[string]DarwinDiskutilInfo) []DiskPartitionDetail {
	out := make([]DiskPartitionDetail, 0, len(mounts))
	for _, m := range mounts {
		var usedPct float64
		if m.TotalBytes > 0 {
			usedPct = float64(m.UsedBytes) * 100.0 / float64(m.TotalBytes)
		}

		roots := resolveDarwinPartitionBackingDisks(m.Device, disks, infos)
		backingLabels := make([]string, 0, len(roots))
		temps := make([]int, 0, len(roots))
		mediaMap := make(map[string]bool)

		for _, r := range roots {
			if d, ok := disks[r]; ok {
				if d.Model != "" {
					backingLabels = append(backingLabels, fmt.Sprintf("%s (%s)", r, d.Model))
				} else {
					backingLabels = append(backingLabels, r)
				}
				if d.Protocol != "" {
					mediaMap[d.Protocol] = true
				}
				if d.TempC > 0 {
					temps = append(temps, d.TempC)
				}
			} else {
				backingLabels = append(backingLabels, r)
			}
		}

		maxTemp, tempRange := summarizeTempSlice(temps)
		mediaList := make([]string, 0, len(mediaMap))
		for mt := range mediaMap {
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

func resolveDarwinPartitionBackingDisks(devPath string, disks map[string]PhysicalDiskDetail, infos map[string]DarwinDiskutilInfo) []string {
	if devPath == "" {
		return nil
	}
	devID := strings.TrimPrefix(devPath, "/dev/")
	seen := make(map[string]bool)
	var roots []string
	addRoot := func(name string) {
		base := DarwinBaseDiskName(name)
		if base == "" {
			return
		}
		if _, ok := disks[base]; ok && !seen[base] {
			seen[base] = true
			roots = append(roots, base)
		}
	}

	if info, ok := infos[devID]; ok {
		for _, store := range info.APFSPhysicalStores {
			addRoot(store)
		}
		if len(roots) == 0 && info.PartOfWhole != "" {
			if wholeInfo, ok2 := infos[info.PartOfWhole]; ok2 {
				for _, store := range wholeInfo.APFSPhysicalStores {
					addRoot(store)
				}
			}
			if len(roots) == 0 {
				addRoot(info.PartOfWhole)
			}
		}
	}

	if len(roots) == 0 {
		whole := DarwinBaseDiskName(devID)
		if whole != "" {
			if wholeInfo, ok := infos[whole]; ok {
				for _, store := range wholeInfo.APFSPhysicalStores {
					addRoot(store)
				}
			}
			if len(roots) == 0 {
				addRoot(whole)
			}
		}
	}

	// Fallback: match synthetic container key stripped of trailing snapshot slice (e.g. disk3s1s1 -> disk3s1).
	if len(roots) == 0 && strings.Contains(devID, "s") {
		trimName := filepath.Base(devPath)
		if info, ok := infos[trimName]; ok && info.PartOfWhole != "" {
			addRoot(info.PartOfWhole)
		}
	}

	sortDarwinDiskNames(roots)
	return roots
}
