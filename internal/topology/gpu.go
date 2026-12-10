package topology

import (
	"encoding/json"
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BP-Backplane/backplane/pkg/graph"
	"github.com/BP-Backplane/backplane/pkg/protocol"
)

var ansiEscapePattern = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)

// GPUTopoLink represents a peer-to-peer interconnect discovered from nvidia-smi / mx-smi / rocm-smi / npu-smi.
type GPUTopoLink struct {
	Vendor    string `json:"vendor,omitempty"`
	FromIndex int    `json:"from_index"`
	ToIndex   int    `json:"to_index"`
	LinkType  string `json:"link_type"` // e.g. "NV1", "NV2", "HCCS", "MX4", "XGMI2", "PIX", "PXB"
	SpeedGbps int    `json:"speed_gbps,omitempty"`
	LaneMode  int    `json:"lane_mode,omitempty"`
}

// CollectGPUInfo gathers NVIDIA GPU, Huawei Ascend NPU, and MetaX GPU metrics/topology when vendor CLI
// tools are present, plus kernel Xid/GPU error lines from dmesg.
func CollectGPUInfo() (metrics []protocol.GPUDynamicMetric, links []GPUTopoLink, alerts []string) {
	if _, err := exec.LookPath("nvidia-smi"); err == nil {
		out, err := runCmdWithTimeout(
			8*time.Second,
			"nvidia-smi",
			"--query-gpu=index,pci.bus_id,name,vbios_version,utilization.gpu,utilization.memory,memory.used,memory.total,temperature.gpu,power.draw,power.limit,ecc.errors.corrected.aggregate.total,ecc.errors.uncorrected.aggregate.total,driver_version,pcie.link.gen.current,pcie.link.gen.max,pcie.link.width.current,pcie.link.width.max",
			"--format=csv,noheader,nounits",
		)
		var nvMetrics []protocol.GPUDynamicMetric
		if err == nil {
			nvMetrics = tagVendor(ParseNvidiaSMIQuery(string(out)), "nvidia")
		}

		if len(nvMetrics) > 0 {
			nvStatusOut, _ := runCmdWithTimeout(8*time.Second, "nvidia-smi", "nvlink", "-s")
			nvErrOut, _ := runCmdWithTimeout(8*time.Second, "nvidia-smi", "nvlink", "-e")
			MergeNvidiaNVLinkMetrics(nvMetrics, string(nvStatusOut), string(nvErrOut))
			metrics = append(metrics, nvMetrics...)
		}

		topoOut, err := runCmdWithTimeout(8*time.Second, "nvidia-smi", "topo", "-m")
		if err == nil {
			links = append(links, tagLinkVendor(ParseNvidiaTopoMatrix(string(topoOut)), "nvidia")...)
		}
	}

	if npuMetrics, npuLinks, npuAlerts := collectAscendNPU(); len(npuMetrics) > 0 {
		metrics = append(metrics, npuMetrics...)
		links = append(links, npuLinks...)
		alerts = append(alerts, npuAlerts...)
	}

	if mxMetrics, mxLinks := collectMetaX(); len(mxMetrics) > 0 {
		metrics = append(metrics, mxMetrics...)
		links = append(links, mxLinks...)
	}

	if amdMetrics, amdLinks := collectAMDGPU(); len(amdMetrics) > 0 {
		metrics = append(metrics, amdMetrics...)
		links = append(links, amdLinks...)
	}

	// Generic Linux /sys/class/drm fallback for discrete accelerators not already covered by a vendor CLI
	// (e.g. Intel Arc/Max/Gaudi, Hygon DCU, Cambricon, or AMD GPUs without rocm-smi).
	seenBDFs := make(map[string]bool, len(metrics))
	for _, m := range metrics {
		if m.BDF != "" {
			seenBDFs[graph.NormalizeBDF(m.BDF)] = true
		}
	}
	metrics = append(metrics, collectDRMGPUFallback(seenBDFs)...)

	alerts = append(alerts, collectGPUKernelAlerts()...)
	return metrics, links, alerts
}

