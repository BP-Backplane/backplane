package topology

import (
	"encoding/json"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// ParseDarwinSocketList converts `sysctl -n hw.packages` output into sorted socket IDs.
func ParseDarwinSocketList(raw string) []int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 1 {
		return []int{0}
	}
	if n > 16 {
		n = 16
	}
	out := make([]int, n)
	for i := 0; i < n; i++ {
		out[i] = i
	}
	return out
}

// ParseDarwinMemoryProfilerJSON decodes `system_profiler SPMemoryDataType -json`
// for both Apple Silicon Unified Memory and Intel Mac discrete DIMM slots.
func ParseDarwinMemoryProfilerJSON(raw []byte) []DIMMSlot {
	var doc struct {
		Items []map[string]any `json:"SPMemoryDataType"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Items) == 0 {
		return nil
	}

	var dimms []DIMMSlot
	var walk func(item map[string]any)
	walk = func(item map[string]any) {
		if sub, ok := item["_items"].([]any); ok && len(sub) > 0 {
			for _, child := range sub {
				if m, ok := child.(map[string]any); ok {
					walk(m)
				}
			}
			return
		}

		size := firstNonEmpty(spString(item, "dimm_size"), spString(item, "SPMemoryDataType"))
		lowerSize := strings.ToLower(size)
		memType := spString(item, "dimm_type")
		mfr := spString(item, "dimm_manufacturer")
		speed := spString(item, "dimm_speed")
		part := spString(item, "dimm_part_number")
		serial := spString(item, "dimm_serial_number")
		locator := spString(item, "_name")

		if size == "" && memType == "" && mfr == "" {
			return
		}
		if locator == "" || strings.EqualFold(locator, "Memory") {
			locator = "Unified Memory"
		}
		populated := size != "" &&
			!strings.Contains(lowerSize, "empty") &&
			!strings.Contains(lowerSize, "no module") &&
			lowerSize != "0 gb" &&
			lowerSize != "0 mb"

		formFactor := ""
		if strings.EqualFold(locator, "Unified Memory") {
			formFactor = "Unified / Onboard"
		}

		dimms = append(dimms, DIMMSlot{
			Locator:         locator,
			Size:            size,
			Type:            memType,
			Speed:           speed,
			ConfiguredSpeed: speed,
			Manufacturer:    mfr,
			PartNumber:      part,
			SerialNumber:    serial,
			FormFactor:      formFactor,
			Populated:       populated,
		})
	}

	for _, top := range doc.Items {
		walk(top)
	}
	return dimms
}

// ParseDarwinDisplaysProfilerJSON decodes `system_profiler SPDisplaysDataType -json`
// into normalized PCIe/GPU device nodes plus matching GPUDynamicMetric records.
func ParseDarwinDisplaysProfilerJSON(raw []byte) ([]PCIDevice, []protocol.GPUDynamicMetric) {
	var doc struct {
		Items []map[string]any `json:"SPDisplaysDataType"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Items) == 0 {
		return nil, nil
	}

	var devs []PCIDevice
	var metrics []protocol.GPUDynamicMetric
	idx := 0

	for _, item := range doc.Items {
		name := firstNonEmpty(spString(item, "sppci_model"), spString(item, "_name"))
		if name == "" {
			continue
		}
		vendorRaw := firstNonEmpty(spString(item, "spdisplays_vendor"), spString(item, "sppci_vendor"))
		vendorID, vendorTag, vendorName := normalizeDarwinGPUVendor(vendorRaw, name)
		deviceID := spString(item, "spdisplays_device-id")
		vramMB := parseDarwinVRAMMB(firstNonEmpty(spString(item, "spdisplays_vram"), spString(item, "spdisplays_vram_shared")))
		metal := strings.TrimPrefix(spString(item, "spdisplays_mtlgpufamilysupport"), "spdisplays_")
		metal = strings.ReplaceAll(metal, "metal", "Metal ")
		cores := spString(item, "sppci_cores")
		bus := spString(item, "sppci_bus")
		pcieWidth := parseFirstPositiveInt(spString(item, "spdisplays_pcie_width"))

		drvParts := make([]string, 0, 2)
		if metal != "" {
			drvParts = append(drvParts, strings.TrimSpace(metal))
		}
		if cores != "" {
			drvParts = append(drvParts, cores+"-Core GPU")
		}
		driverDesc := strings.Join(drvParts, " · ")

		bdf := fmt.Sprintf("apple-gpu:%d", idx)
		if !strings.Contains(strings.ToLower(bus), "builtin") && pcieWidth > 0 {
			bdf = fmt.Sprintf("darwin-pcie-gpu:%d", idx)
		}

		shortDevName := name
		if vendorName != "" && strings.HasPrefix(strings.ToLower(shortDevName), strings.ToLower(vendorName)+" ") {
			shortDevName = strings.TrimSpace(shortDevName[len(vendorName):])
		}

		devs = append(devs, PCIDevice{
			BDF:          bdf,
			VendorID:     vendorID,
			DeviceID:     deviceID,
			Class:        "0x030000",
			ClassName:    "GPU / Display Controller",
			VendorName:   vendorName,
			DeviceName:   shortDevName,
			NUMANode:     0,
			CurrentWidth: pcieWidth,
			Driver:       driverDesc,
		})
		metrics = append(metrics, protocol.GPUDynamicMetric{
			Vendor:        vendorTag,
			Index:         idx,
			BDF:           bdf,
			Name:          name,
			DriverVersion: driverDesc,
			MemTotalMB:    vramMB,
		})
		idx++
	}
	return devs, metrics
}

