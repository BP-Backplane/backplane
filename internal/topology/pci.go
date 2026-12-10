// Package topology collects detailed single-node hardware, PCIe/GPU/storage/network topology, and virtualization trees.
package topology

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BP-Backplane/backplane/pkg/graph"
)

// PCIDevice describes a single PCIe function discovered via sysfs and lspci.
type PCIDevice struct {
	BDF          string   `json:"bdf"`
	VendorID     string   `json:"vendor_id"`
	DeviceID     string   `json:"device_id"`
	Class        string   `json:"class"` // e.g. "0x030200"
	ClassName    string   `json:"class_name,omitempty"`
	VendorName   string   `json:"vendor_name,omitempty"`
	DeviceName   string   `json:"device_name,omitempty"`
	NUMANode     int      `json:"numa_node"`
	CurrentSpeed string   `json:"current_link_speed,omitempty"`
	CurrentWidth int      `json:"current_link_width,omitempty"`
	MaxSpeed     string   `json:"max_link_speed,omitempty"`
	MaxWidth     int      `json:"max_link_width,omitempty"`
	Driver       string   `json:"driver,omitempty"`
	AncestorBDFs []string `json:"ancestor_bdfs,omitempty"`
}

// PCIeSlot represents a physical motherboard/riser expansion slot from SMBIOS Type 9.
type PCIeSlot struct {
	Designation  string `json:"designation"`
	SlotType     string `json:"slot_type,omitempty"`
	DataBusWidth string `json:"data_bus_width,omitempty"`
	CurrentUsage string `json:"current_usage,omitempty"`
	Length       string `json:"length,omitempty"`
	ID           string `json:"id,omitempty"`
	BusAddress   string `json:"bus_address,omitempty"`
}

// DIMMSlot represents a memory slot (populated or empty) from SMBIOS Type 17.
type DIMMSlot struct {
	Locator          string `json:"locator"`
	BankLocator      string `json:"bank_locator,omitempty"`
	Size             string `json:"size"`
	Type             string `json:"type,omitempty"`
	Speed            string `json:"speed,omitempty"`
	ConfiguredSpeed  string `json:"configured_speed,omitempty"`
	Manufacturer     string `json:"manufacturer,omitempty"`
	PartNumber       string `json:"part_number,omitempty"`
	SerialNumber     string `json:"serial_number,omitempty"`
	MemoryTechnology string `json:"memory_technology,omitempty"`
	NonVolatileSize  string `json:"non_volatile_size,omitempty"`
	VolatileSize     string `json:"volatile_size,omitempty"`
	OperatingMode    string `json:"operating_mode,omitempty"`
	FormFactor       string `json:"form_factor,omitempty"`
	IsPMem           bool   `json:"is_pmem,omitempty"`
	Populated        bool   `json:"populated"`
}

var bdfPattern = regexp.MustCompile(`^[0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-7]$`)

// CollectPCIDevices walks /sys/bus/pci/devices and enriches metadata using lspci -Dmm.
func CollectPCIDevices() []PCIDevice {
	entries, err := os.ReadDir("/sys/bus/pci/devices")
	if err != nil {
		return nil
	}

	lspciMap := make(map[string]lspciEntry)
	if out, err := runCmdWithTimeout(5*time.Second, "lspci", "-Dmm"); err == nil {
		lspciMap = ParseLspciMM(string(out))
	}

	devices := make([]PCIDevice, 0, len(entries))
	for _, entry := range entries {
		bdf := graph.NormalizeBDF(entry.Name())
		if !bdfPattern.MatchString(bdf) {
			continue
		}
		devDir := filepath.Join("/sys/bus/pci/devices", entry.Name())
		dev := PCIDevice{
			BDF:          bdf,
			VendorID:     readTrimmed(filepath.Join(devDir, "vendor")),
			DeviceID:     readTrimmed(filepath.Join(devDir, "device")),
			Class:        readTrimmed(filepath.Join(devDir, "class")),
			NUMANode:     readInt(filepath.Join(devDir, "numa_node"), -1),
			CurrentSpeed: readTrimmed(filepath.Join(devDir, "current_link_speed")),
			CurrentWidth: readInt(filepath.Join(devDir, "current_link_width"), 0),
			MaxSpeed:     readTrimmed(filepath.Join(devDir, "max_link_speed")),
			MaxWidth:     readInt(filepath.Join(devDir, "max_link_width"), 0),
			AncestorBDFs: resolveAncestorBDFs(devDir, bdf),
		}
		if target, err := os.Readlink(filepath.Join(devDir, "driver")); err == nil {
			dev.Driver = filepath.Base(target)
		}
		if info, ok := lspciMap[bdf]; ok {
			dev.ClassName = info.ClassName
			dev.VendorName = info.VendorName
			dev.DeviceName = info.DeviceName
		}
		devices = append(devices, dev)
	}

	sort.Slice(devices, func(i, j int) bool { return devices[i].BDF < devices[j].BDF })
	return devices
}