// ParseNPUSMIInfo parses the summary table emitted by Huawei `npu-smi info`.
func ParseNPUSMIInfo(output string) []protocol.GPUDynamicMetric {
	var out []protocol.GPUDynamicMetric
	var pending *protocol.GPUDynamicMetric

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(ansiEscapePattern.ReplaceAllString(rawLine, ""))
		if !strings.HasPrefix(line, "|") || !strings.HasSuffix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) != 3 {
			continue
		}
		c0 := strings.Fields(cells[0])
		c1 := strings.Fields(cells[1])
		c2 := strings.Fields(cells[2])
		if len(c0) == 0 || len(c1) == 0 {
			continue
		}
		if c0[0] == "NPU" || c0[0] == "Chip" {
			continue
		}

		// Row 1 of card block: | <idx> <name> | <health> | <power> <temp> ... |
		if pending == nil {
			idx, err := strconv.Atoi(c0[0])
			if err != nil {
				continue
			}
			name := "Ascend NPU"
			if len(c0) >= 2 {
				name = "Ascend " + c0[1]
			}
			m := protocol.GPUDynamicMetric{
				Index: idx,
				Name:  name,
			}
			if len(c2) >= 2 {
				m.PowerW = parseFloatSafe(c2[0])
				m.TempC = parseFloatSafe(c2[1])
			}
			pending = &m
			continue
		}

		// Row 2 of card block: | <chip> | <bus-id> | <aicore%> <mem_used / mem_total> <hbm_used / hbm_total> |
		pending.BDF = graph.NormalizeBDF(c1[0])
		if len(c2) >= 1 {
			pending.UtilGPU = parseFloatSafe(c2[0])
		}
		// Extract the last "used / total" pair (HBM on 910B, fallback to Memory).
		pairs := parseSlashPairs(cells[2])
		if len(pairs) > 0 {
			last := pairs[len(pairs)-1]
			if last[1] > 0 {
				pending.MemUsedMB = last[0]
				pending.MemTotalMB = last[1]
			} else if len(pairs) > 1 && pairs[0][1] > 0 {
				pending.MemUsedMB = pairs[0][0]
				pending.MemTotalMB = pairs[0][1]
			}
		}
		if pending.BDF != "" {
			out = append(out, *pending)
		}
		pending = nil
	}
	return out
}

func parseSlashPairs(cell string) [][2]uint64 {
	// Normalize "32392/ 32768" or "2966 / 32768" into spaced tokens around "/".
	normalized := strings.ReplaceAll(cell, "/", " / ")
	tokens := strings.Fields(normalized)
	var pairs [][2]uint64
	for i := 1; i+1 < len(tokens); i++ {
		if tokens[i] == "/" {
			used := parseUintSafe(tokens[i-1])
			total := parseUintSafe(tokens[i+1])
			pairs = append(pairs, [2]uint64{used, total})
		}
	}
	return pairs
}

// ParseNvidiaSMIQuery parses CSV output from nvidia-smi --query-gpu.
func ParseNvidiaSMIQuery(output string) []protocol.GPUDynamicMetric {
	var out []protocol.GPUDynamicMetric
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		cols := strings.Split(line, ",")
		if len(cols) < 13 {
			continue
		}
		for i := range cols {
			cols[i] = strings.TrimSpace(cols[i])
		}
		idx, err := strconv.Atoi(cols[0])
		if err != nil {
			continue
		}
		var driverVersion string
		if len(cols) > 13 {
			driverVersion = cleanNA(cols[13])
		}
		m := protocol.GPUDynamicMetric{
			DriverVersion:  driverVersion,
			Index:          idx,
			BDF:            graph.NormalizeBDF(cols[1]),
			Name:           cols[2],
			VBIOS:          cleanNA(cols[3]),
			UtilGPU:        parseFloatSafe(cols[4]),
			UtilMem:        parseFloatSafe(cols[5]),
			MemUsedMB:      parseUintSafe(cols[6]),
			MemTotalMB:     parseUintSafe(cols[7]),
			TempC:          parseFloatSafe(cols[8]),
			PowerW:         parseFloatSafe(cols[9]),
			PowerLimitW:    parseFloatSafe(cols[10]),
			ECCCorrected:   parseUintSafe(cols[11]),
			ECCUncorrected: parseUintSafe(cols[12]),
		}
		if len(cols) >= 18 {
			curGen := int(parseUintSafe(cols[14]))
			maxGen := int(parseUintSafe(cols[15]))
			curWidth := int(parseUintSafe(cols[16]))
			maxWidth := int(parseUintSafe(cols[17]))
			if curGen > 0 && curWidth > 0 {
				uniGBs := pcieEffectiveGBsPerLane(curGen) * float64(curWidth)
				health := "OK"
				if (maxGen > 0 && curGen < maxGen) || (maxWidth > 0 && curWidth < maxWidth) || m.ECCUncorrected > 0 {
					health = "Degraded"
				}
				m.Interconnect = &protocol.GPUInterconnectStatus{
					Protocol:         "PCIe",
					HealthStatus:     health,
					ActiveLinks:      curWidth,
					TotalLinks:       maxInt(maxWidth, curWidth),
					LinkDetail:       fmt.Sprintf("Gen%d x%d", curGen, curWidth),
					SpeedGbps:        int(math.Round(uniGBs * 8)),
					BandwidthUniGBs:  math.Round(uniGBs*10) / 10,
					BandwidthBidiGBs: math.Round(uniGBs*20) / 10,
					TotalRetries:     m.ECCCorrected,
					TotalErrors:      m.ECCUncorrected,
				}
			}
		}
		out = append(out, m)
	}
	return out
}

