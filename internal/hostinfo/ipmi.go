package hostinfo

import (
	"net"
	"strings"
)

// ParseIPMILanPrint extracts IPv4 address and MAC address from `ipmitool lan print` output.
// The parser is platform-neutral; the probing callers live in ipmi_linux.go.
func ParseIPMILanPrint(content string) (ip, mac string) {
	for _, line := range strings.Split(content, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		switch key {
		case "IP Address":
			parsed := net.ParseIP(val)
			if parsed != nil && parsed.To4() != nil && !parsed.IsUnspecified() {
				ip = parsed.String()
			}
		case "MAC Address":
			lower := strings.ToLower(val)
			if lower != "" && lower != "00:00:00:00:00:00" {
				if hw, err := net.ParseMAC(lower); err == nil {
					mac = strings.ToLower(hw.String())
				}
			}
		}
	}
	return ip, mac
}
