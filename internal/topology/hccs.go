package topology

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

var (
	npuTopoCacheMu    sync.Mutex
	npuTopoCacheAt    time.Time
	npuTopoCacheLinks []GPUTopoLink
	npuTopoCacheAff   map[int]string
)

const npuTopoCacheTTL = 5 * time.Minute

func getCachedNPUTopo() ([]GPUTopoLink, map[int]string, bool) {
	npuTopoCacheMu.Lock()
	defer npuTopoCacheMu.Unlock()
	if time.Since(npuTopoCacheAt) < npuTopoCacheTTL && len(npuTopoCacheLinks) > 0 {
		linksCopy := append([]GPUTopoLink(nil), npuTopoCacheLinks...)
		affCopy := make(map[int]string, len(npuTopoCacheAff))
		for k, v := range npuTopoCacheAff {
			affCopy[k] = v
		}
		return linksCopy, affCopy, true
	}
	return nil, nil, false
}

func setCachedNPUTopo(links []GPUTopoLink, aff map[int]string) {
	npuTopoCacheMu.Lock()
	defer npuTopoCacheMu.Unlock()
	npuTopoCacheAt = time.Now()
	npuTopoCacheLinks = append([]GPUTopoLink(nil), links...)
	npuTopoCacheAff = make(map[int]string, len(aff))
	for k, v := range aff {
		npuTopoCacheAff[k] = v
	}
}

// collectAscendNPU gathers Huawei Ascend NPU metrics, inter-card HCCS/PCIe topology via
// `npu-smi info -t topo`, per-card HCCS link health/speed/traffic via `npu-smi info -t hccs`,
// and emits health alerts when any HCCS link is degraded or reporting errors.
func collectAscendNPU() ([]protocol.GPUDynamicMetric, []GPUTopoLink, []string) {
	if _, err := exec.LookPath("npu-smi"); err != nil {
		return nil, nil, nil
	}

	var (
		metrics   []protocol.GPUDynamicMetric
		links     []GPUTopoLink
		alerts    []string
		hccsByIdx = make(map[int]*protocol.HCCSCardStatus)
		wg        sync.WaitGroup
		mu        sync.Mutex
	)

	queryHCCSForIDs := func(ids []int) {
		var hwg sync.WaitGroup
		sem := make(chan struct{}, 4)
		for _, id := range ids {
			mu.Lock()
			_, already := hccsByIdx[id]
			mu.Unlock()
			if already {
				continue
			}
			hwg.Add(1)
			go func(npuID int) {
				defer hwg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				out, hErr := runCmdWithTimeout(4*time.Second, "npu-smi", "info", "-t", "hccs", "-i", strconv.Itoa(npuID), "-c", "0")
				if hErr != nil {
					return
				}
				status := ParseNPUSMIHCCS(string(out))
				if status == nil {
					return
				}
				mu.Lock()
				hccsByIdx[npuID] = status
				mu.Unlock()
			}(id)
		}
		hwg.Wait()
	}

	// 1. Run `npu-smi info` and `npu-smi info -t topo` (cached 5m) concurrently.
	wg.Add(2)
	go func() {
		defer wg.Done()
		if infoOut, err := runCmdWithTimeout(8*time.Second, "npu-smi", "info"); err == nil {
			parsed := tagVendor(ParseNPUSMIInfo(string(infoOut)), "huawei")
			mu.Lock()
			metrics = parsed
			mu.Unlock()
		}
	}()
	go func() {
		defer wg.Done()
		parsedLinks, aff, cached := getCachedNPUTopo()
		if !cached {
			topoOut, tErr := runCmdWithTimeout(8*time.Second, "npu-smi", "info", "-t", "topo")
			if tErr != nil {
				return
			}
			parsedLinks, aff = ParseNPUTopoMatrix(string(topoOut))
			if len(parsedLinks) > 0 {
				setCachedNPUTopo(parsedLinks, aff)
			}
		}
		mu.Lock()
		links = tagLinkVendor(parsedLinks, "huawei")
		mu.Unlock()

		idSet := make(map[int]struct{})
		for _, lk := range parsedLinks {
			idSet[lk.FromIndex] = struct{}{}
			idSet[lk.ToIndex] = struct{}{}
		}
		for id := range aff {
			idSet[id] = struct{}{}
		}
		if len(idSet) > 0 {
			ids := make([]int, 0, len(idSet))
			for id := range idSet {
				ids = append(ids, id)
			}
			queryHCCSForIDs(ids)
		}
	}()
	wg.Wait()

	if len(metrics) == 0 {
		return nil, nil, nil
	}

	// Cover any NPU IDs present in `npu-smi info` that weren't probed via `-t topo`.
	var missingIDs []int
	for _, m := range metrics {
		if _, ok := hccsByIdx[m.Index]; !ok {
			missingIDs = append(missingIDs, m.Index)
		}
	}
	if len(missingIDs) > 0 && len(links) > 0 {
		queryHCCSForIDs(missingIDs)
	}

	// 3. Attach HCCS card status to metrics and check for degraded links / errors.
	var commonSpeedGbps, commonLaneMode int
	for i := range metrics {
		st := hccsByIdx[metrics[i].Index]
		if st == nil {
			continue
		}
		metrics[i].HCCS = st
		if commonSpeedGbps == 0 && st.SpeedPerLink > 0 {
			commonSpeedGbps = st.SpeedPerLink
		}
		if commonLaneMode == 0 && st.LaneMode > 0 {
			commonLaneMode = st.LaneMode
		}

		if st.HealthStatus != "" && !strings.EqualFold(st.HealthStatus, "OK") {
			alerts = append(alerts, fmt.Sprintf("NPU#%d (%s) HCCS 健康状态异常: %s", metrics[i].Index, metrics[i].Name, st.HealthStatus))
		}
		if st.TotalErrors > 0 {
			alerts = append(alerts, fmt.Sprintf("NPU#%d (%s) HCCS 链路累计错误 %d 次 (first error lane: %s)", metrics[i].Index, metrics[i].Name, st.TotalErrors, st.FirstErrorLane))
		}
		for _, lk := range st.Links {
			if lk.LaneMode > 0 && lk.ActiveLanes > 0 && lk.ActiveLanes < lk.LaneMode {
				alerts = append(alerts, fmt.Sprintf("NPU#%d HCCS Port#%d 通道降级 (%d/%d lanes, mask=%s)", metrics[i].Index, lk.PortIndex, lk.ActiveLanes, lk.LaneMode, lk.LinkLaneMask))
			}
		}
	}

	// 4. Enrich HCCS peer links with observed link speed & lane mode.
	for i := range links {
		if strings.HasPrefix(strings.ToUpper(links[i].LinkType), "HCCS") {
			speed := commonSpeedGbps
			lanes := commonLaneMode
			if st := hccsByIdx[links[i].FromIndex]; st != nil {
				if st.SpeedPerLink > 0 {
					speed = st.SpeedPerLink
				}
				if st.LaneMode > 0 {
					lanes = st.LaneMode
				}
			}
			links[i].SpeedGbps = speed
			links[i].LaneMode = lanes
		}
	}

	return metrics, links, alerts
}

