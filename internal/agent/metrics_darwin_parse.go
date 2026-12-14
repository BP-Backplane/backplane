package agent

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

type darwinDiskByteCounter struct {
	bytesRead  uint64
	bytesWrite uint64
	opsRead    uint64
	opsWrite   uint64
	nsRead     uint64
	nsWrite    uint64
}

var (
	ioregStatPairRe = regexp.MustCompile(`"([^"]+)"=(\d+)`)
	ioregKVStrRe    = regexp.MustCompile(`"([^"]+)"\s*=\s*"([^"]*)"`)
)

// ParseDarwinIORegDiskStats parses `ioreg -r -c IOBlockStorageDriver -w 0` output
// into cumulative byte/op counters per physical BSD disk (skipping virtual disk images).
func ParseDarwinIORegDiskStats(content string) map[string]darwinDiskByteCounter {
	out := make(map[string]darwinDiskByteCounter)
	var (
		inDriver  bool
		haveStats bool
		isVirtual bool
		bsdName   string
		cur       darwinDiskByteCounter
		seq       int
	)

	flush := func() {
		if !inDriver || !haveStats || isVirtual {
			return
		}
		name := bsdName
		if name == "" {
			name = fmt.Sprintf("disk#%d", seq)
		}
		seq++
		out[name] = cur
	}

	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		if strings.Contains(rawLine, "+-o IOBlockStorageDriver") {
			flush()
			inDriver = true
			haveStats = false
			isVirtual = false
			bsdName = ""
			cur = darwinDiskByteCounter{}
			continue
		}
		if !inDriver {
			continue
		}
		if strings.Contains(rawLine, "Disk Image") {
			isVirtual = true
		}
		if strings.Contains(rawLine, `"Statistics"`) {
			for _, m := range ioregStatPairRe.FindAllStringSubmatch(rawLine, -1) {
				v, err := strconv.ParseUint(m[2], 10, 64)
				if err != nil {
					continue
				}
				switch m[1] {
				case "Bytes (Read)":
					cur.bytesRead = v
					haveStats = true
				case "Bytes (Write)":
					cur.bytesWrite = v
					haveStats = true
				case "Operations (Read)":
					cur.opsRead = v
				case "Operations (Write)":
					cur.opsWrite = v
				case "Total Time (Read)":
					cur.nsRead = v
				case "Total Time (Write)":
					cur.nsWrite = v
				}
			}
			continue
		}
		if m := ioregKVStrRe.FindStringSubmatch(rawLine); len(m) == 3 {
			switch m[1] {
			case "BSD Name":
				if bsdName == "" && strings.HasPrefix(m[2], "disk") {
					bsdName = m[2]
				}
			case "Physical Interconnect":
				if strings.Contains(m[2], "Virtual") || strings.Contains(m[2], "Disk Image") {
					isVirtual = true
				}
			}
		}
	}
	flush()
	return out
}

func sumDarwinDiskRateDelta(prev, cur map[string]darwinDiskByteCounter, dtSec float64) (readBps, writeBps uint64, iops float64) {
	if len(prev) == 0 || dtSec <= 0 {
		return 0, 0, 0
	}
	for name, c := range cur {
		p, ok := prev[name]
		if !ok {
			continue
		}
		if c.bytesRead >= p.bytesRead {
			readBps += uint64(float64(c.bytesRead-p.bytesRead) / dtSec)
		}
		if c.bytesWrite >= p.bytesWrite {
			writeBps += uint64(float64(c.bytesWrite-p.bytesWrite) / dtSec)
		}
		if c.opsRead >= p.opsRead {
			iops += float64(c.opsRead-p.opsRead) / dtSec
		}
		if c.opsWrite >= p.opsWrite {
			iops += float64(c.opsWrite-p.opsWrite) / dtSec
		}
	}
	return readBps, writeBps, iops
}
