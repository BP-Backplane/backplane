package topology

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

var (
	mdProgressPattern = regexp.MustCompile(`(recovery|resync|reshape|check)\s*=\s*([0-9.]+)%`)
	parenSizePattern  = regexp.MustCompile(`\(([^)]+)\)`)
)

// CollectRAIDArrays discovers Linux mdadm software RAID, ZFS pools, and MegaRAID/StorCLI arrays.
func CollectRAIDArrays() []protocol.RAIDArray {
	var arrays []protocol.RAIDArray

	if mdRaw, err := os.ReadFile("/proc/mdstat"); err == nil {
		mdSummaries := ParseMdstat(string(mdRaw))
		for _, base := range mdSummaries {
			arr := base
			if _, err := exec.LookPath("mdadm"); err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				out, err := exec.CommandContext(ctx, "mdadm", "--detail", base.Device).Output()
				cancel()
				if err == nil && len(out) > 0 {
					detailed := ParseMdadmDetail(base.Device, string(out))
					if detailed.SyncAction == "" && base.SyncAction != "" {
						detailed.SyncAction = base.SyncAction
						detailed.SyncProgress = base.SyncProgress
					}
					arr = detailed
				}
			}
			for i := range arr.Members {
				enrichRAIDMemberFromSysfs(&arr.Members[i])
			}
			arrays = append(arrays, arr)
		}
	}

	if _, err := exec.LookPath("zpool"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		out, err := exec.CommandContext(ctx, "zpool", "list", "-H", "-o", "name,size,alloc,free,health").Output()
		cancel()
		if err == nil {
			for _, pool := range ParseZpoolList(string(out)) {
				ctxS, cancelS := context.WithTimeout(context.Background(), 5*time.Second)
				stOut, errS := exec.CommandContext(ctxS, "zpool", "status", pool.Name).Output()
				cancelS()
				if errS == nil && len(stOut) > 0 {
					EnrichZpoolStatus(&pool, string(stOut))
				}
				arrays = append(arrays, pool)
			}
		}
	}

	foundStorCLI := false
	for _, tool := range []string{"storcli64", "storcli", "perccli64", "perccli"} {
		if _, err := exec.LookPath(tool); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			out, err := exec.CommandContext(ctx, tool, "/cALL", "show", "J").Output()
			cancel()
			if err == nil && len(out) > 0 {
				hw := ParseStorCLIJSON(out)
				if len(hw) > 0 {
					foundStorCLI = true
					arrays = append(arrays, hw...)
				}
			}
			break
		}
	}
	if !foundStorCLI {
		arrays = append(arrays, collectMegaRAIDIoctl()...)
	}
	arrays = append(arrays, collectSCSIHostRAID()...)

	sort.Slice(arrays, func(i, j int) bool {
		return arrays[i].Device < arrays[j].Device
	})
	return arrays
}

type mdstatEntry struct {
	dev     string
	state   string
	level   string
	members []protocol.RAIDMember
	syncAct string
	syncPct float64
}

// ParseMdstat extracts active md arrays and optional rebuild progress from /proc/mdstat.
func ParseMdstat(content string) []protocol.RAIDArray {
	var entries []mdstatEntry
	var cur *mdstatEntry

	flush := func() {
		if cur != nil {
			entries = append(entries, *cur)
		}
		cur = nil
	}

	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := strings.TrimRight(rawLine, " \t")
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, "Personalities") || strings.HasPrefix(line, "unused devices") {
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") && strings.Contains(line, " : ") {
			flush()
			left, right, _ := strings.Cut(line, ":")
			devName := strings.TrimSpace(left)
			fields := strings.Fields(right)
			if devName == "" || len(fields) < 2 {
				continue
			}
			e := mdstatEntry{
				dev:   "/dev/" + devName,
				state: fields[0],
				level: fields[1],
			}
			for _, tok := range fields[2:] {
				disk := tok
				if idx := strings.IndexByte(tok, '['); idx > 0 {
					disk = tok[:idx]
				}
				e.members = append(e.members, protocol.RAIDMember{
					Device: "/dev/" + disk,
					State:  fields[0],
				})
			}
			cur = &e
			continue
		}
		if cur != nil {
			if m := mdProgressPattern.FindStringSubmatch(line); len(m) == 3 {
				cur.syncAct = m[1]
				cur.syncPct, _ = strconv.ParseFloat(m[2], 64)
			}
		}
	}
	flush()

	out := make([]protocol.RAIDArray, 0, len(entries))
	for _, e := range entries {
		out = append(out, protocol.RAIDArray{
			Device:       e.dev,
			Name:         strings.TrimPrefix(e.dev, "/dev/"),
			Kind:         "mdadm",
			Level:        e.level,
			State:        e.state,
			TotalDisks:   len(e.members),
			ActiveDisks:  len(e.members),
			SyncAction:   e.syncAct,
			SyncProgress: e.syncPct,
			Members:      e.members,
		})
	}
	return out
}