// ParseNPUTopoMatrix parses Huawei `npu-smi info -t topo` into undirected peer GPU/NPU links
// (HCCS, PIX, PXB) plus an optional map of NPU index -> CPU affinity range.
func ParseNPUTopoMatrix(output string) ([]GPUTopoLink, map[int]string) {
	lines := strings.Split(output, "\n")
	var npuCols []int
	var links []GPUTopoLink
	cpuAffinity := make(map[int]string)

	for _, rawLine := range lines {
		line := strings.TrimSpace(ansiEscapePattern.ReplaceAllString(rawLine, ""))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "Legend") {
			break
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}

		// Header row: NPU0 NPU1 ... NPU7 CPU Affinity
		if len(npuCols) == 0 && strings.HasPrefix(fields[0], "NPU") {
			for _, f := range fields {
				if strings.HasPrefix(f, "NPU") && len(f) > 3 {
					if idx, err := strconv.Atoi(strings.TrimPrefix(f, "NPU")); err == nil {
						npuCols = append(npuCols, idx)
					}
				}
			}
			continue
		}

		if len(npuCols) == 0 || !strings.HasPrefix(fields[0], "NPU") {
			continue
		}
		rowIdx, err := strconv.Atoi(strings.TrimPrefix(fields[0], "NPU"))
		if err != nil {
			continue
		}
		for colPos, colIdx := range npuCols {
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
					LinkType:  strings.ToUpper(linkType),
				})
			}
		}
		if len(fields) > len(npuCols)+1 {
			aff := strings.TrimSpace(fields[len(npuCols)+1])
			if aff != "" && aff != "NA" {
				cpuAffinity[rowIdx] = aff
			}
		}
	}
	return links, cpuAffinity
}