// ParseDarwinAppleSoCProfile extracts integrated Apple Silicon SoC details (CPU P/E cores,
// on-die GPU cores/Metal, unified memory, and Apple Fabric NVMe) when running on an integrated Mac SoC.
// Returns nil on modular/Intel Macs with discrete DIMM slots and PCIe GPUs.
func ParseDarwinAppleSoCProfile(
	arch string,
	cpuModel string,
	totalCores int,
	perfCoresRaw string,
	effCoresRaw string,
	memRaw []byte,
	dispRaw []byte,
	storageCtrls []PCIDevice,
) *AppleSoCProfile {
	memSlots := ParseDarwinMemoryProfilerJSON(memRaw)
	dispPCIs, dispMetrics := ParseDarwinDisplaysProfilerJSON(dispRaw)

	hasUnifiedMem := len(memSlots) == 1 && strings.EqualFold(memSlots[0].Locator, "Unified Memory")
	hasAppleGPU := false
	for _, dev := range dispPCIs {
		if strings.EqualFold(dev.VendorID, "0x106b") || strings.Contains(strings.ToLower(dev.VendorName), "apple") {
			hasAppleGPU = true
			break
		}
	}
	isAppleCPU := strings.Contains(strings.ToLower(cpuModel), "apple ") || strings.EqualFold(strings.TrimSpace(arch), "arm64")

	if !hasUnifiedMem && !hasAppleGPU && !isAppleCPU {
		return nil
	}

	pCores := parseFirstPositiveInt(perfCoresRaw)
	eCores := parseFirstPositiveInt(effCoresRaw)
	if totalCores <= 0 && (pCores > 0 || eCores > 0) {
		totalCores = pCores + eCores
	}

	soc := &AppleSoCProfile{
		ChipName:         firstNonEmpty(cpuModel, "Apple Silicon"),
		Architecture:     "apple_soc",
		TotalCores:       totalCores,
		PerformanceCores: pCores,
		EfficiencyCores:  eCores,
	}

	if hasUnifiedMem {
		soc.UnifiedMemorySize = memSlots[0].Size
		soc.UnifiedMemoryType = memSlots[0].Type
		soc.UnifiedMemoryVendor = memSlots[0].Manufacturer
	} else if len(memSlots) == 1 && memSlots[0].Size != "" {
		soc.UnifiedMemorySize = memSlots[0].Size
		soc.UnifiedMemoryType = memSlots[0].Type
		soc.UnifiedMemoryVendor = memSlots[0].Manufacturer
	}

	// Parse GPU metadata from System Profiler Displays JSON directly.
	var dispDoc struct {
		Items []map[string]any `json:"SPDisplaysDataType"`
	}
	if json.Unmarshal(dispRaw, &dispDoc) == nil {
		for i, item := range dispDoc.Items {
			vendor := strings.ToLower(spString(item, "spdisplays_vendor") + " " + spString(item, "sppci_model"))
			if !strings.Contains(vendor, "apple") && i > 0 {
				continue
			}
			soc.GPUName = firstNonEmpty(spString(item, "sppci_model"), spString(item, "_name"))
			soc.GPUCores = parseFirstPositiveInt(spString(item, "sppci_cores"))
			metal := strings.TrimPrefix(spString(item, "spdisplays_mtlgpufamilysupport"), "spdisplays_")
			metal = strings.TrimSpace(strings.ReplaceAll(metal, "metal", "Metal "))
			if metal != "" {
				soc.MetalVersion = metal
			}
			if soc.ChipName == "Apple Silicon" && soc.GPUName != "" {
				soc.ChipName = soc.GPUName
			}
			break
		}
	}
	if soc.GPUName == "" && len(dispMetrics) > 0 {
		soc.GPUName = dispMetrics[0].Name
	}

	for _, c := range storageCtrls {
		if strings.Contains(c.BDF, "nvme") && c.DeviceName != "" {
			soc.StorageController = c.DeviceName
			break
		}
	}
	if soc.StorageController == "" && len(storageCtrls) > 0 {
		soc.StorageController = storageCtrls[0].DeviceName
	}
	return soc
}