type lspciEntry struct {
	ClassName  string
	VendorName string
	DeviceName string
}

// ParseLspciMM parses `lspci -Dmm` output into a map keyed by normalized BDF.
func ParseLspciMM(output string) map[string]lspciEntry {
	result := make(map[string]lspciEntry)
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		spaceIdx := strings.IndexByte(line, ' ')
		if spaceIdx <= 0 {
			continue
		}
		bdf := graph.NormalizeBDF(line[:spaceIdx])
		fields := parseQuotedFields(line[spaceIdx+1:])
		if len(fields) < 3 {
			continue
		}
		result[bdf] = lspciEntry{
			ClassName:  fields[0],
			VendorName: fields[1],
			DeviceName: fields[2],
		}
	}
	return result
}

func parseQuotedFields(s string) []string {
	var fields []string
	var cur strings.Builder
	inQuotes := false
	escaped := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' && inQuotes {
			escaped = true
			continue
		}
		if ch == '"' {
			if inQuotes {
				fields = append(fields, cur.String())
				cur.Reset()
				inQuotes = false
			} else {
				inQuotes = true
			}
			continue
		}
		if inQuotes {
			cur.WriteByte(ch)
		}
	}
	return fields
}

// CollectDMISlots invokes `dmidecode -t 9` when available and parses SMBIOS Type 9 slots.
func CollectDMISlots() []PCIeSlot {
	out, err := runCmdWithTimeout(5*time.Second, "dmidecode", "-t", "9")
	if err != nil {
		return nil
	}
	return ParseDMISlots(string(out))
}

// ParseDMISlots parses SMBIOS Type 9 expansion slot sections from dmidecode output.
func ParseDMISlots(output string) []PCIeSlot {
	var slots []PCIeSlot
	var cur *PCIeSlot

	flush := func() {
		if cur != nil && cur.Designation != "" {
			slots = append(slots, *cur)
		}
		cur = nil
	}

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "System Slot Information" {
			flush()
			cur = &PCIeSlot{}
			continue
		}
		if cur == nil {
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch strings.TrimSpace(key) {
		case "Designation":
			cur.Designation = val
		case "Type":
			cur.SlotType = val
		case "Data Bus Width":
			cur.DataBusWidth = val
		case "Current Usage":
			cur.CurrentUsage = val
		case "Length":
			cur.Length = val
		case "ID":
			cur.ID = val
		case "Bus Address":
			cur.BusAddress = graph.NormalizeBDF(val)
		}
	}
	flush()
	return slots
}

// CollectDMIDIMMs invokes `dmidecode -t 17` when available and parses memory DIMM slots.
func CollectDMIDIMMs() []DIMMSlot {
	out, err := runCmdWithTimeout(5*time.Second, "dmidecode", "-t", "17")
	if err != nil {
		return nil
	}
	return ParseDMIDIMMs(string(out))
}

