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

	"github.com/BP-Backplane/backplane/pkg/protocol"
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
			// Try `/cALL/vall show all J` first for full PD member mapping per VD, falling back to `/cALL show J`.
			out, err := runCmdWithTimeout(6*time.Second, tool, "/cALL/vall", "show", "all", "J")
			if err == nil && len(out) > 0 {
				hw := ParseStorCLIJSON(out)
				if len(hw) > 0 {
					foundStorCLI = true
					arrays = append(arrays, hw...)
					break
				}
			}
			out, err = runCmdWithTimeout(6*time.Second, tool, "/cALL", "show", "J")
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
	arrays = append(arrays, collectBtrfsRAIDArrays()...)
	arrays = append(arrays, collectLVMRaidArrays()...)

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
			}
			idx := 1
			// Skip parenthesized kernel state modifiers like "(auto-read-only)" between state and RAID level.
			for idx < len(fields) && strings.HasPrefix(fields[idx], "(") {
				e.state += " " + fields[idx]
				idx++
			}
			if idx < len(fields) {
				e.level = fields[idx]
				idx++
			}
			for _, tok := range fields[idx:] {
				disk := tok
				if br := strings.IndexByte(tok, '['); br > 0 {
					disk = tok[:br]
				}
				// Strip trailing "(F)" / "(S)" role suffix from disk name when present.
				if strings.HasPrefix(disk, "(") || disk == "" {
					continue
				}
				memberState := e.state
				switch {
				case strings.Contains(tok, "(F)"):
					memberState = "faulty"
				case strings.Contains(tok, "(S)"):
					memberState = "spare"
				}
				e.members = append(e.members, protocol.RAIDMember{
					Device: "/dev/" + disk,
					State:  memberState,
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
			slot := fields[3]
			var state string
			if strings.HasPrefix(devPath, "/") {
				state = strings.Join(fields[4:len(fields)-1], " ")
			} else {
				// Removed / missing slots have no trailing /dev/... column (e.g. "- 0 0 2 removed").
				devPath = fmt.Sprintf("missing (slot %s)", slot)
				state = strings.Join(fields[4:], " ")
			}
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
			if flds := strings.Fields(val); len(flds) > 0 {
				pctStr := strings.TrimSuffix(flds[0], "%")
				if pct, err := strconv.ParseFloat(pctStr, 64); err == nil {
					if keyFlds := strings.Fields(key); len(keyFlds) > 0 {
						arr.SyncAction = strings.ToLower(keyFlds[0])
					}
					arr.SyncProgress = pct
				}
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

// EnrichZpoolStatus extracts ZFS vdev RAID level and member disk states from `zpool status`,
// separating data vdevs from `spares`, `logs`, `cache`, `special`, and `dedup` subsections.
func EnrichZpoolStatus(pool *protocol.RAIDArray, statusOut string) {
	inConfig := false
	section := "data"
	for _, rawLine := range strings.Split(strings.ReplaceAll(statusOut, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if strings.HasPrefix(trimmed, "config:") {
			inConfig = true
			section = "data"
			continue
		}
		if inConfig && strings.HasPrefix(trimmed, "errors:") {
			break
		}
		if !inConfig || trimmed == "" || strings.HasPrefix(trimmed, "NAME") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 1 {
			continue
		}
		name := fields[0]
		state := ""
		if len(fields) >= 2 {
			state = fields[1]
		}
		if name == pool.Name {
			section = "data"
			continue
		}
		lower := strings.ToLower(name)
		switch lower {
		case "spares", "logs", "cache", "special", "dedup":
			section = lower
			continue
		}
		// Skip indirect vdev group headers; only record data section's RAID level.
		if strings.HasPrefix(lower, "mirror") || strings.HasPrefix(lower, "raidz") || strings.HasPrefix(lower, "draid") {
			if section == "data" && (pool.Level == "" || pool.Level == "zfs") {
				pool.Level = strings.SplitN(lower, "-", 2)[0]
			}
			continue
		}
		upperState := strings.ToUpper(state)
		if section == "spares" {
			switch upperState {
			case "AVAIL", "ONLINE":
				pool.SpareDisks++
				pool.Members = append(pool.Members, protocol.RAIDMember{
					Device: name,
					Role:   "spare",
					State:  "Spare",
				})
			case "INUSE":
				pool.SpareDisks++
				pool.Members = append(pool.Members, protocol.RAIDMember{
					Device: name,
					Role:   "spare (inuse)",
					State:  "Rebuilding",
				})
			default:
				pool.FailedDisks++
				pool.Members = append(pool.Members, protocol.RAIDMember{
					Device: name,
					Role:   "spare",
					State:  state,
				})
			}
			continue
		}
		if state == "" {
			state = "UNKNOWN"
		}
		pool.Members = append(pool.Members, protocol.RAIDMember{
			Device: name,
			Role:   section,
			State:  state,
		})
		pool.TotalDisks++
		if upperState == "ONLINE" {
			pool.ActiveDisks++
		} else {
			pool.FailedDisks++
		}
	}
}

// ParseStorCLIJSON parses both `/cALL show J` and `/cALL/vall show all J` JSON payloads.
func ParseStorCLIJSON(raw []byte) []protocol.RAIDArray {
	var doc struct {
		Controllers []struct {
			ResponseData map[string]json.RawMessage `json:"Response Data"`
		} `json:"Controllers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}

	var out []protocol.RAIDArray
	for idx, c := range doc.Controllers {
		rd := c.ResponseData
		if len(rd) == 0 {
			continue
		}
		ctrlIdx := idx
		if b, ok := rd["Controller"]; ok {
			var n int
			if json.Unmarshal(b, &n) == nil {
				ctrlIdx = n
			}
		}
		product := ""
		if b, ok := rd["Product Name"]; ok {
			_ = json.Unmarshal(b, &product)
		}

		var vdList []struct {
			DGVD  string `json:"DG/VD"`
			Type  string `json:"TYPE"`
			State string `json:"State"`
			Size  string `json:"Size"`
			Name  string `json:"Name"`
		}
		if b, ok := rd["VD LIST"]; ok {
			_ = json.Unmarshal(b, &vdList)
		}
		// `/cALL/vall show all J` emits "/cX/vY" blocks + "PDs for VD Y" + "VD Y Properties" instead of "VD LIST".
		vdProps := make(map[string]map[string]any)
		pdsForVD := make(map[string][]protocol.RAIDMember)
		for k, v := range rd {
			if strings.HasPrefix(k, "/c") && strings.Contains(k, "/v") {
				var rows []map[string]any
				if json.Unmarshal(v, &rows) == nil {
					for _, row := range rows {
						dgvd, _ := row["DG/VD"].(string)
						if dgvd == "" {
							continue
						}
						vdList = append(vdList, struct {
							DGVD  string `json:"DG/VD"`
							Type  string `json:"TYPE"`
							State string `json:"State"`
							Size  string `json:"Size"`
							Name  string `json:"Name"`
						}{
							DGVD:  dgvd,
							Type:  fmt.Sprint(row["TYPE"]),
							State: fmt.Sprint(row["State"]),
							Size:  fmt.Sprint(row["Size"]),
							Name:  stringVal(row["Name"]),
						})
					}
				}
			} else if strings.HasPrefix(k, "PDs for VD ") {
				vdID := strings.TrimSpace(strings.TrimPrefix(k, "PDs for VD "))
				var rows []map[string]any
				if json.Unmarshal(v, &rows) == nil {
					for _, row := range rows {
						eidSlt := stringVal(row["EID:Slt"])
						state := stringVal(row["State"])
						model := stringVal(row["Model"])
						size := stringVal(row["Size"])
						intf := strings.TrimSpace(stringVal(row["Intf"]) + " " + stringVal(row["Med"]))
						dev := model
						if dev == "" {
							dev = "PD " + eidSlt
						}
						pdsForVD[vdID] = append(pdsForVD[vdID], protocol.RAIDMember{
							Slot:     eidSlt,
							Device:   dev,
							State:    storcliPDStateLabel(state),
							Model:    model,
							SizeText: size,
							Protocol: intf,
						})
					}
				}
			} else if strings.HasPrefix(k, "VD") && strings.HasSuffix(k, " Properties") {
				vdID := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(k, "VD"), " Properties"))
				var m map[string]any
				if json.Unmarshal(v, &m) == nil {
					vdProps[vdID] = m
				}
			}
		}

		for _, vd := range vdList {
			vdID := vd.DGVD
			if _, after, ok := strings.Cut(vd.DGVD, "/"); ok {
				vdID = after
			}
			name := vd.Name
			if name == "" {
				name = fmt.Sprintf("c%d:%s", ctrlIdx, vd.DGVD)
			}
			members := pdsForVD[vdID]
			active, failed := 0, 0
			for _, m := range members {
				switch strings.ToLower(m.State) {
				case "online":
					active++
				case "failed", "offline":
					failed++
				}
			}
			chunkSize := ""
			if props, ok := vdProps[vdID]; ok {
				if ss := stringVal(props["Strip Size"]); ss != "" {
					chunkSize = ss
				}
			}
			out = append(out, protocol.RAIDArray{
				Device:      fmt.Sprintf("hwraid:c%d:%s", ctrlIdx, vd.DGVD),
				Name:        name,
				Kind:        "hwraid",
				Level:       vd.Type,
				State:       vd.State,
				SizeText:    vd.Size,
				ChunkSize:   chunkSize,
				Layout:      product,
				TotalDisks:  len(members),
				ActiveDisks: active,
				FailedDisks: failed,
				Members:     members,
			})
		}
	}
	return out
}

func stringVal(v any) string {
	if v == nil {
		return ""
	}
	s, ok := v.(string)
	if ok {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func storcliPDStateLabel(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "onln":
		return "Online"
	case "dhs", "ghs":
		return "Hot Spare"
	case "offln":
		return "Offline"
	case "failed", "bad", "ubad":
		return "Failed"
	case "rbld":
		return "Rebuild"
	default:
		return s
	}
}

var btrfsDevSizeRe = regexp.MustCompile(`devid\s+\d+\s+size\s+(\S+)\s+used\s+\S+\s+path\s+(\S+)`)

// collectBtrfsRAIDArrays discovers multi-device Btrfs RAID volumes via `btrfs filesystem show`.
func collectBtrfsRAIDArrays() []protocol.RAIDArray {
	if _, err := exec.LookPath("btrfs"); err != nil {
		return nil
	}
	out, err := runCmdWithTimeout(4*time.Second, "btrfs", "filesystem", "show")
	if err != nil || len(out) == 0 {
		return nil
	}
	return ParseBtrfsFilesystemShow(string(out))
}

// ParseBtrfsFilesystemShow parses `btrfs filesystem show` and returns filesystems backed by multiple devices.
func ParseBtrfsFilesystemShow(output string) []protocol.RAIDArray {
	var arrays []protocol.RAIDArray
	var cur *protocol.RAIDArray

	flush := func() {
		if cur != nil && len(cur.Members) >= 2 {
			cur.TotalDisks = len(cur.Members)
			cur.ActiveDisks = len(cur.Members)
			if cur.Name == "" {
				cur.Name = cur.UUID
			}
			arrays = append(arrays, *cur)
		}
		cur = nil
	}

	for _, raw := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, "Label:") {
			flush()
			arr := protocol.RAIDArray{Kind: "btrfs", Level: "btrfs-raid", State: "active"}
			if _, afterUUID, ok := strings.Cut(line, "uuid:"); ok {
				arr.UUID = strings.TrimSpace(afterUUID)
				arr.Device = "btrfs:" + arr.UUID
			}
			if beforeUUID, _, ok := strings.Cut(line, "uuid:"); ok {
				lbl := strings.TrimSpace(strings.TrimPrefix(beforeUUID, "Label:"))
				if lbl != "none" && lbl != "''" {
					arr.Name = strings.Trim(lbl, "'")
				}
			}
			cur = &arr
			continue
		}
		if cur != nil {
			if m := btrfsDevSizeRe.FindStringSubmatch(line); len(m) == 3 {
				mem := protocol.RAIDMember{
					Device:   m[2],
					SizeText: m[1],
					State:    "Online",
				}
				enrichRAIDMemberFromSysfs(&mem)
				cur.Members = append(cur.Members, mem)
			}
		}
	}
	flush()
	return arrays
}

func collectLVMRaidArrays() []protocol.RAIDArray {
	if _, err := exec.LookPath("lvs"); err != nil {
		return nil
	}
	out, err := runCmdWithTimeout(4*time.Second, "lvs", "--noheadings", "--separator", "|", "--units", "b", "--nosuffix", "-o", "vg_name,lv_name,segtype,lv_size,lv_attr,devices")
	if err != nil || len(out) == 0 {
		return nil
	}
	return ParseLVSRaidOutput(string(out))
}

// ParseLVSRaidOutput extracts LVM dm-raid / mirror logical volumes from `lvs --separator |`.
func ParseLVSRaidOutput(output string) []protocol.RAIDArray {
	type lvAgg struct {
		arr     protocol.RAIDArray
		seenDev map[string]bool
	}
	byKey := make(map[string]*lvAgg)
	var order []string

	for _, raw := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < 6 {
			continue
		}
		vg := strings.TrimSpace(parts[0])
		lv := strings.TrimSpace(parts[1])
		seg := strings.ToLower(strings.TrimSpace(parts[2]))
		sizeBytes, _ := strconv.ParseUint(strings.TrimSpace(parts[3]), 10, 64)
		attr := strings.TrimSpace(parts[4])
		devicesRaw := strings.TrimSpace(parts[5])

		if !strings.HasPrefix(seg, "raid") && seg != "mirror" {
			continue
		}
		key := vg + "/" + lv
		agg, exists := byKey[key]
		if !exists {
			state := "active"
			if len(attr) >= 9 && attr[8] == 'p' {
				state = "degraded"
			} else if len(attr) >= 5 && attr[4] != 'a' {
				state = "inactive"
			}
			agg = &lvAgg{
				arr: protocol.RAIDArray{
					Device:   fmt.Sprintf("/dev/%s/%s", vg, lv),
					Name:     key,
					Kind:     "lvm-raid",
					Level:    seg,
					State:    state,
					SizeText: formatHumanBytes(sizeBytes),
				},
				seenDev: make(map[string]bool),
			}
			byKey[key] = agg
			order = append(order, key)
		}
		for _, tok := range strings.Split(devicesRaw, ",") {
			dev := strings.TrimSpace(tok)
			if p := strings.IndexByte(dev, '('); p > 0 {
				dev = dev[:p]
			}
			if !strings.HasPrefix(dev, "/dev/") || agg.seenDev[dev] {
				continue
			}
			agg.seenDev[dev] = true
			agg.arr.Members = append(agg.arr.Members, protocol.RAIDMember{
				Device: dev,
				State:  agg.arr.State,
			})
		}
	}

	out := make([]protocol.RAIDArray, 0, len(order))
	for _, key := range order {
		agg := byKey[key]
		agg.arr.TotalDisks = len(agg.arr.Members)
		agg.arr.ActiveDisks = len(agg.arr.Members)
		out = append(out, agg.arr)
	}
	return out
}

// formatHumanBytes 将字节数格式化为人类可读文本（全平台共用，供 RAID 与各控制器采集器使用）。
func formatHumanBytes(b uint64) string {
	if b == 0 {
		return ""
	}
	const unit = 1024.0
	val := float64(b)
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	idx := 0
	for val >= unit && idx < len(units)-1 {
		val /= unit
		idx++
	}
	return fmt.Sprintf("%.2f %s", val, units[idx])
}
