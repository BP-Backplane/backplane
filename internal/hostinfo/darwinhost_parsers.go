package hostinfo

import (
	"math"
	"sort"
	"strconv"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// ParseDarwinCPUModel extracts the human-readable CPU brand from sysctl output,
// preferring machdep.cpu.brand_string (Intel & Apple Silicon) and falling back to hw.model.
func ParseDarwinCPUModel(content string) string {
	var fallback string
	for _, line := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if val == "" {
			continue
		}
		switch key {
		case "machdep.cpu.brand_string":
			return val
		case "hw.model":
			if fallback == "" {
				fallback = val
			}
		}
	}
	return fallback
}

// ParseDarwinLoadAvg parses `sysctl -n vm.loadavg` output (e.g. "{ 2.15 2.08 1.97 }").
func ParseDarwinLoadAvg(content string) (l1, l5, l15 float64) {
	cleaned := strings.NewReplacer("{", " ", "}", " ").Replace(content)
	return ParseLoadAvg(cleaned)
}

// DarwinVMStat captures parsed page counts from macOS `vm_stat`.
type DarwinVMStat struct {
	PageSize           uint64
	Free               uint64
	Active             uint64
	Inactive           uint64
	Speculative        uint64
	Wired              uint64
	Purgeable          uint64
	CompressorOccupied uint64
	Swapins            uint64
	Swapouts           uint64
}

// UsedBytes returns macOS active+wired+compressed memory consumption in bytes,
// avoiding counting macOS file cache / inactive pages as used RAM.
func (s DarwinVMStat) UsedBytes(totalBytes uint64) uint64 {
	if s.PageSize == 0 {
		return 0
	}
	usedPages := s.Active + s.Wired + s.CompressorOccupied
	if usedPages == 0 && totalBytes > 0 {
		availBytes := (s.Free + s.Inactive + s.Speculative) * s.PageSize
		if availBytes >= totalBytes {
			return 0
		}
		return totalBytes - availBytes
	}
	usedBytes := usedPages * s.PageSize
	if totalBytes > 0 && usedBytes > totalBytes {
		return totalBytes
	}
	return usedBytes
}

// ParseDarwinVMStat parses macOS `vm_stat` output.
func ParseDarwinVMStat(content string, fallbackPageSize uint64) (DarwinVMStat, bool) {
	var out DarwinVMStat
	out.PageSize = fallbackPageSize
	var seen int
	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "Mach Virtual Memory Statistics:") {
			if idx := strings.Index(line, "page size of "); idx >= 0 {
				rest := line[idx+len("page size of "):]
				fields := strings.Fields(rest)
				if len(fields) > 0 {
					if ps, err := strconv.ParseUint(fields[0], 10, 64); err == nil && ps > 0 {
						out.PageSize = ps
					}
				}
			}
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		valStr := strings.TrimRight(strings.TrimSpace(v), ".")
		val, err := strconv.ParseUint(valStr, 10, 64)
		if err != nil {
			continue
		}
		switch strings.Trim(strings.TrimSpace(k), `"`) {
		case "Pages free":
			out.Free = val
			seen++
		case "Pages active":
			out.Active = val
			seen++
		case "Pages inactive":
			out.Inactive = val
			seen++
		case "Pages speculative":
			out.Speculative = val
		case "Pages wired down":
			out.Wired = val
			seen++
		case "Pages purgeable":
			out.Purgeable = val
		case "Pages occupied by compressor":
			out.CompressorOccupied = val
		case "Swapins":
			out.Swapins = val
		case "Swapouts":
			out.Swapouts = val
		}
	}
	return out, out.PageSize > 0 && seen >= 2
}

// ParseDarwinTopCPU extracts aggregate busy CPU% from the last `CPU usage:` line
// emitted by `LC_ALL=C top -l 2 -n 0 -s 1`.
func ParseDarwinTopCPU(content string) (float64, bool) {
	_, _, _, busyPct, ok := ParseDarwinTopCPUBreakdown(content)
	return busyPct, ok
}

