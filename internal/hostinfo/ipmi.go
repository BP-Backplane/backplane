package hostinfo

import (
	"context"
	"encoding/json"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

type ipmiProbeState struct {
	Checked bool             `json:"checked"`
	HasBMC  bool             `json:"has_bmc"`
	BMC     protocol.BMCInfo `json:"bmc,omitempty"`
}

var (
	bmcMu          sync.RWMutex
	cachedBMC      protocol.BMCInfo
	bmcDiscovering bool
)

// CachedLocalBMC returns the most recently discovered local BMC info for this host.
func CachedLocalBMC() protocol.BMCInfo {
	bmcMu.RLock()
	defer bmcMu.RUnlock()
	return cachedBMC
}

// InitBMCDiscovery runs asynchronous local IPMI discovery when ipmitool is already installed.
// Cached state hydrates the last known BMC immediately on startup.
func InitBMCDiscovery(stateDir string, logger *log.Logger) {
	if runtime.GOOS != "linux" {
		return
	}
	bmcMu.Lock()
	if bmcDiscovering {
		bmcMu.Unlock()
		return
	}
	bmcDiscovering = true
	bmcMu.Unlock()

	if stateDir != "" {
		if st, ok := loadIPMIState(stateDir); ok && st.HasBMC && st.BMC.IP != "" {
			bmcMu.Lock()
			cachedBMC = st.BMC
			bmcMu.Unlock()
		}
	}

	go func() {
		defer func() {
			bmcMu.Lock()
			bmcDiscovering = false
			bmcMu.Unlock()
		}()
		discoverLocalBMC(stateDir, logger)
	}()
}

// RefreshLocalBMC synchronously refreshes local IPMI LAN details if ipmitool is installed.
func RefreshLocalBMC() protocol.BMCInfo {
	if runtime.GOOS != "linux" {
		return protocol.BMCInfo{}
	}
	if _, err := exec.LookPath("ipmitool"); err != nil {
		return CachedLocalBMC()
	}
	if info, ok := probeLocalIPMI(); ok {
		bmcMu.Lock()
		cachedBMC = info
		bmcMu.Unlock()
		return info
	}
	return CachedLocalBMC()
}

func discoverLocalBMC(stateDir string, logger *log.Logger) {
	if logger == nil {
		logger = log.Default()
	}

	// Only probe local IPMI when ipmitool is already installed; never auto-install or remove OS packages.
	if _, lookErr := exec.LookPath("ipmitool"); lookErr != nil {
		return
	}

	// Load Linux IPMI kernel modules best-effort in case /dev/ipmi* is not yet bound.
	if !hasIPMIDevice() {
		for _, mod := range []string{"ipmi_devintf", "ipmi_si", "ipmi_ssif"} {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = exec.CommandContext(ctx, "modprobe", "-q", mod).Run()
			cancel()
		}
	}

	info, ok := probeLocalIPMI()
	if ok {
		bmcMu.Lock()
		cachedBMC = info
		bmcMu.Unlock()
		saveIPMIState(stateDir, ipmiProbeState{
			Checked: true,
			HasBMC:  true,
			BMC:     info,
		})
		logger.Printf("discovered local BMC via ipmitool: ip=%s mac=%s channel=%d", info.IP, info.MAC, info.Channel)
		return
	}

	saveIPMIState(stateDir, ipmiProbeState{
		Checked: true,
		HasBMC:  false,
	})
}

func hasIPMIDevice() bool {
	for _, dev := range []string{"/dev/ipmi0", "/dev/ipmi/0", "/dev/ipmidev/0"} {
		if _, err := os.Stat(dev); err == nil {
			return true
		}
	}
	return false
}

func probeLocalIPMI() (protocol.BMCInfo, bool) {
	ctxMC, cancelMC := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelMC()
	mcOut, err := exec.CommandContext(ctxMC, "ipmitool", "mc", "info").CombinedOutput()
	mcOK := err == nil && strings.Contains(string(mcOut), "Device ID")

	// Try default channel, plus common dedicated/shared channels (1, 8, 2, 3).
	for _, ch := range []int{0, 1, 8, 2, 3} {
		args := []string{"lan", "print"}
		if ch > 0 {
			args = append(args, strconv.Itoa(ch))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		out, err := exec.CommandContext(ctx, "ipmitool", args...).Output()
		cancel()
		if err != nil {
			continue
		}
		ip, mac := ParseIPMILanPrint(string(out))
		if ip != "" || mac != "" {
			return protocol.BMCInfo{
				IP:      ip,
				MAC:     mac,
				Channel: ch,
				Source:  "ipmitool",
			}, true
		}
	}

	if mcOK {
		return protocol.BMCInfo{Source: "ipmitool"}, true
	}
	return protocol.BMCInfo{}, false
}

// ParseIPMILanPrint extracts IPv4 address and MAC address from `ipmitool lan print` output.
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

func ipmiStatePath(stateDir string) string {
	if strings.TrimSpace(stateDir) == "" {
		return ""
	}
	return filepath.Join(stateDir, "ipmi_probe_state.json")
}

func loadIPMIState(stateDir string) (ipmiProbeState, bool) {
	p := ipmiStatePath(stateDir)
	if p == "" {
		return ipmiProbeState{}, false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return ipmiProbeState{}, false
	}
	var st ipmiProbeState
	if err := json.Unmarshal(raw, &st); err != nil {
		return ipmiProbeState{}, false
	}
	return st, true
}

func saveIPMIState(stateDir string, st ipmiProbeState) {
	p := ipmiStatePath(stateDir)
	if p == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(p), 0750)
	if raw, err := json.MarshalIndent(st, "", "  "); err == nil {
		_ = os.WriteFile(p, raw, 0600)
	}
}
