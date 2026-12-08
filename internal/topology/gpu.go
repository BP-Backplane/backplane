package topology

import (
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

var ansiEscapePattern = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)

// GPUTopoLink represents a peer-to-peer interconnect discovered from nvidia-smi topo -m.
type GPUTopoLink struct {
	Vendor    string `json:"vendor,omitempty"`
	FromIndex int    `json:"from_index"`
	ToIndex   int    `json:"to_index"`
	LinkType  string `json:"link_type"` // e.g. "NV1", "NV2", "PIX", "PXB", "PHB"
}

// CollectGPUInfo gathers NVIDIA GPU, Huawei Ascend NPU, and MetaX GPU metrics/topology when vendor CLI
// tools are present, plus kernel Xid/GPU error lines from dmesg.
func CollectGPUInfo() (metrics []protocol.GPUDynamicMetric, links []GPUTopoLink, alerts []string) {
	if _, err := exec.LookPath("nvidia-smi"); err == nil {
		out, err := runCmdWithTimeout(
			8*time.Second,
			"nvidia-smi",
			"--query-gpu=index,pci.bus_id,name,vbios_version,utilization.gpu,utilization.memory,memory.used,memory.total,temperature.gpu,power.draw,power.limit,ecc.errors.corrected.aggregate.total,ecc.errors.uncorrected.aggregate.total",
			"--format=csv,noheader,nounits",
		)
		if err == nil {
			metrics = append(metrics, tagVendor(ParseNvidiaSMIQuery(string(out)), "nvidia")...)
		}

		topoOut, err := runCmdWithTimeout(8*time.Second, "nvidia-smi", "topo", "-m")
		if err == nil {
			links = append(links, tagLinkVendor(ParseNvidiaTopoMatrix(string(topoOut)), "nvidia")...)
		}
	}

	if _, err := exec.LookPath("npu-smi"); err == nil {
		if out, err := runCmdWithTimeout(8*time.Second, "npu-smi", "info"); err == nil {
			metrics = append(metrics, tagVendor(ParseNPUSMIInfo(string(out)), "huawei")...)
		}
	}

	if mxMetrics, mxLinks := collectMetaX(); len(mxMetrics) > 0 {
		metrics = append(metrics, mxMetrics...)
		links = append(links, mxLinks...)
	}

	alerts = collectGPUKernelAlerts()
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
		out = append(out, protocol.GPUDynamicMetric{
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
		})
	}
	return out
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
	if strings.HasPrefix(linkType, "NV") {
		return true
	}
	switch linkType {
	case "PIX", "PXB":
		return true
	default:
		return false
	}
}

// IsAcceleratorPCI checks whether a PCI device is a discrete GPU or compute accelerator,
// filtering out onboard BMC VGA controllers (ASPEED 0x1a03, Matrox 0x102b, Huawei Hi171x 0x19e5:0x1711).
func IsAcceleratorPCI(dev PCIDevice) (isAccel bool, isBMCVGA bool) {
	cls := strings.ToLower(dev.Class)
	vendor := strings.ToLower(dev.VendorID)
	device := strings.ToLower(dev.DeviceID)

	// Onboard server BMC VGA adapters
	if vendor == "0x1a03" || vendor == "0x102b" || (vendor == "0x19e5" && device == "0x1711") {
		return false, true
	}
	// Class 0x03* (Display / VGA / 3D) or Class 0x12* (Processing accelerators e.g. Ascend NPU)
	if strings.HasPrefix(cls, "0x03") || strings.HasPrefix(cls, "0x12") {
		return true, false
	}
	return false, false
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
