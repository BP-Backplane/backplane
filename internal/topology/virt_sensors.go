package topology

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

var macAddressPattern = regexp.MustCompile(`(?i)[0-9a-f]{2}(?::[0-9a-f]{2}){5}`)

// GuestInstance represents a VM or LXC container hosted on a hypervisor.
type GuestInstance struct {
	Kind       graph.NodeKind `json:"kind"`
	VMID       string         `json:"vmid"`
	Name       string         `json:"name"`
	Status     string         `json:"status"`
	MemMB      int            `json:"mem_mb,omitempty"`
	BootDiskGB float64        `json:"bootdisk_gb,omitempty"`
	PID        int            `json:"pid,omitempty"`
	MACs       []string       `json:"macs,omitempty"`
}

// CollectPVEGuests queries QEMU VMs and LXC containers on Proxmox VE hosts.
func CollectPVEGuests() []GuestInstance {
	if _, err := os.Stat("/etc/pve"); err != nil {
		return nil
	}
	var guests []GuestInstance
	if out, err := exec.Command("qm", "list").Output(); err == nil {
		guests = append(guests, ParseQMList(string(out))...)
	}
	if out, err := exec.Command("pct", "list").Output(); err == nil {
		guests = append(guests, ParsePCTList(string(out))...)
	}
	for i := range guests {
		subDir := "qemu-server"
		if guests[i].Kind == graph.KindLXC {
			subDir = "lxc"
		}
		confPath := filepath.Join("/etc/pve/local", subDir, guests[i].VMID+".conf")
		if raw, err := os.ReadFile(confPath); err == nil {
			guests[i].MACs = ParsePVEGuestMACs(string(raw))
		}
	}
	return guests
}

// ParsePVEGuestMACs extracts normalized lowercase MAC addresses from PVE VM/LXC config `netN:` lines.
func ParsePVEGuestMACs(conf string) []string {
	var macs []string
	seen := make(map[string]struct{})
	for _, rawLine := range strings.Split(conf, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "net") {
			continue
		}
		for _, m := range macAddressPattern.FindAllString(line, -1) {
			low := strings.ToLower(m)
			if _, dup := seen[low]; dup {
				continue
			}
			seen[low] = struct{}{}
			macs = append(macs, low)
		}
	}
	return macs
}

// ParseQMList parses `qm list` output into VM GuestInstance entries.
func ParseQMList(output string) []GuestInstance {
	var out []GuestInstance
	for i, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || (i == 0 && strings.HasPrefix(line, "VMID")) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		g := GuestInstance{
			Kind:   graph.KindVM,
			VMID:   fields[0],
			Name:   fields[1],
			Status: strings.ToLower(fields[2]),
		}
		if len(fields) >= 4 {
			g.MemMB, _ = strconv.Atoi(fields[3])
		}
		if len(fields) >= 5 {
			g.BootDiskGB, _ = strconv.ParseFloat(fields[4], 64)
		}
		if len(fields) >= 6 {
			g.PID, _ = strconv.Atoi(fields[5])
		}
		out = append(out, g)
	}
	return out
}

// ParsePCTList parses `pct list` output into LXC GuestInstance entries.
func ParsePCTList(output string) []GuestInstance {
	var out []GuestInstance
	for i, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || (i == 0 && strings.HasPrefix(line, "VMID")) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		// pct list columns: VMID STATUS [LOCK] NAME
		status := strings.ToLower(fields[1])
		name := fields[len(fields)-1]
		if len(fields) == 2 {
			name = "ct-" + fields[0]
		}
		out = append(out, GuestInstance{
			Kind:   graph.KindLXC,
			VMID:   fields[0],
			Name:   name,
			Status: status,
		})
	}
	return out
}

// CollectHwmonSensors reads temperature, fan RPM, and power sensors from /sys/class/hwmon.
func CollectHwmonSensors() []protocol.SensorReading {
	hwmons, err := filepath.Glob("/sys/class/hwmon/hwmon*")
	if err != nil || len(hwmons) == 0 {
		return nil
	}
	sort.Strings(hwmons)

	var readings []protocol.SensorReading
	for _, dir := range hwmons {
		chip := readTrimmed(filepath.Join(dir, "name"))
		if chip == "" {
			chip = filepath.Base(dir)
		}
		readings = append(readings, readHwmonInputs(dir, chip, "temp*_input", "temp", "C", 1000.0)...)
		readings = append(readings, readHwmonInputs(dir, chip, "fan*_input", "fan", "RPM", 1.0)...)
		readings = append(readings, readHwmonInputs(dir, chip, "power*_average", "power", "W", 1000000.0)...)
	}
	return readings
}

func readHwmonInputs(dir, chip, pattern, kind, unit string, scale float64) []protocol.SensorReading {
	files, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil {
		return nil
	}
	sort.Strings(files)

	var out []protocol.SensorReading
	for _, inputPath := range files {
		raw := readTrimmed(inputPath)
		val, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			continue
		}
		base := filepath.Base(inputPath)
		prefix := strings.SplitN(base, "_", 2)[0]
		label := readTrimmed(filepath.Join(dir, prefix+"_label"))
		if label == "" {
			label = chip + "/" + prefix
		} else {
			label = chip + ": " + label
		}
		out = append(out, protocol.SensorReading{
			Name:   label,
			Kind:   kind,
			Value:  val / scale,
			Unit:   unit,
			Source: "hwmon",
		})
	}
	return out
}