// ParseMdadmDetail parses `mdadm --detail <dev>` text into a rich RAIDArray record.
func ParseMdadmDetail(dev, output string) protocol.RAIDArray {
	arr := protocol.RAIDArray{
		Device: dev,
		Name:   strings.TrimPrefix(dev, "/dev/"),
		Kind:   "mdadm",
	}
	inMembers := false
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "Number") && strings.Contains(line, "RaidDevice") {
			inMembers = true
			continue
		}
		if inMembers {
			fields := strings.Fields(line)
			if len(fields) < 5 {
				continue
			}
			devPath := fields[len(fields)-1]
			if !strings.HasPrefix(devPath, "/") {
				continue
			}
			slot := fields[3]
			state := strings.Join(fields[4:len(fields)-1], " ")
			arr.Members = append(arr.Members, protocol.RAIDMember{
				Slot:   slot,
				Device: devPath,
				Role:   state,
				State:  state,
			})
			continue
		}

		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		switch key {
		case "Raid Level":
			arr.Level = val
		case "Array Size":
			if m := parenSizePattern.FindStringSubmatch(val); len(m) == 2 {
				arr.SizeText = strings.Fields(m[1])[0]
				if len(strings.Fields(m[1])) >= 2 {
					arr.SizeText = strings.Fields(m[1])[0] + " " + strings.Fields(m[1])[1]
				}
			} else {
				arr.SizeText = val
			}
		case "State":
			arr.State = val
		case "Raid Devices":
			arr.TotalDisks, _ = strconv.Atoi(val)
		case "Active Devices":
			arr.ActiveDisks, _ = strconv.Atoi(val)
		case "Working Devices":
			arr.WorkingDisks, _ = strconv.Atoi(val)
		case "Failed Devices":
			arr.FailedDisks, _ = strconv.Atoi(val)
		case "Spare Devices":
			arr.SpareDisks, _ = strconv.Atoi(val)
		case "Layout":
			arr.Layout = val
		case "Chunk Size":
			arr.ChunkSize = val
		case "Name":
			// e.g. "host3:ssd-raid5  (local to host host3)"
			if before, _, hasParen := strings.Cut(val, "("); hasParen {
				val = strings.TrimSpace(before)
			}
			if val != "" {
				arr.Name = val
			}
		case "UUID":
			arr.UUID = val
		case "Rebuild Status", "Resync Status", "Check Status":
			pctStr := strings.TrimSuffix(strings.Fields(val)[0], "%")
			if pct, err := strconv.ParseFloat(pctStr, 64); err == nil {
				arr.SyncAction = strings.ToLower(strings.Fields(key)[0])
				arr.SyncProgress = pct
			}
		}
	}
	if arr.TotalDisks == 0 {
		arr.TotalDisks = len(arr.Members)
	}
	return arr
}

// ParseZpoolList parses `zpool list -H -o name,size,alloc,free,health` lines.
func ParseZpoolList(output string) []protocol.RAIDArray {
	var pools []protocol.RAIDArray
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.Contains(strings.ToLower(line), "no pools available") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		pools = append(pools, protocol.RAIDArray{
			Device:   "zpool:" + fields[0],
			Name:     fields[0],
			Kind:     "zfs",
			Level:    "zfs",
			SizeText: fields[1],
			UsedText: fields[2],
			State:    fields[4],
		})
	}
	return pools
}

// EnrichZpoolStatus extracts ZFS vdev RAID level and member disk states from `zpool status`.
func EnrichZpoolStatus(pool *protocol.RAIDArray, statusOut string) {
	inConfig := false
	for _, rawLine := range strings.Split(strings.ReplaceAll(statusOut, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if strings.HasPrefix(trimmed, "config:") {
			inConfig = true
			continue
		}
		if inConfig && strings.HasPrefix(trimmed, "errors:") {
			break
		}
		if !inConfig || trimmed == "" || strings.HasPrefix(trimmed, "NAME") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			continue
		}
		name := fields[0]
		state := fields[1]
		if name == pool.Name {
			continue
		}
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "mirror") || strings.HasPrefix(lower, "raidz") || strings.HasPrefix(lower, "draid") {
			pool.Level = strings.SplitN(lower, "-", 2)[0]
			continue
		}
		if lower == "logs" || lower == "cache" || lower == "spares" {
			continue
		}
		pool.Members = append(pool.Members, protocol.RAIDMember{
			Device: name,
			State:  state,
		})
		pool.TotalDisks++
		if strings.EqualFold(state, "ONLINE") {
			pool.ActiveDisks++
		} else {
			pool.FailedDisks++
		}
	}
}

// ParseStorCLIJSON parses `storcli64 /cALL show J` virtual drive summaries when present.
func ParseStorCLIJSON(raw []byte) []protocol.RAIDArray {
	var doc struct {
		Controllers []struct {
			ResponseData struct {
				Controller int    `json:"Controller"`
				Product    string `json:"Product Name"`
				VDList     []struct {
					DGVD  string `json:"DG/VD"`
					Type  string `json:"TYPE"`
					State string `json:"State"`
					Size  string `json:"Size"`
					Name  string `json:"Name"`
				} `json:"VD LIST"`
			} `json:"Response Data"`
		} `json:"Controllers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	var out []protocol.RAIDArray
	for _, c := range doc.Controllers {
		for _, vd := range c.ResponseData.VDList {
			name := vd.Name
			if name == "" {
				name = fmt.Sprintf("c%d:%s", c.ResponseData.Controller, vd.DGVD)
			}
			out = append(out, protocol.RAIDArray{
				Device:   fmt.Sprintf("hwraid:c%d:%s", c.ResponseData.Controller, vd.DGVD),
				Name:     name,
				Kind:     "hwraid",
				Level:    vd.Type,
				State:    vd.State,
				SizeText: vd.Size,
				Layout:   c.ResponseData.Product,
			})
		}
	}
	return out
}
