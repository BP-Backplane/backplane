package topology

import (
	"encoding/json"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/BP-Backplane/backplane/pkg/graph"
	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// collectMetaX gathers MetaX GPU (e.g. C500) metrics and inter-card topology via mx-smi.
//
// Three invocations are combined:
//   - `mx-smi`          summary table: name, power usage/cap, temperature, memory, utilization
//   - `mx-smi -j`       JSON: VBIOS, hotspot temperature, RAS (ECC) error counters
//   - `mx-smi topo -m`  device link-type matrix (same layout as nvidia-smi topo -m)
func collectMetaX() ([]protocol.GPUDynamicMetric, []GPUTopoLink) {
	if _, err := exec.LookPath("mx-smi"); err != nil {
		return nil, nil
	}

	out, err := runCmdWithTimeout(8*time.Second, "mx-smi")
	if err != nil {
		return nil, nil
	}
	metrics := ParseMXSMITable(string(out))
	if len(metrics) == 0 {
		return nil, nil
	}

	if jsonOut, err := runCmdWithTimeout(8*time.Second, "mx-smi", "-j"); err == nil {
		MergeMXSMIJSON(metrics, string(jsonOut))
	}

	var links []GPUTopoLink
	if topoOut, err := runCmdWithTimeout(8*time.Second, "mx-smi", "topo", "-m"); err == nil {
		links = tagLinkVendor(ParseNvidiaTopoMatrix(string(topoOut)), "metax")
	}
	pcieOut, _ := runCmdWithTimeout(8*time.Second, "mx-smi", "--show-pcie")
	bwOut, _ := runCmdWithTimeout(8*time.Second, "mx-smi", "--show-pcie-bandwidth")
	MergeMXSMIPCIe(metrics, string(pcieOut), string(bwOut), links)
	return tagVendor(metrics, "metax"), links
}

// ParseMXSMITable parses the two-row-per-card summary table printed by `mx-smi`.
//
//	| 0     MetaX C500 | 0           Off | 0000:34:00.0        | 0%          Disabled |
//	| 39W / 350W       | 48C          P0 | 861/65536 MiB       | Available            |
func ParseMXSMITable(output string) []protocol.GPUDynamicMetric {
	var out []protocol.GPUDynamicMetric
	var pending *protocol.GPUDynamicMetric

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(ansiEscapePattern.ReplaceAllString(rawLine, ""))
		if !strings.HasPrefix(line, "|") || !strings.HasSuffix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) != 4 {
			pending = nil
			continue
		}
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}

		// Card row 1 is identified by a PCI bus id in the third column.
		if bdf := graph.NormalizeBDF(cells[2]); bdfPattern.MatchString(bdf) {
			c0 := strings.Fields(cells[0])
			if len(c0) == 0 {
				continue
			}
			idx, err := strconv.Atoi(c0[0])
			if err != nil {
				continue
			}
			name := strings.TrimSpace(strings.TrimPrefix(cells[0], c0[0]))
			if name == "" {
				name = "MetaX GPU"
			}
			m := protocol.GPUDynamicMetric{Index: idx, BDF: bdf, Name: name}
			if c3 := strings.Fields(cells[3]); len(c3) > 0 {
				m.UtilGPU = parseFloatSafe(strings.TrimSuffix(c3[0], "%"))
			}
			pending = &m
			continue
		}

		if pending == nil {
			continue
		}

		// Card row 2: power usage/cap, temperature, memory used/total.
		if pw := parseSlashPairsFloat(cells[0]); len(pw) > 0 {
			pending.PowerW = pw[0][0]
			pending.PowerLimitW = pw[0][1]
		}
		if c1 := strings.Fields(cells[1]); len(c1) > 0 {
			pending.TempC = parseFloatSafe(strings.TrimSuffix(c1[0], "C"))
		}
		if mem := parseSlashPairs(strings.TrimSuffix(cells[2], "MiB")); len(mem) > 0 {
			pending.MemUsedMB = mem[0][0]
			pending.MemTotalMB = mem[0][1]
			if pending.MemTotalMB > 0 {
				pending.UtilMem = float64(pending.MemUsedMB) * 100 / float64(pending.MemTotalMB)
			}
		}
		out = append(out, *pending)
		pending = nil
	}
	return out
}