// ParseDMIDIMMs parses SMBIOS Type 17 memory device blocks from dmidecode output.
func ParseDMIDIMMs(output string) []DIMMSlot {
	var dimms []DIMMSlot
	var cur *DIMMSlot

	flush := func() {
		if cur != nil && cur.Locator != "" {
			lowerSize := strings.ToLower(cur.Size)
			cur.Populated = cur.Size != "" && !strings.Contains(lowerSize, "no module")
			lowerType := strings.ToLower(cur.Type)
			lowerTech := strings.ToLower(cur.MemoryTechnology)
			lowerNV := strings.ToLower(cur.NonVolatileSize)
			cur.IsPMem = cur.Populated && (strings.Contains(lowerType, "non-volatile") ||
				strings.Contains(lowerType, "nvdimm") ||
				strings.Contains(lowerTech, "persistent") ||
				strings.Contains(lowerTech, "nvdimm") ||
				(lowerNV != "" && lowerNV != "none" && lowerNV != "unknown" && !strings.HasPrefix(lowerNV, "0 ")))
			dimms = append(dimms, *cur)
		}
		cur = nil
	}

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "Memory Device" {
			flush()
			cur = &DIMMSlot{}
			continue
		}
		if cur == nil {
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch strings.TrimSpace(key) {
		case "Locator":
			cur.Locator = val
		case "Bank Locator":
			cur.BankLocator = val
		case "Size":
			cur.Size = val
		case "Type":
			cur.Type = val
		case "Speed":
			cur.Speed = val
		case "Configured Memory Speed":
			cur.ConfiguredSpeed = val
		case "Manufacturer":
			cur.Manufacturer = val
		case "Part Number":
			cur.PartNumber = val
		case "Serial Number":
			cur.SerialNumber = val
		case "Memory Technology":
			cur.MemoryTechnology = val
		case "Non-volatile Size":
			cur.NonVolatileSize = val
		case "Volatile Size":
			cur.VolatileSize = val
		case "Operating Mode Capability":
			cur.OperatingMode = val
		case "Form Factor":
			cur.FormFactor = val
		}
	}
	flush()
	return dimms
}

// MatchSlotForDevice finds the physical PCIe slot matching a device BDF or any ancestor bridge BDF.
func MatchSlotForDevice(dev PCIDevice, slots []PCIeSlot) *PCIeSlot {
	byBDF := make(map[string]PCIeSlot, len(slots))
	for _, s := range slots {
		if s.BusAddress != "" {
			byBDF[s.BusAddress] = s
		}
	}
	if slot, ok := byBDF[dev.BDF]; ok {
		return &slot
	}
	for _, anc := range dev.AncestorBDFs {
		if slot, ok := byBDF[anc]; ok {
			return &slot
		}
	}
	return nil
}

// CollectCPUTopology returns sorted physical CPU socket IDs and a NUMA-node-to-socket map.
func CollectCPUTopology() (sockets []int, numaToSocket map[int]int) {
	numaToSocket = make(map[int]int)
	matches, err := filepath.Glob("/sys/devices/system/cpu/cpu[0-9]*")
	if err != nil || len(matches) == 0 {
		return []int{0}, numaToSocket
	}
	seen := make(map[int]struct{})
	for _, cpuDir := range matches {
		sockID := readInt(filepath.Join(cpuDir, "topology", "physical_package_id"), -1)
		if sockID < 0 {
			continue
		}
		seen[sockID] = struct{}{}

		nodeLinks, _ := filepath.Glob(filepath.Join(cpuDir, "node[0-9]*"))
		for _, nl := range nodeLinks {
			base := filepath.Base(nl)
			if numaID, err := strconv.Atoi(strings.TrimPrefix(base, "node")); err == nil {
				numaToSocket[numaID] = sockID
			}
		}
	}
	if len(seen) == 0 {
		return []int{0}, numaToSocket
	}
	sockets = make([]int, 0, len(seen))
	for id := range seen {
		sockets = append(sockets, id)
	}
	sort.Ints(sockets)
	return sockets, numaToSocket
}

