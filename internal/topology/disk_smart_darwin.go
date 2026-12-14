//go:build darwin && (amd64 || arm64)

package topology

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

var (
	darwinDiskSmartMu    sync.Mutex
	darwinDiskSmartCache struct {
		expires time.Time
		report  DiskManagementReport
	}
)

// CollectDiskManagement gathers APFS/filesystem partition mapping and physical disk S.M.A.R.T.
// health/metrics on macOS hosts using native `diskutil`/`system_profiler` plus optional `smartctl`.
func CollectDiskManagement(mounts []protocol.StoragePartition) DiskManagementReport {
	darwinDiskSmartMu.Lock()
	if time.Now().Before(darwinDiskSmartCache.expires) && len(darwinDiskSmartCache.report.PhysicalDisks) > 0 {
		cached := darwinDiskSmartCache.report
		darwinDiskSmartMu.Unlock()
		return cached
	}
	darwinDiskSmartMu.Unlock()

	var (
		listOut []byte
		spOut   []byte
		wg      sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		listOut, _ = runCmdWithTimeout(4*time.Second, "diskutil", "list", "physical")
	}()
	go func() {
		defer wg.Done()
		spOut, _ = runCmdWithTimeout(6*time.Second, "system_profiler", "SPNVMeDataType", "SPSerialATADataType", "SPUSBDataType", "-json")
	}()
	wg.Wait()

	physicalDisks := ParseDarwinPhysicalDiskList(string(listOut))
	spDrives := ParseDarwinSystemProfilerDrives(spOut)

	// Query diskutil info for physical disks AND mounted partition devices + APFS container whole disks.
	queryTargets := make(map[string]bool)
	for _, bsd := range physicalDisks {
		queryTargets[bsd] = true
	}
	for bsd := range spDrives {
		queryTargets[bsd] = true
	}
	for _, m := range mounts {
		devID := strings.TrimPrefix(strings.TrimSpace(m.Device), "/dev/")
		if devID == "" {
			continue
		}
		queryTargets[devID] = true
		if whole := DarwinBaseDiskName(devID); whole != "" {
			queryTargets[whole] = true
		}
	}

	diskInfos := make(map[string]DarwinDiskutilInfo, len(queryTargets))
	var infoMu sync.Mutex
	var infoWG sync.WaitGroup
	for target := range queryTargets {
		t := target
		infoWG.Add(1)
		go func() {
			defer infoWG.Done()
			out, err := runCmdWithTimeout(3*time.Second, "diskutil", "info", "/dev/"+t)
			if err != nil && len(out) == 0 {
				return
			}
			parsed := ParseDarwinDiskutilInfo(string(out))
			infoMu.Lock()
			diskInfos[t] = parsed
			infoMu.Unlock()
		}()
	}
	infoWG.Wait()

	smartctlBin := findDarwinSmartctlPath()
	allDisks := collectDarwinPhysicalDiskSet(physicalDisks, spDrives, diskInfos)
	smartctlRaw := make(map[string][]byte, len(allDisks))
	if smartctlBin != "" && len(allDisks) > 0 {
		var smartMu sync.Mutex
		var smartWG sync.WaitGroup
		for _, bsd := range allDisks {
			name := bsd
			smartWG.Add(1)
			go func() {
				defer smartWG.Done()
				raw := runDarwinSmartctl(smartctlBin, "/dev/"+name)
				if len(raw) > 0 {
					smartMu.Lock()
					smartctlRaw[name] = raw
					smartMu.Unlock()
				}
			}()
		}
		smartWG.Wait()
	}

	report := BuildDarwinDiskManagementReport(
		time.Now().UTC().Unix(),
		mounts,
		physicalDisks,
		spDrives,
		diskInfos,
		smartctlRaw,
		smartctlBin != "",
	)

	darwinDiskSmartMu.Lock()
	darwinDiskSmartCache.report = report
	darwinDiskSmartCache.expires = time.Now().Add(4 * time.Second)
	darwinDiskSmartMu.Unlock()
	return report
}

func findDarwinSmartctlPath() string {
	if p, err := exec.LookPath("smartctl"); err == nil {
		return p
	}
	// LaunchDaemons run with minimal PATH (/usr/bin:/bin:/usr/sbin:/sbin), missing Homebrew/MacPorts/Nix locations.
	candidates := []string{
		"/opt/homebrew/bin/smartctl",
		"/opt/homebrew/sbin/smartctl",
		"/usr/local/bin/smartctl",
		"/usr/local/sbin/smartctl",
		"/opt/local/bin/smartctl",
		"/opt/local/sbin/smartctl",
		"/run/current-system/sw/bin/smartctl",
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

func runDarwinSmartctl(binPath, devPath string) []byte {
	var fallback []byte
	for _, args := range [][]string{
		{"-x", "-j", devPath},
		{"-a", "-j", devPath},
	} {
		out, err := runCmdWithTimeout(5*time.Second, binPath, args...)
		trimmed := bytes.TrimSpace(out)
		if (err != nil && len(trimmed) == 0) || !bytes.HasPrefix(trimmed, []byte("{")) {
			continue
		}
		if detail, ok := ParseSmartctlJSON(trimmed, ""); ok {
			if len(detail.Attributes) > 0 {
				return trimmed
			}
			if len(fallback) == 0 {
				fallback = trimmed
			}
		}
	}
	return fallback
}