// MergeMXSMIJSON enriches metrics (matched by BDF) with VBIOS, hotspot temperature,
// and RAS error counters from `mx-smi -j`. The leading "mx-smi version" banner is skipped.
func MergeMXSMIJSON(metrics []protocol.GPUDynamicMetric, output string) {
	start := strings.IndexByte(output, '{')
	if start < 0 {
		return
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(output[start:]), &root); err != nil {
		return
	}

	type mxDevice struct {
		VBIOS    string `json:"vbios_version"`
		Hotspot  string `json:"hotspot"`
		RASCount struct {
			Uncorrected map[string]any `json:"uncorrected_error"`
			Corrected   map[string]any `json:"corrected_error"`
		} `json:"ras_count"`
	}

	byBDF := make(map[string]*protocol.GPUDynamicMetric, len(metrics))
	for i := range metrics {
		byBDF[metrics[i].BDF] = &metrics[i]
	}

	for key, raw := range root {
		bdf := graph.NormalizeBDF(key)
		m, ok := byBDF[bdf]
		if !ok {
			continue
		}
		var dev mxDevice
		if err := json.Unmarshal(raw, &dev); err != nil {
			continue
		}
		if dev.VBIOS != "" {
			m.VBIOS = dev.VBIOS
		}
		if hs := parseFloatSafe(dev.Hotspot); hs > m.TempC {
			m.TempC = hs
		}
		m.ECCCorrected = sumRASCounters(dev.RASCount.Corrected)
		m.ECCUncorrected = sumRASCounters(dev.RASCount.Uncorrected)
	}
}

// sumRASCounters totals per-block RAS counters; values may be numbers, numeric strings, or nested maps.
func sumRASCounters(m map[string]any) uint64 {
	var total uint64
	for _, v := range m {
		switch val := v.(type) {
		case float64:
			if val > 0 {
				total += uint64(val)
			}
		case string:
			total += parseUintSafe(strings.TrimSpace(val))
		case map[string]any:
			total += sumRASCounters(val)
		}
	}
	return total
}

func parseSlashPairsFloat(cell string) [][2]float64 {
	cleaned := strings.NewReplacer("W", " ", "/", " / ").Replace(cell)
	tokens := strings.Fields(cleaned)
	var pairs [][2]float64
	for i := 1; i+1 < len(tokens); i++ {
		if tokens[i] == "/" {
			pairs = append(pairs, [2]float64{parseFloatSafe(tokens[i-1]), parseFloatSafe(tokens[i+1])})
		}
	}
	return pairs
}

func pcieGenFromGTS(gts float64) int {
	switch {
	case gts >= 60:
		return 6
	case gts >= 30:
		return 5
	case gts >= 15:
		return 4
	case gts >= 7.5:
		return 3
	case gts >= 4.5:
		return 2
	case gts > 0:
		return 1
	default:
		return 0
	}
}