// ParseNPUSMIHCCS parses the output of `npu-smi info -t hccs -i <id> -c <chip>` into HCCSCardStatus.
// Returns nil when the output does not contain recognizable HCCS link telemetry.
func ParseNPUSMIHCCS(output string) *protocol.HCCSCardStatus {
	var (
		healthStatus   string
		firstErrorLane string
		laneModes      []string
		laneMasks      []string
		linkSpeeds     []string
		txPackets      []string
		txBytes        []string
		rxPackets      []string
		rxBytes        []string
		retryCounts    []string
		errorCounts    []string
	)

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(ansiEscapePattern.ReplaceAllString(rawLine, ""))
		if line == "" {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:colon]))
		val := strings.TrimSpace(line[colon+1:])

		switch key {
		case "hccs health status":
			healthStatus = val
		case "hccs first error lane":
			firstErrorLane = val
		case "hccs lane mode":
			laneModes = parseHCCSBracketList(val)
		case "hccs link lane list":
			laneMasks = parseHCCSBracketList(val)
		case "hccs link speed":
			linkSpeeds = parseHCCSBracketList(val)
		case "hccs tx packets":
			txPackets = parseHCCSBracketList(val)
		case "hccs tx bytes":
			txBytes = parseHCCSBracketList(val)
		case "hccs rx packets":
			rxPackets = parseHCCSBracketList(val)
		case "hccs rx bytes":
			rxBytes = parseHCCSBracketList(val)
		case "hccs retry count":
			retryCounts = parseHCCSBracketList(val)
		case "hccs error count":
			errorCounts = parseHCCSBracketList(val)
		}
	}

	portCount := maxIntSliceLen(laneModes, laneMasks, linkSpeeds, txBytes, rxBytes)
	if portCount == 0 && healthStatus == "" {
		return nil
	}

	st := &protocol.HCCSCardStatus{
		HealthStatus:   healthStatus,
		TotalLinks:     portCount,
		FirstErrorLane: firstErrorLane,
		Links:          make([]protocol.HCCSLinkMetric, 0, portCount),
	}

	for i := 0; i < portCount; i++ {
		lm := protocol.HCCSLinkMetric{
			PortIndex: i + 1,
		}
		if i < len(laneModes) {
			lm.LaneMode = int(parseUintSafe(laneModes[i]))
			if st.LaneMode == 0 && lm.LaneMode > 0 {
				st.LaneMode = lm.LaneMode
			}
		}
		if i < len(laneMasks) {
			lm.LinkLaneMask = laneMasks[i]
			lm.ActiveLanes = countActiveMaskBits(laneMasks[i])
		}
		if i < len(linkSpeeds) {
			lm.SpeedGbps = int(parseUintSafe(linkSpeeds[i]))
			if st.SpeedPerLink == 0 && lm.SpeedGbps > 0 {
				st.SpeedPerLink = lm.SpeedGbps
			}
		}
		if i < len(txPackets) {
			lm.TxPackets = parseUintSafe(txPackets[i])
		}
		if i < len(txBytes) {
			lm.TxBytes = parseUintSafe(txBytes[i])
		}
		if i < len(rxPackets) {
			lm.RxPackets = parseUintSafe(rxPackets[i])
		}
		if i < len(rxBytes) {
			lm.RxBytes = parseUintSafe(rxBytes[i])
		}
		if i < len(retryCounts) {
			lm.RetryCount = parseUintSafe(retryCounts[i])
		}
		if i < len(errorCounts) {
			lm.ErrorCount = parseUintSafe(errorCounts[i])
		}

		if lm.ActiveLanes > 0 || lm.SpeedGbps > 0 {
			st.ActiveLinks++
			st.TotalSpeedGbps += lm.SpeedGbps
		}
		st.TotalTxBytes += lm.TxBytes
		st.TotalRxBytes += lm.RxBytes
		st.TotalRetries += lm.RetryCount
		st.TotalErrors += lm.ErrorCount
		st.Links = append(st.Links, lm)
	}

	return st
}

func parseHCCSBracketList(val string) []string {
	s := strings.TrimSpace(val)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	return strings.Fields(s)
}

func countActiveMaskBits(mask string) int {
	n := 0
	for i := 0; i < len(mask); i++ {
		if mask[i] == '1' {
			n++
		}
	}
	return n
}

func maxIntSliceLen(lists ...[]string) int {
	m := 0
	for _, l := range lists {
		if len(l) > m {
			m = len(l)
		}
	}
	return m
}