// CalculatePCIeMaxGBps estimates unidirectional payload bandwidth in GB/s from link speed and width.
func CalculatePCIeMaxGBps(speed string, width int) float64 {
	if width <= 0 {
		return 0
	}
	lower := strings.ToLower(speed)
	var perLaneGBps float64
	switch {
	case strings.Contains(lower, "64.0"):
		perLaneGBps = 7.877 // Gen6
	case strings.Contains(lower, "32.0"):
		perLaneGBps = 3.938 // Gen5
	case strings.Contains(lower, "16.0"):
		perLaneGBps = 1.969 // Gen4
	case strings.Contains(lower, "8.0"):
		perLaneGBps = 0.985 // Gen3
	case strings.Contains(lower, "5.0"):
		perLaneGBps = 0.500 // Gen2 (8b/10b)
	case strings.Contains(lower, "2.5"):
		perLaneGBps = 0.250 // Gen1 (8b/10b)
	default:
		return 0
	}
	return perLaneGBps * float64(width)
}

func resolveAncestorBDFs(devDir, selfBDF string) []string {
	resolved, err := filepath.EvalSymlinks(devDir)
	if err != nil {
		return nil
	}
	parts := strings.Split(filepath.Clean(resolved), string(filepath.Separator))
	var ancestors []string
	// Walk backward from nearest parent toward root port.
	for i := len(parts) - 1; i >= 0; i-- {
		cand := graph.NormalizeBDF(parts[i])
		if cand == selfBDF || !bdfPattern.MatchString(cand) {
			continue
		}
		ancestors = append(ancestors, cand)
	}
	return ancestors
}

func readTrimmed(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readInt(path string, fallback int) int {
	s := readTrimmed(path)
	if s == "" {
		return fallback
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return fallback
	}
	return v
}

// IsPCIeSwitchBridge reports whether a PCI device is a dedicated PCIe switch bridge port.
func IsPCIeSwitchBridge(dev PCIDevice) bool {
	cls := strings.ToLower(dev.Class)
	if !strings.HasPrefix(cls, "0x0604") {
		return false
	}
	vid := strings.ToLower(dev.VendorID)
	switch vid {
	case "0x10b5", "0x1000", "0x11f8", "0x111d", "0x1fa4", "0x12d8", "0x1bd4":
		return true
	}
	combined := strings.ToLower(dev.VendorName + " " + dev.DeviceName)
	return strings.Contains(combined, "expressfabric") ||
		strings.Contains(combined, "pcie switch") ||
		strings.Contains(combined, "pci express switch") ||
		strings.Contains(combined, "pex")
}

// IsNVSwitchPCI reports whether a PCI device is an NVIDIA NVSwitch fabric bridge.
func IsNVSwitchPCI(dev PCIDevice) bool {
	if strings.ToLower(dev.VendorID) != "0x10de" {
		return false
	}
	cls := strings.ToLower(dev.Class)
	return strings.HasPrefix(cls, "0x0680") || strings.Contains(strings.ToLower(dev.DeviceName), "nvswitch")
}

// ShortSwitchName builds a concise human-readable name for a PCIe switch chip.
func ShortSwitchName(dev PCIDevice) string {
	name := strings.TrimSpace(dev.DeviceName)
	if name != "" {
		if strings.HasPrefix(name, "Device ") && dev.VendorName != "" {
			vendorShort := strings.Fields(dev.VendorName)[0]
			return fmt.Sprintf("%s Switch %s", vendorShort, strings.TrimPrefix(name, "Device "))
		}
		// e.g. "PEX9781 97-Lane, 25-Port PCIe Gen 3 (8.0 GT/s) ExpressFabric Switch" -> "PEX9781"
		if fields := strings.Fields(name); len(fields) > 0 && len(fields[0]) >= 4 {
			return fields[0]
		}
		return name
	}
	return fmt.Sprintf("PCIe Switch %s", dev.BDF)
}