// MergeMXSMIPCIe parses `mx-smi --show-pcie` and `mx-smi --show-pcie-bandwidth` and populates
// GPUInterconnectStatus (MetaXLink if MX* links exist, otherwise PCIe Gen/Width + live TX/RX).
func MergeMXSMIPCIe(metrics []protocol.GPUDynamicMetric, pcieOut, bwOut string, links []GPUTopoLink) {
	byIdx := make(map[int]*protocol.GPUDynamicMetric, len(metrics))
	for i := range metrics {
		byIdx[metrics[i].Index] = &metrics[i]
	}

	mxLinkCount := make(map[int]int)
	for _, lk := range links {
		if strings.HasPrefix(strings.ToUpper(lk.LinkType), "MX") {
			mxLinkCount[lk.FromIndex]++
			mxLinkCount[lk.ToIndex]++
		}
	}

	type mxPCIe struct {
		curGTS   float64
		maxGTS   float64
		curWidth int
		maxWidth int
		rxMBs    float64
		txMBs    float64
	}
	parsed := make(map[int]*mxPCIe)
	getP := func(idx int) *mxPCIe {
		if p, ok := parsed[idx]; ok {
			return p
		}
		p := &mxPCIe{}
		parsed[idx] = p
		return p
	}

	parseGPUHeader := func(line string) (int, bool) {
		if !strings.HasPrefix(line, "GPU#") {
			return 0, false
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			return 0, false
		}
		idx, err := strconv.Atoi(strings.TrimPrefix(fields[0], "GPU#"))
		if err != nil {
			return 0, false
		}
		return idx, true
	}

	curIdx := -1
	for _, rawLine := range strings.Split(pcieOut, "\n") {
		line := strings.TrimSpace(ansiEscapePattern.ReplaceAllString(rawLine, ""))
		if idx, ok := parseGPUHeader(line); ok {
			curIdx = idx
			continue
		}
		if curIdx < 0 {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		val := strings.TrimSpace(line[colon+1:])
		p := getP(curIdx)
		switch key {
		case "Current Speed":
			if f := strings.Fields(val); len(f) > 0 {
				p.curGTS = parseFloatSafe(f[0])
			}
		case "Max Speed":
			if f := strings.Fields(val); len(f) > 0 {
				p.maxGTS = parseFloatSafe(f[0])
			}
		case "Current Width":
			p.curWidth = int(parseUintSafe(strings.TrimPrefix(strings.ToLower(val), "x")))
		case "Max Width":
			p.maxWidth = int(parseUintSafe(strings.TrimPrefix(strings.ToLower(val), "x")))
		}
	}

	curIdx = -1
	for _, rawLine := range strings.Split(bwOut, "\n") {
		line := strings.TrimSpace(ansiEscapePattern.ReplaceAllString(rawLine, ""))
		if idx, ok := parseGPUHeader(line); ok {
			curIdx = idx
			continue
		}
		if curIdx < 0 {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		val := strings.TrimSpace(line[colon+1:])
		p := getP(curIdx)
		if f := strings.Fields(val); len(f) > 0 {
			switch key {
			case "RX":
				p.rxMBs = parseFloatSafe(f[0])
			case "TX":
				p.txMBs = parseFloatSafe(f[0])
			}
		}
	}

	for idx, m := range byIdx {
		p := parsed[idx]
		curGen := 0
		curW := 0
		maxW := 0
		if p != nil {
			curGen = pcieGenFromGTS(p.curGTS)
			curW = p.curWidth
			maxW = maxInt(p.maxWidth, p.curWidth)
		}
		if curGen == 0 && mxLinkCount[idx] == 0 {
			continue
		}
		proto := "PCIe"
		if mxLinkCount[idx] > 0 {
			proto = "MetaXLink"
		}
		uniGBs := pcieEffectiveGBsPerLane(curGen) * float64(curW)
		health := "OK"
		if p != nil && ((p.maxGTS > 0 && p.curGTS < p.maxGTS) || (p.maxWidth > 0 && p.curWidth < p.maxWidth)) {
			health = "Degraded"
		}
		if m.ECCUncorrected > 0 {
			health = "Degraded"
		}
		detail := ""
		if curGen > 0 && curW > 0 {
			detail = fmt.Sprintf("Gen%d x%d", curGen, curW)
		}
		var txMBs, rxMBs float64
		if p != nil {
			txMBs = p.txMBs
			rxMBs = p.rxMBs
		}
		m.Interconnect = &protocol.GPUInterconnectStatus{
			Protocol:         proto,
			HealthStatus:     health,
			ActiveLinks:      curW,
			TotalLinks:       maxW,
			LinkDetail:       detail,
			SpeedGbps:        int(math.Round(uniGBs * 8)),
			BandwidthUniGBs:  math.Round(uniGBs*10) / 10,
			BandwidthBidiGBs: math.Round(uniGBs*20) / 10,
			LiveTxMBs:        txMBs,
			LiveRxMBs:        rxMBs,
			TotalRetries:     m.ECCCorrected,
			TotalErrors:      m.ECCUncorrected,
		}
	}
}