func normalizeDarwinGPUVendor(vendorRaw, modelName string) (vendorID, vendorTag, vendorName string) {
	low := strings.ToLower(vendorRaw + " " + modelName)
	switch {
	case strings.Contains(low, "apple"):
		return "0x106b", "apple", "Apple"
	case strings.Contains(low, "amd") || strings.Contains(low, "ati") || strings.Contains(low, "radeon"):
		return "0x1002", "amd", "AMD"
	case strings.Contains(low, "nvidia") || strings.Contains(low, "geforce") || strings.Contains(low, "quadro"):
		return "0x10de", "nvidia", "NVIDIA"
	case strings.Contains(low, "intel"):
		return "0x8086", "intel", "Intel"
	default:
		clean := strings.TrimPrefix(strings.TrimSpace(vendorRaw), "sppci_vendor_")
		if clean == "" {
			clean = "GPU"
		}
		return "0x0000", strings.ToLower(clean), clean
	}
}

var darwinMemSizeRE = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(TB|GB|MB)`)

func parseDarwinVRAMMB(raw string) uint64 {
	m := darwinMemSizeRE.FindStringSubmatch(strings.TrimSpace(raw))
	if len(m) != 3 {
		return 0
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil || v <= 0 {
		return 0
	}
	switch strings.ToUpper(m[2]) {
	case "TB":
		return uint64(v * 1024 * 1024)
	case "GB":
		return uint64(v * 1024)
	case "MB":
		return uint64(v)
	default:
		return 0
	}
}

func parseFirstPositiveInt(raw string) int {
	var digits strings.Builder
	for _, r := range raw {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		} else if digits.Len() > 0 {
			break
		}
	}
	if digits.Len() == 0 {
		return 0
	}
	n, _ := strconv.Atoi(digits.String())
	return n
}

// ParseDarwinTopoStorage builds physical DiskDevice entries and grouping storage controller PCIDevice nodes
// from already-parsed `diskutil` + `system_profiler` structures.
func ParseDarwinTopoStorage(physicalDisks []string, spDrives map[string]DarwinSPDrive, diskInfos map[string]DarwinDiskutilInfo) ([]DiskDevice, []PCIDevice) {
	diskNames := collectDarwinPhysicalDiskSet(physicalDisks, spDrives, diskInfos)
	if len(diskNames) == 0 {
		return nil, nil
	}

	ctrlByBDF := make(map[string]PCIDevice)
	var ctrlOrder []string
	disks := make([]DiskDevice, 0, len(diskNames))

	for _, bsd := range diskNames {
		sp := spDrives[bsd]
		info := diskInfos[bsd]
		if info.Virtual {
			continue
		}

		proto := inferDarwinDiskProtocol(sp.Protocol, info.Protocol, info.SolidState, info.HasSolidState)
		sizeText := ""
		switch {
		case info.DiskSizeBytes > 0:
			sizeText = formatHumanBytes(info.DiskSizeBytes)
		case sp.SizeBytes > 0:
			sizeText = formatHumanBytes(sp.SizeBytes)
		case sp.SizeText != "":
			sizeText = sp.SizeText
		}

		ctrlBDF, ctrlName, ctrlClass, transport := classifyDarwinStorageBus(proto, sp.Controller)
		if _, exists := ctrlByBDF[ctrlBDF]; !exists {
			ctrlOrder = append(ctrlOrder, ctrlBDF)
			ctrlByBDF[ctrlBDF] = PCIDevice{
				BDF:        ctrlBDF,
				Class:      ctrlClass,
				ClassName:  "Storage Controller",
				DeviceName: ctrlName,
				NUMANode:   0,
				Driver:     firstNonEmpty(info.Protocol, sp.Protocol),
			}
		}

		disks = append(disks, DiskDevice{
			Name:          bsd,
			Size:          sizeText,
			Model:         firstNonEmpty(info.MediaName, sp.Model, bsd),
			Serial:        sp.Serial,
			Transport:     transport,
			ControllerBDF: ctrlBDF,
		})
	}

	sort.Strings(ctrlOrder)
	ctrls := make([]PCIDevice, 0, len(ctrlOrder))
	for _, bdf := range ctrlOrder {
		ctrls = append(ctrls, ctrlByBDF[bdf])
	}
	return disks, ctrls
}

func classifyDarwinStorageBus(proto, controllerName string) (bdf, name, classCode, transport string) {
	up := strings.ToUpper(proto)
	switch {
	case strings.Contains(up, "NVME"):
		return "darwin-ctrl:nvme", firstNonEmpty(controllerName, "Apple NVMe Storage Controller"), "0x010802", "nvme"
	case strings.Contains(up, "SATA"):
		return "darwin-ctrl:sata", firstNonEmpty(controllerName, "Apple SATA Controller"), "0x010601", "sata"
	case strings.Contains(up, "THUNDERBOLT"):
		return "darwin-ctrl:thunderbolt", "Thunderbolt Storage Controller", "0x018000", "thunderbolt"
	case strings.Contains(up, "USB"):
		return "darwin-ctrl:usb", "USB Storage Controller", "0x018000", "usb"
	default:
		return "darwin-ctrl:disk", firstNonEmpty(controllerName, "macOS Storage Controller"), "0x018000", strings.ToLower(proto)
	}
}

// ParseDarwinNetworkSetupPorts parses `networksetup -listallhardwareports` mapping BSD device -> port label.
func ParseDarwinNetworkSetupPorts(raw string) map[string]string {
	out := make(map[string]string)
	var curPort string
	for _, rawLine := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "Hardware Port:") {
			curPort = strings.TrimSpace(strings.TrimPrefix(line, "Hardware Port:"))
		} else if strings.HasPrefix(line, "Device:") {
			dev := strings.TrimSpace(strings.TrimPrefix(line, "Device:"))
			if dev != "" && curPort != "" {
				out[dev] = curPort
			}
			curPort = ""
		}
	}
	return out
}

// IsCountedDarwinTopoNIC selects physical / user-facing network interfaces on macOS.
func IsCountedDarwinTopoNIC(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return false
	}
	if strings.HasPrefix(lower, "en") {
		return true
	}
	return strings.HasPrefix(lower, "bridge")
}

// ParseDarwinIfconfigNIC parses `ifconfig [-v] <iface>` metadata into a topology PhysicalNIC.
// optionalExtraSpeeds provides fallback link speeds (Mbps) from SPAirPortDataType / SPNetworkDataType / wdutil.
func ParseDarwinIfconfigNIC(name, hwPortLabel, mac, ifconfigOut string, ifaceUp bool, fallbackSpeeds ...int) PhysicalNIC {
	operState := "down"
	if ifaceUp {
		operState = "up"
	}

	mediaSpeed := 0
	verboseSpeed := 0
	for _, rawLine := range strings.Split(strings.ReplaceAll(ifconfigOut, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(rawLine)
		lower := strings.ToLower(trimmed)
		switch {
		case strings.HasPrefix(lower, "status:"):
			st := strings.TrimSpace(strings.TrimPrefix(lower, "status:"))
			if st == "active" {
				operState = "up"
			} else if st == "inactive" || strings.Contains(st, "no carrier") {
				operState = "down"
			}
		case strings.HasPrefix(lower, "media:") && mediaSpeed == 0:
			mediaSpeed = parseDarwinMediaSpeedMbps(lower)
		case (strings.HasPrefix(lower, "uplink rate:") || strings.HasPrefix(lower, "downlink rate:") || strings.HasPrefix(lower, "link rate:")):
			if r := parseDarwinVerboseRateMbps(lower); r > verboseSpeed {
				verboseSpeed = r
			}
		}
	}

	speedMbps := mediaSpeed
	if speedMbps == 0 {
		speedMbps = verboseSpeed
	}
	if speedMbps == 0 {
		for _, fb := range fallbackSpeeds {
			if fb > 0 {
				speedMbps = fb
				break
			}
		}
	}
	// Do not report stale/nominal link speeds when interface status is explicitly down/inactive.
	if operState != "up" {
		speedMbps = 0
	}

	return PhysicalNIC{
		Name:      name,
		MAC:       mac,
		OperState: operState,
		SpeedMbps: speedMbps,
		Bridge:    hwPortLabel,
	}
}

var darwinVerboseRateRE = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(gbps|mbps|kbps)`)