func pcieEffectiveGBsPerLane(gen int) float64 {
	switch gen {
	case 1:
		return 0.25
	case 2:
		return 0.5
	case 3:
		return 0.9846
	case 4:
		return 1.9692
	case 5:
		return 3.9385
	case 6:
		return 7.56
	default:
		return 0.9846
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// MergeNvidiaNVLinkMetrics parses `nvidia-smi nvlink -s` and `nvidia-smi nvlink -e` and attaches
// per-card NVLink status, aggregate bandwidth, and replay/recovery/CRC error counters.
func MergeNvidiaNVLinkMetrics(metrics []protocol.GPUDynamicMetric, statusOut, errOut string) {
	byIdx := make(map[int]*protocol.GPUDynamicMetric, len(metrics))
	for i := range metrics {
		byIdx[metrics[i].Index] = &metrics[i]
	}

	type nvAgg struct {
		totalLinks   int
		activeLinks  int
		uniGBs       float64
		perLinkGBs   float64
		replayErrs   uint64
		recoveryErrs uint64
		crcErrs      uint64
	}
	aggs := make(map[int]*nvAgg)
	getAgg := func(idx int) *nvAgg {
		if a, ok := aggs[idx]; ok {
			return a
		}
		a := &nvAgg{}
		aggs[idx] = a
		return a
	}

	curGPU := -1
	for _, rawLine := range strings.Split(statusOut, "\n") {
		line := strings.TrimSpace(ansiEscapePattern.ReplaceAllString(rawLine, ""))
		if strings.HasPrefix(line, "GPU ") {
			rest := strings.TrimPrefix(line, "GPU ")
			if colon := strings.IndexByte(rest, ':'); colon > 0 {
				if idx, err := strconv.Atoi(strings.TrimSpace(rest[:colon])); err == nil {
					curGPU = idx
				}
			}
			continue
		}
		if curGPU < 0 || !strings.HasPrefix(line, "Link ") {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		val := strings.TrimSpace(line[colon+1:])
		a := getAgg(curGPU)
		a.totalLinks++
		low := strings.ToLower(val)
		if strings.Contains(low, "inactive") || strings.Contains(low, "n/a") {
			continue
		}
		fields := strings.Fields(val)
		if len(fields) > 0 {
			if sp := parseFloatSafe(fields[0]); sp > 0 {
				a.activeLinks++
				a.uniGBs += sp
				if a.perLinkGBs == 0 {
					a.perLinkGBs = sp
				}
			}
		}
	}

	curGPU = -1
	for _, rawLine := range strings.Split(errOut, "\n") {
		line := strings.TrimSpace(ansiEscapePattern.ReplaceAllString(rawLine, ""))
		if strings.HasPrefix(line, "GPU ") {
			rest := strings.TrimPrefix(line, "GPU ")
			if colon := strings.IndexByte(rest, ':'); colon > 0 {
				if idx, err := strconv.Atoi(strings.TrimSpace(rest[:colon])); err == nil {
					curGPU = idx
				}
			}
			continue
		}
		if curGPU < 0 || !strings.HasPrefix(line, "Link ") {
			continue
		}
		a := getAgg(curGPU)
		lastColon := strings.LastIndexByte(line, ':')
		if lastColon < 0 {
			continue
		}
		cnt := parseUintSafe(strings.TrimSpace(line[lastColon+1:]))
		low := strings.ToLower(line)
		switch {
		case strings.Contains(low, "replay"):
			a.replayErrs += cnt
		case strings.Contains(low, "recovery"):
			a.recoveryErrs += cnt
		case strings.Contains(low, "crc"):
			a.crcErrs += cnt
		}
	}

	for idx, a := range aggs {
		m, ok := byIdx[idx]
		if !ok || a.totalLinks == 0 {
			continue
		}
		health := "OK"
		if a.activeLinks == 0 {
			health = "Down"
		} else if a.activeLinks < a.totalLinks || a.recoveryErrs+a.crcErrs > 0 {
			health = "Degraded"
		}
		detail := ""
		if a.perLinkGBs > 0 {
			detail = fmt.Sprintf("%.1f GB/s/L", a.perLinkGBs)
		}
		m.Interconnect = &protocol.GPUInterconnectStatus{
			Protocol:         "NVLink",
			HealthStatus:     health,
			ActiveLinks:      a.activeLinks,
			TotalLinks:       a.totalLinks,
			LinkDetail:       detail,
			SpeedGbps:        int(math.Round(a.uniGBs * 8)),
			BandwidthUniGBs:  math.Round(a.uniGBs*10) / 10,
			BandwidthBidiGBs: math.Round(a.uniGBs*20) / 10,
			TotalRetries:     a.replayErrs,
			TotalErrors:      a.recoveryErrs + a.crcErrs,
		}
	}
}

// ParseNvidiaTopoMatrix extracts peer GPU links (NV* and PCIe PIX/PXB) from `nvidia-smi topo -m`.
func ParseNvidiaTopoMatrix(output string) []GPUTopoLink {
	lines := strings.Split(output, "\n")
	var gpuCols []int
	var links []GPUTopoLink

	for _, rawLine := range lines {
		line := strings.TrimSpace(ansiEscapePattern.ReplaceAllString(rawLine, ""))
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}

		// Header row starts with GPU0, GPU1, ...
		if len(gpuCols) == 0 && strings.HasPrefix(fields[0], "GPU") {
			for _, f := range fields {
				if strings.HasPrefix(f, "GPU") && len(f) > 3 {
					if idx, err := strconv.Atoi(strings.TrimPrefix(f, "GPU")); err == nil {
						gpuCols = append(gpuCols, idx)
					}
				}
			}
			continue
		}

		if len(gpuCols) == 0 || !strings.HasPrefix(fields[0], "GPU") {
			continue
		}
		rowIdx, err := strconv.Atoi(strings.TrimPrefix(fields[0], "GPU"))
		if err != nil {
			continue
		}
		for colPos, colIdx := range gpuCols {
			if colPos+1 >= len(fields) {
				break
			}
			if colIdx <= rowIdx {
				continue // emit each undirected pair once
			}
			linkType := fields[colPos+1]
			if isInterestingPeerLink(linkType) {
				links = append(links, GPUTopoLink{
					FromIndex: rowIdx,
					ToIndex:   colIdx,
					LinkType:  linkType,
				})
			}
		}
	}
	return links
}

func isInterestingPeerLink(linkType string) bool {
	u := strings.ToUpper(strings.TrimSpace(linkType))
	if strings.HasPrefix(u, "NV") ||
		strings.HasPrefix(u, "MX") ||
		strings.HasPrefix(u, "XGMI") ||
		strings.HasPrefix(u, "HCCS") {
		return true
	}
	switch u {
	case "PIX", "PXB":
		return true
	default:
		return false
	}
}

// IsAcceleratorPCI checks whether a PCI device is a discrete GPU or compute accelerator,
// filtering out onboard BMC VGA controllers and virtualized VM display adapters (QXL/Virtio/VMware/Bochs).
func IsAcceleratorPCI(dev PCIDevice) (isAccel bool, isBMCVGA bool) {
	cls := strings.ToLower(dev.Class)
	vendor := strings.ToLower(dev.VendorID)
	device := strings.ToLower(dev.DeviceID)

	// Onboard server BMC & hypervisor virtual VGA adapters
	if vendor == "0x1a03" || // ASPEED BMC
		vendor == "0x102b" || // Matrox BMC
		vendor == "0x1013" || // Cirrus Logic emulated VGA
		vendor == "0x126f" || // Silicon Motion BMC
		(vendor == "0x19e5" && device == "0x1711") || // Huawei Hi171x BMC
		(vendor == "0x1af4" && (device == "0x1050" || device == "0x1040")) || // Virtio GPU
		(vendor == "0x1b36" && device == "0x0100") || // Red Hat QXL
		(vendor == "0x15ad" && device == "0x0405") || // VMware SVGA II
		(vendor == "0x1234" && device == "0x1111") || // QEMU Bochs VGA
		(vendor == "0x1414" && device == "0x5353") { // Hyper-V Synthetic Video
		return false, true
	}
	// Class 0x03* (Display / VGA / 3D) or Class 0x12* (Processing accelerators e.g. Ascend NPU)
	if strings.HasPrefix(cls, "0x03") || strings.HasPrefix(cls, "0x12") {
		return true, false
	}
	return false, false
}

func collectAMDGPU() ([]protocol.GPUDynamicMetric, []GPUTopoLink) {
	if _, err := exec.LookPath("rocm-smi"); err != nil {
		return nil, nil
	}
	out, err := runCmdWithTimeout(8*time.Second, "rocm-smi", "--showid", "--showbus", "--showtemp", "--showpower", "--showuse", "--showmeminfo", "vram", "--json")
	if err != nil || len(out) == 0 {
		return nil, nil
	}
	metrics := ParseROCmSMIJSON(out)
	return tagVendor(metrics, "amd"), nil
}

// ParseROCmSMIJSON parses `rocm-smi ... --json` per-card dictionary output into GPUDynamicMetric records.
func ParseROCmSMIJSON(raw []byte) []protocol.GPUDynamicMetric {
	start := strings.IndexByte(string(raw), '{')
	if start < 0 {
		return nil
	}
	var root map[string]map[string]any
	if err := json.Unmarshal(raw[start:], &root); err != nil {
		return nil
	}
	var metrics []protocol.GPUDynamicMetric
	for cardKey, fields := range root {
		if !strings.HasPrefix(strings.ToLower(cardKey), "card") {
			continue
		}
		idx, _ := strconv.Atoi(strings.TrimPrefix(strings.ToLower(cardKey), "card"))
		bdf := ""
		name := "AMD Instinct / Radeon"
		var tempC, powerW, utilGPU float64
		var vramUsed, vramTotal uint64
		for k, v := range fields {
			lk := strings.ToLower(k)
			sv := strings.TrimSpace(asString(v))
			switch {
			case strings.Contains(lk, "pci bus"):
				bdf = graph.NormalizeBDF(sv)
			case strings.Contains(lk, "card series") || strings.Contains(lk, "card model"):
				if sv != "" && !strings.EqualFold(sv, "N/A") {
					name = sv
				}
			case strings.Contains(lk, "temperature (sensor edge)") || (tempC == 0 && strings.Contains(lk, "temperature")):
				if val := parseFloatSafe(sv); val > 0 {
					tempC = val
				}
			case strings.Contains(lk, "average graphics package power") || strings.Contains(lk, "current socket graphics package power"):
				if val := parseFloatSafe(sv); val > 0 {
					powerW = val
				}
			case strings.Contains(lk, "gpu use"):
				utilGPU = parseFloatSafe(strings.TrimSuffix(sv, "%"))
			case strings.Contains(lk, "vram total used memory"):
				vramUsed = parseUintSafe(sv) / (1024 * 1024)
			case strings.Contains(lk, "vram total memory"):
				vramTotal = parseUintSafe(sv) / (1024 * 1024)
			}
		}
		var utilMem float64
		if vramTotal > 0 {
			utilMem = float64(vramUsed) * 100 / float64(vramTotal)
		}
		metrics = append(metrics, protocol.GPUDynamicMetric{
			Index:      idx,
			BDF:        bdf,
			Name:       name,
			UtilGPU:    utilGPU,
			UtilMem:    utilMem,
			MemUsedMB:  vramUsed,
			MemTotalMB: vramTotal,
			TempC:      tempC,
			PowerW:     powerW,
		})
	}
	sort.Slice(metrics, func(i, j int) bool { return metrics[i].Index < metrics[j].Index })
	return metrics
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return strconv.FormatFloat(asFloat(v), 'f', -1, 64)
}

func asFloat(v any) float64 {
	if f, ok := v.(float64); ok {
		return f
	}
	return 0
}

func collectDRMGPUFallback(seenBDFs map[string]bool) []protocol.GPUDynamicMetric {
	cards, err := filepath.Glob("/sys/class/drm/card[0-9]*")
	if err != nil || len(cards) == 0 {
		return nil
	}
	sort.Strings(cards)
	var out []protocol.GPUDynamicMetric
	for _, cardPath := range cards {
		base := filepath.Base(cardPath)
		if strings.Contains(base, "-") {
			continue // skip card0-VGA-1 connector symlinks
		}
		devDir, err := filepath.EvalSymlinks(filepath.Join(cardPath, "device"))
		if err != nil {
			continue
		}
		bdf := graph.NormalizeBDF(filepath.Base(devDir))
		if bdf == "" || seenBDFs[bdf] {
			continue
		}
		pciDev := PCIDevice{
			BDF:      bdf,
			Class:    readTrimmed(filepath.Join(devDir, "class")),
			VendorID: readTrimmed(filepath.Join(devDir, "vendor")),
			DeviceID: readTrimmed(filepath.Join(devDir, "device")),
		}
		isAccel, isBMC := IsAcceleratorPCI(pciDev)
		if !isAccel || isBMC {
			continue
		}
		idx, _ := strconv.Atoi(strings.TrimPrefix(base, "card"))
		var memUsedMB, memTotalMB uint64
		if tot, err := strconv.ParseUint(readTrimmed(filepath.Join(devDir, "mem_info_vram_total")), 10, 64); err == nil {
			memTotalMB = tot / (1024 * 1024)
		}
		if used, err := strconv.ParseUint(readTrimmed(filepath.Join(devDir, "mem_info_vram_used")), 10, 64); err == nil {
			memUsedMB = used / (1024 * 1024)
		}
		var tempC float64
		if hwmons, _ := filepath.Glob(filepath.Join(devDir, "hwmon/hwmon*/temp1_input")); len(hwmons) > 0 {
			if milli, err := strconv.Atoi(readTrimmed(hwmons[0])); err == nil && milli > 0 {
				tempC = float64(milli) / 1000.0
			}
		}
		var powerW float64
		if pwrs, _ := filepath.Glob(filepath.Join(devDir, "hwmon/hwmon*/power1_average")); len(pwrs) > 0 {
			if microwatt, err := strconv.ParseFloat(readTrimmed(pwrs[0]), 64); err == nil && microwatt > 0 {
				powerW = microwatt / 1e6
			}
		}
		// Only emit if we actually read at least one hardware telemetry counter (VRAM, temp, or power).
		if memTotalMB == 0 && tempC == 0 && powerW == 0 {
			continue
		}
		seenBDFs[bdf] = true
		out = append(out, protocol.GPUDynamicMetric{
			Index:      idx,
			BDF:        bdf,
			Vendor:     pciVendorShortName(pciDev.VendorID),
			MemUsedMB:  memUsedMB,
			MemTotalMB: memTotalMB,
			TempC:      tempC,
			PowerW:     powerW,
		})
	}
	return out
}

func pciVendorShortName(vendorHex string) string {
	switch strings.ToLower(vendorHex) {
	case "0x10de":
		return "nvidia"
	case "0x1002":
		return "amd"
	case "0x8086":
		return "intel"
	case "0x9999":
		return "metax"
	case "0x19e5":
		return "huawei"
	case "0x1d94":
		return "hygon"
	case "0xcabc":
		return "cambricon"
	default:
		return "drm"
	}
}

func collectGPUKernelAlerts() []string {
	out, err := runCmdWithTimeout(5*time.Second, "dmesg", "-T", "--level=err,crit,alert,emerg")
	if err != nil {
		out, err = runCmdWithTimeout(5*time.Second, "dmesg")
		if err != nil {
			return nil
		}
	}
	var alerts []string
	for _, line := range strings.Split(string(out), "\n") {
		lower := strings.ToLower(line)
		if strings.Contains(line, "NVRM: Xid") ||
			strings.Contains(lower, "amdgpu") && strings.Contains(lower, "error") ||
			strings.Contains(lower, "pcie bus error") {
			alerts = append(alerts, strings.TrimSpace(line))
		}
	}
	if len(alerts) > 10 {
		alerts = alerts[len(alerts)-10:]
	}
	return alerts
}

func tagVendor(ms []protocol.GPUDynamicMetric, vendor string) []protocol.GPUDynamicMetric {
	for i := range ms {
		ms[i].Vendor = vendor
	}
	return ms
}

func tagLinkVendor(ls []GPUTopoLink, vendor string) []GPUTopoLink {
	for i := range ls {
		ls[i].Vendor = vendor
	}
	return ls
}

func cleanNA(v string) string {
	if v == "" || v == "[N/A]" || v == "N/A" {
		return ""
	}
	return v
}

func parseFloatSafe(s string) float64 {
	if s == "" || strings.Contains(s, "N/A") {
		return 0
	}
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func parseUintSafe(s string) uint64 {
	if s == "" || strings.Contains(s, "N/A") {
		return 0
	}
	v, _ := strconv.ParseUint(s, 10, 64)
	return v
}
