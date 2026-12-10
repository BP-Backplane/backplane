package topology

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BP-Backplane/backplane/pkg/graph"
	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// DiskDevice describes a physical block device and its parent PCIe controller BDF.
type DiskDevice struct {
	Name          string `json:"name"`
	Size          string `json:"size"`
	Model         string `json:"model,omitempty"`
	Serial        string `json:"serial,omitempty"`
	Transport     string `json:"transport,omitempty"` // nvme, sas, sata, usb
	ControllerBDF string `json:"controller_bdf,omitempty"`
}

// PhysicalNIC describes a hardware network interface discovered under /sys/class/net.
type PhysicalNIC struct {
	Name      string `json:"name"`
	MAC       string `json:"mac,omitempty"`
	OperState string `json:"oper_state,omitempty"`
	SpeedMbps int    `json:"speed_mbps,omitempty"`
	Bridge    string `json:"bridge,omitempty"`
	PCIBDF    string `json:"pci_bdf,omitempty"`
}

// CollectDisks invokes `lsblk -J` and resolves each disk's backing PCIe controller BDF.
func CollectDisks() []DiskDevice {
	out, err := runCmdWithTimeout(5*time.Second, "lsblk", "-J", "-o", "NAME,TYPE,SIZE,MODEL,SERIAL,TRAN")
	if err != nil {
		return nil
	}
	disks := ParseLSBLK(string(out))
	for i := range disks {
		disks[i].ControllerBDF = resolveSysfsBlockBDF(disks[i].Name)
	}
	return disks
}

// ParseLSBLK parses `lsblk -J` JSON output and returns top-level physical disk entries.
func ParseLSBLK(rawJSON string) []DiskDevice {
	var parsed struct {
		BlockDevices []struct {
			Name   string `json:"name"`
			Type   string `json:"type"`
			Size   string `json:"size"`
			Model  string `json:"model"`
			Serial string `json:"serial"`
			Tran   string `json:"tran"`
		} `json:"blockdevices"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		return nil
	}
	var out []DiskDevice
	for _, dev := range parsed.BlockDevices {
		if dev.Type != "disk" || isVirtualBlockName(dev.Name) {
			continue
		}
		out = append(out, DiskDevice{
			Name:      dev.Name,
			Size:      dev.Size,
			Model:     strings.TrimSpace(dev.Model),
			Serial:    strings.TrimSpace(dev.Serial),
			Transport: strings.TrimSpace(dev.Tran),
		})
	}
	return out
}

func isVirtualBlockName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range []string{"zram", "nbd", "rbd", "loop", "sr", "fd", "drbd", "dm-"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// CollectPhysicalNICs inspects /sys/class/net for PCI-backed or physical Ethernet interfaces.
func CollectPhysicalNICs() []PhysicalNIC {
	entries, err := os.ReadDir("/sys/class/net")
	if err != nil {
		return nil
	}

	var nics []PhysicalNIC
	for _, entry := range entries {
		name := entry.Name()
		netDir := filepath.Join("/sys/class/net", name)
		devLink := filepath.Join(netDir, "device")
		if _, err := os.Stat(devLink); err != nil {
			continue // skip virtual bridges, veth, tap, tun, lo
		}

		nic := PhysicalNIC{
			Name:      name,
			MAC:       readTrimmed(filepath.Join(netDir, "address")),
			OperState: readTrimmed(filepath.Join(netDir, "operstate")),
			SpeedMbps: readInt(filepath.Join(netDir, "speed"), 0),
			PCIBDF:    extractNearestBDF(devLink),
		}
		if master, err := os.Readlink(filepath.Join(netDir, "master")); err == nil {
			nic.Bridge = filepath.Base(master)
		}
		nics = append(nics, nic)
	}
	sort.Slice(nics, func(i, j int) bool { return nics[i].Name < nics[j].Name })
	return nics
}

// CollectListeningPorts runs `ss -tulnpH` and parses listening sockets.
func CollectListeningPorts() []protocol.PortBinding {
	out, err := runCmdWithTimeout(5*time.Second, "ss", "-tulnp")
	if err != nil {
		return nil
	}
	return ParseSSOutput(string(out))
}

var ssProcessPattern = regexp.MustCompile(`"([^"]+)",pid=(\d+)`)