func parseDarwinVerboseRateMbps(line string) int {
	m := darwinVerboseRateRE.FindStringSubmatch(line)
	if len(m) != 3 {
		return 0
	}
	val, err := strconv.ParseFloat(m[1], 64)
	if err != nil || val <= 0 {
		return 0
	}
	switch strings.ToLower(m[2]) {
	case "gbps":
		return int(val*1000 + 0.5)
	case "mbps":
		return int(val + 0.5)
	case "kbps":
		if val >= 1000 {
			return int(val/1000 + 0.5)
		}
		return 0
	default:
		return 0
	}
}

// ParseDarwinNetworkMediaSpeed parses `networksetup -getMedia <port>` output into Mbps.
func ParseDarwinNetworkMediaSpeed(raw string) int {
	best := 0
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		lower := strings.ToLower(strings.TrimSpace(line))
		if strings.HasPrefix(lower, "active:") || strings.HasPrefix(lower, "current setting:") {
			if s := parseDarwinMediaSpeedMbps(lower); s > best {
				best = s
			}
		}
	}
	return best
}

// ParseDarwinAirPortProfilerJSON extracts Wi-Fi TX PHY rate (Mbps) per BSD interface from
// `system_profiler SPAirPortDataType -json` and Ethernet media rates from `SPNetworkDataType -json`.
func ParseDarwinNetProfilerSpeedsJSON(raw []byte) map[string]int {
	speeds := make(map[string]int)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return speeds
	}

	// 1. SPAirPortDataType -> spairport_airport_interfaces[] -> _name + spairport_current_network_information.spairport_network_rate
	if airItems, ok := doc["SPAirPortDataType"].([]any); ok {
		for _, item := range airItems {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			ifaces, ok := m["spairport_airport_interfaces"].([]any)
			if !ok {
				continue
			}
			for _, rawIfc := range ifaces {
				ifc, ok := rawIfc.(map[string]any)
				if !ok {
					continue
				}
				name := spString(ifc, "_name")
				if name == "" {
					continue
				}
				if curNet, ok := ifc["spairport_current_network_information"].(map[string]any); ok {
					if rate := parseDarwinAnyRateMbps(curNet["spairport_network_rate"]); rate > 0 {
						speeds[name] = rate
					}
				}
			}
		}
	}

	// 2. SPNetworkDataType -> item.interface + Ethernet.MediaSubType
	if netItems, ok := doc["SPNetworkDataType"].([]any); ok {
		for _, item := range netItems {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			ifc := spString(m, "interface")
			if ifc == "" || speeds[ifc] > 0 {
				continue
			}
			if eth, ok := m["Ethernet"].(map[string]any); ok {
				if sub := spString(eth, "MediaSubType"); sub != "" {
					if rate := parseDarwinMediaSpeedMbps(strings.ToLower(sub)); rate > 0 {
						speeds[ifc] = rate
					}
				}
			}
		}
	}
	return speeds
}

