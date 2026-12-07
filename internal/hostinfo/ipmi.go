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

// InitBMCDiscovery runs asynchronous local IPMI discovery (auto-installing ipmitool if absent,
// and uninstalling it if confirmed that the host has no BMC). Cached state prevents package churn.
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
	st, hasState := loadIPMIState(stateDir)

	_, lookErr := exec.LookPath("ipmitool")
	hasTool := lookErr == nil
	if hasState && st.Checked && !st.HasBMC && !hasTool && !hasIPMIDevice() {
		// Previously confirmed no BMC hardware and uninstalled ipmitool; do not churn apt/dnf.
		return
	}

	// Load Linux IPMI kernel modules best-effort in case /dev/ipmi0 is not yet bound.
	if !hasIPMIDevice() {
		for _, mod := range []string{"ipmi_devintf", "ipmi_si"} {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = exec.CommandContext(ctx, "modprobe", "-q", mod).Run()
			cancel()
		}
	}

	autoInstalledMgr := ""
	if !hasTool {
		mgr, ok := installIPMITool()
		if !ok {
			logger.Printf("ipmitool not installed and auto-install skipped/failed")
			return
		}
		autoInstalledMgr = mgr
		logger.Printf("auto-installed ipmitool via %s to probe local BMC", mgr)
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

	// Confirmed no local BMC responds via IPMI. Clean up auto-installed ipmitool.
	if autoInstalledMgr != "" {
		removeIPMITool(autoInstalledMgr)
		logger.Printf("confirmed no local BMC on host; uninstalled auto-installed ipmitool via %s", autoInstalledMgr)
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

	// Try default channel, plus common dedicated/shared channels (1, 8, 2).
	for _, ch := range []int{0, 1, 8, 2} {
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

func installIPMITool() (string, bool) {
	if _, err := exec.LookPath("apt-get"); err == nil {
		ctxUpd, cancelUpd := context.WithTimeout(context.Background(), 45*time.Second)
		cmdUpd := exec.CommandContext(ctxUpd, "apt-get", "update", "-qq")
		cmdUpd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
		_ = cmdUpd.Run()
		cancelUpd()

		ctxInst, cancelInst := context.WithTimeout(context.Background(), 60*time.Second)
		cmdInst := exec.CommandContext(ctxInst, "apt-get", "install", "-y", "-qq", "ipmitool")
		cmdInst.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
		err := cmdInst.Run()
		cancelInst()
		return "apt-get", err == nil
	}
	for _, mgr := range []string{"dnf", "yum"} {
		if _, err := exec.LookPath(mgr); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			err := exec.CommandContext(ctx, mgr, "install", "-y", "-q", "ipmitool").Run()
			cancel()
			return mgr, err == nil
		}
	}
	return "", false
}

func removeIPMITool(mgr string) {
	switch mgr {
	case "apt-get":
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "apt-get", "purge", "-y", "-qq", "ipmitool")
		cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
		_ = cmd.Run()
		ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel2()
		cmd2 := exec.CommandContext(ctx2, "apt-get", "autoremove", "-y", "-qq")
		cmd2.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
		_ = cmd2.Run()
	case "dnf", "yum":
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, mgr, "remove", "-y", "-q", "ipmitool").Run()
	}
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