// ParseDarwinTopCPUBreakdown extracts user/sys/idle/busy CPU percentages from the last
// `CPU usage:` line emitted by `LC_ALL=C top -l 2 -n 0 -s 1`.
func ParseDarwinTopCPUBreakdown(content string) (userPct, sysPct, idlePct, busyPct float64, ok bool) {
	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "CPU usage:") {
			continue
		}
		rest := strings.TrimPrefix(line, "CPU usage:")
		var u, s, idle float64
		var hasUser, hasSys, hasIdle bool
		for _, part := range strings.Split(rest, ",") {
			fields := strings.Fields(strings.TrimSpace(part))
			if len(fields) < 2 {
				continue
			}
			pctVal, err := strconv.ParseFloat(strings.TrimSuffix(fields[0], "%"), 64)
			if err != nil {
				continue
			}
			switch fields[1] {
			case "user":
				u = pctVal
				hasUser = true
			case "sys":
				s = pctVal
				hasSys = true
			case "idle":
				idle = pctVal
				hasIdle = true
			}
		}
		if hasIdle {
			userPct = math.Round(u*10) / 10
			sysPct = math.Round(s*10) / 10
			idlePct = math.Round(idle*10) / 10
			busyPct = math.Round(math.Max(0, math.Min(100, 100.0-idle))*10) / 10
			ok = true
		} else if hasUser && hasSys {
			userPct = math.Round(u*10) / 10
			sysPct = math.Round(s*10) / 10
			busyPct = math.Round(math.Max(0, math.Min(100, u+s))*10) / 10
			idlePct = math.Round(math.Max(0, 100.0-busyPct)*10) / 10
			ok = true
		}
	}
	return userPct, sysPct, idlePct, busyPct, ok
}

// IsCountedDarwinNetInterface filters loopback, Apple P2P/internal, bridge, and VPN tunnel interfaces.
func IsCountedDarwinNetInterface(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" || lower == "lo" || strings.HasPrefix(lower, "lo") {
		return false
	}
	if isIgnoredInterface(lower) || isTunnelInterface(lower) {
		return false
	}
	for _, prefix := range []string{"gif", "stf", "awdl", "llw", "anpi", "ap", "xhc", "vhc", "bridge", "vmenet", "feth"} {
		if strings.HasPrefix(lower, prefix) {
			return false
		}
	}
	return true
}

// ParseDarwinNetstatIB extracts per-interface [rxBytes, txBytes] from `<Link#N>` rows of `netstat -ibn`.
func ParseDarwinNetstatIB(content string) map[string][2]uint64 {
	out := make(map[string][2]uint64)
	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		fields := strings.Fields(strings.TrimSpace(rawLine))
		if len(fields) < 10 || !strings.HasPrefix(fields[2], "<Link#") {
			continue
		}
		iface := fields[0]
		if _, exists := out[iface]; exists {
			continue
		}
		// Columns from the right on `<Link#N>` rows are invariant whether an Address field is present:
		// [Ipkts, Ierrs, Ibytes, Opkts, Oerrs, Obytes, Coll] occupy the last 7 columns.
		n := len(fields)
		ibytes, err1 := strconv.ParseUint(fields[n-5], 10, 64)
		obytes, err2 := strconv.ParseUint(fields[n-2], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		out[iface] = [2]uint64{ibytes, obytes}
	}
	return out
}

func darwinDiskBase(dev string) string {
	trimmed := strings.TrimPrefix(dev, "/dev/")
	if !strings.HasPrefix(trimmed, "disk") {
		return dev
	}
	rest := trimmed[len("disk"):]
	idx := strings.IndexByte(rest, 's')
	if idx <= 0 {
		return trimmed
	}
	return "disk" + rest[:idx]
}

func isIgnoredDarwinMountPoint(mp string) bool {
	if mp == "/System/Volumes/Data" || mp == "/" {
		return false
	}
	for _, prefix := range []string{
		"/System/Volumes/",
		"/Volumes/.timemachine",
		"/Library/Developer/CoreSimulator/",
		"/private/var/vm",
		"/private/var/folders/",
	} {
		if strings.HasPrefix(mp, prefix) {
			return true
		}
	}
	return false
}