func parseDarwinAnyRateMbps(v any) int {
	switch n := v.(type) {
	case float64:
		if n > 0 {
			return int(n + 0.5)
		}
	case string:
		trimmed := strings.TrimSpace(n)
		if r := parseDarwinVerboseRateMbps(trimmed); r > 0 {
			return r
		}
		if f, err := strconv.ParseFloat(trimmed, 64); err == nil && f > 0 {
			return int(f + 0.5)
		}
	}
	return 0
}

// ParseDarwinWdutilSpeeds extracts per-interface Wi-Fi Tx Rate (Mbps) from `wdutil info`.
func ParseDarwinWdutilSpeeds(raw string) map[string]int {
	speeds := make(map[string]int)
	var curIface string
	var curRate int
	flush := func() {
		if curIface != "" && curRate > 0 {
			speeds[curIface] = curRate
		}
		curIface = ""
		curRate = 0
	}

	for _, rawLine := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		val := strings.TrimSpace(v)
		switch key {
		case "interface name":
			flush()
			curIface = val
		case "tx rate":
			if curIface != "" {
				if r := parseDarwinVerboseRateMbps(val); r > 0 {
					curRate = r
				} else if f, err := strconv.ParseFloat(val, 64); err == nil && f > 0 {
					curRate = int(f + 0.5)
				}
			}
		}
	}
	flush()
	return speeds
}

