package topology

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BP-Backplane/backplane/pkg/graph"
	"github.com/BP-Backplane/backplane/pkg/protocol"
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

// CollectPVEGuests collects VMs and containers across PVE (`qm`/`pct`), libvirt (`virsh`), and Docker/Podman.
func CollectPVEGuests() []GuestInstance {
	var guests []GuestInstance
	if _, err := os.Stat("/etc/pve"); err == nil {
		if out, err := runCmdWithTimeout(5*time.Second, "qm", "list"); err == nil {
			guests = append(guests, ParseQMList(string(out))...)
		}
		if out, err := runCmdWithTimeout(5*time.Second, "pct", "list"); err == nil {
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

	if _, err := exec.LookPath("virsh"); err == nil {
		if out, err := runCmdWithTimeout(4*time.Second, "virsh", "list", "--all"); err == nil {
			lvGuests := ParseVirshList(string(out))
			for i := range lvGuests {
				if macOut, err := runCmdWithTimeout(2*time.Second, "virsh", "domiflist", lvGuests[i].Name); err == nil {
					for _, m := range macAddressPattern.FindAllString(string(macOut), -1) {
						lvGuests[i].MACs = append(lvGuests[i].MACs, strings.ToLower(m))
					}
				}
			}
			guests = append(guests, lvGuests...)
		}
	}

	for _, tool := range []string{"docker", "podman"} {
		if _, err := exec.LookPath(tool); err == nil {
			if out, err := runCmdWithTimeout(4*time.Second, tool, "ps", "-a", "--format", "{{json .}}"); err == nil {
				guests = append(guests, ParseContainerPSJSON(string(out))...)
			}
		}
	}
	return guests
}

// ParseVirshList parses `virsh list --all` output into VM GuestInstance entries.
func ParseVirshList(output string) []GuestInstance {
	var out []GuestInstance
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "Id") || strings.HasPrefix(line, "--") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		idOrDash := fields[0]
		name := fields[1]
		state := strings.ToLower(strings.Join(fields[2:], " "))
		vmid := idOrDash
		if vmid == "-" {
			vmid = name
		}
		if state == "shut off" {
			state = "stopped"
		}
		out = append(out, GuestInstance{
			Kind:   graph.KindVM,
			VMID:   vmid,
			Name:   name,
			Status: state,
		})
	}
	return out
}

// ParseContainerPSJSON parses newline-delimited JSON objects emitted by `docker/podman ps -a --format '{{json .}}'`.
func ParseContainerPSJSON(output string) []GuestInstance {
	var out []GuestInstance
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var doc struct {
			ID    string `json:"ID"`
			Names any    `json:"Names"`
			State string `json:"State"`
		}
		if err := json.Unmarshal([]byte(line), &doc); err != nil {
			continue
		}
		name := doc.ID
		switch v := doc.Names.(type) {
		case string:
			if v != "" {
				name = v
			}
		case []any:
			if len(v) > 0 {
				if s, ok := v[0].(string); ok && s != "" {
					name = s
				}
			}
		}
		status := strings.ToLower(strings.TrimSpace(doc.State))
		if status == "" {
			status = "unknown"
		}
		out = append(out, GuestInstance{
			Kind:   graph.KindLXC,
			VMID:   doc.ID,
			Name:   name,
			Status: status,
		})
	}
	return out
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
	hasFan := false
	for _, dir := range hwmons {
		chip := readTrimmed(filepath.Join(dir, "name"))
		if chip == "" {
			chip = filepath.Base(dir)
		}
		readings = append(readings, readHwmonInputs(dir, chip, "temp*_input", "temp", "C", 1000.0)...)
		fans := readHwmonInputs(dir, chip, "fan*_input", "fan", "RPM", 1.0)
		if len(fans) > 0 {
			hasFan = true
		}
		readings = append(readings, fans...)
		readings = append(readings, readHwmonInputs(dir, chip, "power*_average", "power", "W", 1000000.0)...)
	}
	if !hasFan {
		readings = append(readings, cachedIPMIFanSensors()...)
	}
	return readings
}

var (
	ipmiFanMu         sync.Mutex
	ipmiFanCache      []protocol.SensorReading
	ipmiFanLastFetch  time.Time
	ipmiFanInProgress bool
)

func cachedIPMIFanSensors() []protocol.SensorReading {
	if !hasLocalIPMIDevice() {
		return nil
	}
	if _, err := exec.LookPath("ipmitool"); err != nil {
		return nil
	}

	now := time.Now()
	ipmiFanMu.Lock()
	cached := make([]protocol.SensorReading, len(ipmiFanCache))
	copy(cached, ipmiFanCache)
	shouldRefresh := !ipmiFanInProgress && (ipmiFanLastFetch.IsZero() || now.Sub(ipmiFanLastFetch) >= 45*time.Second)
	if shouldRefresh {
		ipmiFanInProgress = true
		ipmiFanLastFetch = now
	}
	ipmiFanMu.Unlock()

	if shouldRefresh {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			out, err := exec.CommandContext(ctx, "ipmitool", "sdr", "type", "Fan").Output()
			cancel()

			var parsed []protocol.SensorReading
			if err == nil && len(out) > 0 {
				parsed = ParseIPMIFanSDR(string(out))
			}

			ipmiFanMu.Lock()
			if len(parsed) > 0 {
				ipmiFanCache = parsed
			}
			ipmiFanLastFetch = time.Now()
			ipmiFanInProgress = false
			ipmiFanMu.Unlock()
		}()
	}
	return cached
}

func hasLocalIPMIDevice() bool {
	for _, dev := range []string{"/dev/ipmi0", "/dev/ipmi/0", "/dev/ipmidev/0"} {
		if _, err := os.Stat(dev); err == nil {
			return true
		}
	}
	return false
}

// ParseIPMIFanSDR parses `ipmitool sdr type Fan` rows into RPM SensorReadings, skipping status-only lines.
func ParseIPMIFanSDR(output string) []protocol.SensorReading {
	var out []protocol.SensorReading
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < 5 {
			continue
		}
		name := strings.TrimSpace(parts[0])
		reading := strings.TrimSpace(parts[4])
		if name == "" || !strings.HasSuffix(strings.ToUpper(reading), "RPM") {
			continue
		}
		numStr := strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(reading, "RPM"), "rpm"))
		val, err := strconv.ParseFloat(numStr, 64)
		if err != nil || val < 0 {
			continue
		}
		out = append(out, protocol.SensorReading{
			Name:   name,
			Kind:   "fan",
			Value:  val,
			Unit:   "RPM",
			Source: "ipmi",
		})
	}
	return out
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
