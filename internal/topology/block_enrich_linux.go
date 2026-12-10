//go:build linux && (amd64 || arm64)

package topology

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// enrichRAIDMemberFromSysfs fills model, serial, size, protocol, and temperature for Linux mdadm/block RAID members.
func enrichRAIDMemberFromSysfs(m *protocol.RAIDMember) {
	if m == nil || !strings.HasPrefix(m.Device, "/dev/") {
		return
	}
	devName := strings.TrimPrefix(m.Device, "/dev/")
	base := resolveBaseBlockDev(devName)
	if base == "" {
		return
	}
	blockDir := filepath.Join("/sys/block", base)
	if _, err := os.Stat(blockDir); err != nil {
		return
	}

	// Read partition size first (/sys/class/block/<dev>/size) so partition RAID members (e.g. /dev/sda1)
	// report the member's actual size rather than the whole physical disk's size.
	sizePath := filepath.Join("/sys/class/block", devName, "size")
	if _, err := os.Stat(sizePath); err != nil {
		sizePath = filepath.Join(blockDir, "size")
	}
	if sectorsStr := readTrimmedFile(sizePath); sectorsStr != "" {
		if sectors, err := strconv.ParseUint(sectorsStr, 10, 64); err == nil && sectors > 0 {
			m.SizeText = formatHumanBytes(sectors * 512)
		}
	}

	if rawModel := readTrimmedFile(filepath.Join(blockDir, "device/model")); rawModel != "" {
		m.Model = strings.Join(strings.Fields(rawModel), " ")
	}

	m.Serial = readBlockSerialFromSysfs(blockDir)

	if strings.HasPrefix(base, "nvme") {
		m.Protocol = "NVMe SSD"
	} else {
		rot := readTrimmedFile(filepath.Join(blockDir, "queue/rotational"))
		vendor := strings.ToUpper(readTrimmedFile(filepath.Join(blockDir, "device/vendor")))
		bus := ""
		if vendor == "ATA" {
			bus = "SATA "
		}
		if rot == "0" {
			m.Protocol = bus + "SSD"
		} else if rot == "1" {
			m.Protocol = bus + "HDD"
		}
	}

	m.TempC = readBlockTempFromSysfs(blockDir)
}

func resolveBaseBlockDev(name string) string {
	if name == "" {
		return ""
	}
	if _, err := os.Stat(filepath.Join("/sys/block", name)); err == nil {
		return name
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join("/sys/class/block", name))
	if err != nil {
		return ""
	}
	parent := filepath.Base(filepath.Dir(resolved))
	if parent == "" || parent == "." || parent == "block" {
		return ""
	}
	return parent
}

func readBlockSerialFromSysfs(blockDir string) string {
	if s := readTrimmedFile(filepath.Join(blockDir, "device/serial")); s != "" {
		return s
	}
	if raw, err := os.ReadFile(filepath.Join(blockDir, "device/vpd_pg80")); err == nil && len(raw) > 4 {
		if s := cleanASCIIField(raw[4:]); s != "" {
			return s
		}
	}
	if wwid := readTrimmedFile(filepath.Join(blockDir, "device/wwid")); wwid != "" {
		return wwid
	}
	return ""
}

func readBlockTempFromSysfs(blockDir string) int {
	patterns := []string{
		filepath.Join(blockDir, "device/hwmon/hwmon*/temp1_input"),
		filepath.Join(blockDir, "device/nvme/nvme*/hwmon*/temp1_input"),
	}
	for _, pat := range patterns {
		matches, _ := filepath.Glob(pat)
		for _, p := range matches {
			if raw := readTrimmedFile(p); raw != "" {
				if milli, err := strconv.Atoi(raw); err == nil {
					c := milli / 1000
					if c >= 5 && c <= 120 {
						return c
					}
				}
			}
		}
	}
	return 0
}