var darwinBaseTMbpsRE = regexp.MustCompile(`(\d+)\s*(gbase|base)`)

func parseDarwinMediaSpeedMbps(mediaLine string) int {
	if strings.Contains(mediaLine, "10gbase") {
		return 10000
	}
	if strings.Contains(mediaLine, "5000base") {
		return 5000
	}
	if strings.Contains(mediaLine, "2500base") {
		return 2500
	}
	if strings.Contains(mediaLine, "1000base") {
		return 1000
	}
	if strings.Contains(mediaLine, "100base") {
		return 100
	}
	if strings.Contains(mediaLine, "10base") {
		return 10
	}
	if m := darwinBaseTMbpsRE.FindStringSubmatch(mediaLine); len(m) == 3 {
		n, err := strconv.Atoi(m[1])
		if err == nil && n > 0 {
			if m[2] == "gbase" {
				return n * 1000
			}
			return n
		}
	}
	return 0
}

// ParseDarwinARP parses `arp -an` and `route -n get default` output into normalized ARPNeighbors + gateway IP set.
func ParseDarwinARP(arpOut, routeDefaultOut string) ([]ARPNeighbor, map[string]bool) {
	gateways := make(map[string]bool)
	for _, rawLine := range strings.Split(strings.ReplaceAll(routeDefaultOut, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if strings.HasPrefix(trimmed, "gateway:") {
			gw := strings.TrimSpace(strings.TrimPrefix(trimmed, "gateway:"))
			if net.ParseIP(gw) != nil {
				gateways[gw] = true
			}
		}
	}

	var neighbors []ARPNeighbor
	seen := make(map[string]bool)
	for _, rawLine := range strings.Split(strings.ReplaceAll(arpOut, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.Contains(trimmed, "(incomplete)") {
			continue
		}
		openParen := strings.IndexByte(trimmed, '(')
		closeParen := strings.IndexByte(trimmed, ')')
		if openParen < 0 || closeParen <= openParen+1 {
			continue
		}
		ipStr := strings.TrimSpace(trimmed[openParen+1 : closeParen])
		ip := net.ParseIP(ipStr)
		if ip == nil || ip.IsMulticast() {
			continue
		}

		rest := strings.Fields(trimmed[closeParen+1:])
		// Expected tokens: "at" <mac> "on" <iface> ...
		var mac, iface string
		for i := 0; i+1 < len(rest); i++ {
			switch rest[i] {
			case "at":
				mac = normalizeColonMAC(rest[i+1])
			case "on":
				iface = rest[i+1]
			}
		}
		if mac == "" || mac == "ff:ff:ff:ff:ff:ff" || strings.HasPrefix(mac, "01:00:5e:") {
			continue
		}
		key := ipStr + "|" + mac + "|" + iface
		if seen[key] {
			continue
		}
		seen[key] = true
		neighbors = append(neighbors, ARPNeighbor{
			IP:    ipStr,
			MAC:   mac,
			Iface: iface,
		})
	}
	return neighbors, gateways
}

func normalizeColonMAC(raw string) string {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(raw)), ":")
	if len(parts) != 6 {
		return ""
	}
	for i, p := range parts {
		switch len(p) {
		case 1:
			parts[i] = "0" + p
		case 2:
		default:
			return ""
		}
	}
	return strings.Join(parts, ":")
}