// ParseSSOutput parses `ss -tulnpH` lines into deduplicated PortBinding entries.
func ParseSSOutput(output string) []protocol.PortBinding {
	var bindings []protocol.PortBinding
	seen := make(map[string]struct{})

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		proto := strings.ToLower(fields[0])
		state := strings.ToUpper(fields[1])
		if proto == "tcp" && state != "LISTEN" {
			continue
		}
		if proto == "udp" && state != "UNCONN" {
			continue
		}

		addr, port := splitHostPort(fields[4])
		if port <= 0 {
			continue
		}

		procName := ""
		pid := 0
		if len(fields) >= 7 {
			if m := ssProcessPattern.FindStringSubmatch(fields[6]); len(m) == 3 {
				procName = m[1]
				pid, _ = strconv.Atoi(m[2])
			}
		}

		key := proto + "|" + addr + "|" + strconv.Itoa(port) + "|" + procName
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		bindings = append(bindings, protocol.PortBinding{
			Proto:   proto,
			Address: addr,
			Port:    port,
			PID:     pid,
			Process: procName,
		})
	}

	sort.Slice(bindings, func(i, j int) bool {
		if bindings[i].Port != bindings[j].Port {
			return bindings[i].Port < bindings[j].Port
		}
		return bindings[i].Proto < bindings[j].Proto
	})
	return bindings
}

func splitHostPort(localAddr string) (string, int) {
	idx := strings.LastIndexByte(localAddr, ':')
	if idx <= 0 {
		return localAddr, 0
	}
	port, err := strconv.Atoi(localAddr[idx+1:])
	if err != nil {
		return localAddr, 0
	}
	host := strings.Trim(localAddr[:idx], "[]")
	return host, port
}

func resolveSysfsBlockBDF(devName string) string {
	return extractNearestBDF(filepath.Join("/sys/block", devName))
}

func extractNearestBDF(sysfsPath string) string {
	resolved, err := filepath.EvalSymlinks(sysfsPath)
	if err != nil {
		return ""
	}
	parts := strings.Split(filepath.Clean(resolved), string(filepath.Separator))
	for i := len(parts) - 1; i >= 0; i-- {
		cand := graph.NormalizeBDF(parts[i])
		if bdfPattern.MatchString(cand) {
			return cand
		}
	}
	return ""
}

// CollectSystemdServiceCount counts unique loaded/installed systemd .service units on Linux.
func CollectSystemdServiceCount() int {
	unitsOut, _ := runCmdWithTimeout(5*time.Second, "systemctl", "list-units", "--type=service", "--all", "--no-pager", "--no-legend", "--plain")
	filesOut, _ := runCmdWithTimeout(5*time.Second, "systemctl", "list-unit-files", "--type=service", "--no-pager", "--no-legend", "--plain")
	return CountSystemdServices(string(unitsOut), string(filesOut))
}

// CountSystemdServices computes the deduplicated count of systemd .service units matching the Services view.
func CountSystemdServices(listUnitsOut, listUnitFilesOut string) int {
	names := make(map[string]struct{})
	for _, rawLine := range strings.Split(strings.ReplaceAll(listUnitsOut, "\r\n", "\n"), "\n") {
		fields := strings.Fields(strings.TrimSpace(rawLine))
		if len(fields) < 2 {
			continue
		}
		if strings.HasSuffix(fields[0], ".service") && fields[1] != "not-found" {
			names[fields[0]] = struct{}{}
		}
	}
	for _, rawLine := range strings.Split(strings.ReplaceAll(listUnitFilesOut, "\r\n", "\n"), "\n") {
		fields := strings.Fields(strings.TrimSpace(rawLine))
		if len(fields) < 2 {
			continue
		}
		if strings.HasSuffix(fields[0], ".service") && !strings.HasSuffix(fields[0], "@.service") {
			names[fields[0]] = struct{}{}
		}
	}
	return len(names)
}