// ParseDarwinMountFSTypes extracts mountpoint -> filesystem type from macOS `mount` output.
func ParseDarwinMountFSTypes(content string) map[string]string {
	out := make(map[string]string)
	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		idxOn := strings.Index(rawLine, " on ")
		if idxOn < 0 {
			continue
		}
		rest := rawLine[idxOn+len(" on "):]
		idxParen := strings.LastIndex(rest, " (")
		if idxParen <= 0 {
			continue
		}
		mp := strings.TrimSpace(rest[:idxParen])
		meta := strings.TrimSuffix(strings.TrimSpace(rest[idxParen+2:]), ")")
		fsType, _, _ := strings.Cut(meta, ",")
		fsType = strings.TrimSpace(fsType)
		if mp != "" && fsType != "" {
			out[mp] = fsType
		}
	}
	return out
}

// ParseDarwinDfStorage parses `df -kPl` output on macOS and deduplicates APFS sibling volumes
// sharing the same physical container so root/Data capacity is never double-counted.
func ParseDarwinDfStorage(content string, fsTypes map[string]string) (totalBytes, usedBytes uint64, partitions []protocol.StoragePartition) {
	type dfRow struct {
		dev    string
		mp     string
		total  uint64
		used   uint64
		avail  uint64
		isBoot bool
	}

	var rows []dfRow
	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "/dev/") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		dev := fields[0]
		totalKB, err1 := strconv.ParseUint(fields[1], 10, 64)
		usedKB, err2 := strconv.ParseUint(fields[2], 10, 64)
		availKB, err3 := strconv.ParseUint(fields[3], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil || totalKB == 0 {
			continue
		}
		capIdx := strings.Index(line, fields[4])
		if capIdx < 0 {
			continue
		}
		mp := strings.TrimSpace(line[capIdx+len(fields[4]):])
		if mp == "" || isIgnoredDarwinMountPoint(mp) {
			continue
		}
		rows = append(rows, dfRow{
			dev:    dev,
			mp:     mp,
			total:  totalKB * 1024,
			used:   usedKB * 1024,
			avail:  availKB * 1024,
			isBoot: mp == "/" || mp == "/System/Volumes/Data",
		})
	}

	type group struct {
		part protocol.StoragePartition
		rank int
	}
	grouped := make(map[string]group)
	order := make([]string, 0, len(rows))

	for _, r := range rows {
		key := darwinDiskBase(r.dev) + ":" + strconv.FormatUint(r.total, 10)
		if _, seen := grouped[key]; !seen {
			order = append(order, key)
		}
		usedVal := r.used
		if r.total > r.avail {
			// In APFS containers, container used space = total - available across sibling volumes.
			if containerUsed := r.total - r.avail; containerUsed > usedVal {
				usedVal = containerUsed
			}
		}
		if usedVal > r.total {
			usedVal = r.total
		}
		rank := 1
		if r.mp == "/" {
			rank = 3
		} else if r.mp == "/System/Volumes/Data" {
			rank = 2
		}

		cur, exists := grouped[key]
		if !exists {
			fsType := fsTypes[r.mp]
			if fsType == "" && r.isBoot {
				fsType = fsTypes["/System/Volumes/Data"]
			}
			grouped[key] = group{
				part: protocol.StoragePartition{
					Device:     r.dev,
					MountPoint: r.mp,
					FSType:     fsType,
					TotalBytes: r.total,
					UsedBytes:  usedVal,
				},
				rank: rank,
			}
			continue
		}
		if cur.part.FSType == "" {
			if fsType := fsTypes[r.mp]; fsType != "" {
				cur.part.FSType = fsType
			}
		}
		if usedVal > cur.part.UsedBytes {
			cur.part.UsedBytes = usedVal
		}
		if rank > cur.rank {
			cur.rank = rank
			cur.part.MountPoint = r.mp
			cur.part.Device = r.dev
		}
		grouped[key] = cur
	}

	for _, key := range order {
		p := grouped[key].part
		totalBytes += p.TotalBytes
		usedBytes += p.UsedBytes
		if p.TotalBytes >= 64*1024*1024 {
			partitions = append(partitions, p)
		}
	}
	sort.Slice(partitions, func(i, j int) bool {
		if partitions[i].TotalBytes != partitions[j].TotalBytes {
			return partitions[i].TotalBytes > partitions[j].TotalBytes
		}
		return partitions[i].MountPoint < partitions[j].MountPoint
	})
	return totalBytes, usedBytes, partitions
}