// ParseDarwinLsofPorts decodes `lsof -nP -i<proto> ... -F pcn` output into PortBinding entries.
func ParseDarwinLsofPorts(proto, lsofOut string) []protocol.PortBinding {
	normProto := strings.ToLower(strings.TrimSpace(proto))
	if normProto == "" {
		normProto = "tcp"
	}
	var (
		bindings []protocol.PortBinding
		seen     = make(map[string]struct{})
		curPID   int
		curCmd   string
	)
	for _, rawLine := range strings.Split(strings.ReplaceAll(lsofOut, "\r\n", "\n"), "\n") {
		if rawLine == "" {
			continue
		}
		tag := rawLine[0]
		val := rawLine[1:]
		switch tag {
		case 'p':
			curPID, _ = strconv.Atoi(strings.TrimSpace(val))
			curCmd = ""
		case 'c':
			curCmd = strings.TrimSpace(val)
		case 'n':
			ep := strings.TrimSpace(val)
			if ep == "" || ep == "*:*" || strings.Contains(ep, "->") {
				continue
			}
			addr, port := splitHostPort(ep)
			if port <= 0 {
				continue
			}
			if addr == "*" {
				addr = "0.0.0.0"
			}
			key := fmt.Sprintf("%s|%s|%d|%d|%s", normProto, addr, port, curPID, curCmd)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			bindings = append(bindings, protocol.PortBinding{
				Proto:   normProto,
				Address: addr,
				Port:    port,
				PID:     curPID,
				Process: curCmd,
			})
		}
	}
	return bindings
}

// MergeAndSortPortBindings merges, deduplicates, and sorts listening port slices by port then proto.
func MergeAndSortPortBindings(groups ...[]protocol.PortBinding) []protocol.PortBinding {
	var out []protocol.PortBinding
	seen := make(map[string]struct{})
	for _, grp := range groups {
		for _, b := range grp {
			key := fmt.Sprintf("%s|%s|%d|%s", b.Proto, b.Address, b.Port, b.Process)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Port != out[j].Port {
			return out[i].Port < out[j].Port
		}
		return out[i].Proto < out[j].Proto
	})
	return out
}

var darwinBatteryTempRE = regexp.MustCompile(`"Temperature"\s*=\s*(\d+)`)

// ParseDarwinBatterySensors extracts verified battery thermal reading from `ioreg -r -c AppleSmartBattery -w 0`.
func ParseDarwinBatterySensors(ioregOut string) []protocol.SensorReading {
	m := darwinBatteryTempRE.FindStringSubmatch(ioregOut)
	if len(m) != 2 {
		return nil
	}
	raw, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return nil
	}
	// AppleSmartBattery reports Temperature in deci-Kelvin (0.1 K), e.g. 3015 -> 28.35 °C.
	tempC := raw/10.0 - 273.15
	if tempC < 0 || tempC > 100 {
		return nil
	}
	tempC = float64(int(tempC*10+0.5)) / 10.0
	return []protocol.SensorReading{
		{
			Name:   "Battery Thermal",
			Kind:   "temp",
			Value:  tempC,
			Unit:   "°C",
			Source: "AppleSmartBattery",
		},
	}
}

// CountDarwinLaunchdServices counts unique loaded jobs in `launchctl list` output.
func CountDarwinLaunchdServices(launchctlListOut string) int {
	labels := make(map[string]struct{})
	for _, rawLine := range strings.Split(strings.ReplaceAll(launchctlListOut, "\r\n", "\n"), "\n") {
		fields := strings.Fields(strings.TrimSpace(rawLine))
		if len(fields) < 3 {
			continue
		}
		if fields[0] == "PID" && fields[2] == "Label" {
			continue
		}
		label := fields[2]
		if label != "" {
			labels[label] = struct{}{}
		}
	}
	return len(labels)
}
