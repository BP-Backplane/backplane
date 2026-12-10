package hostinfo

import (
	"net"
	"testing"
)

// Table-driven corner-case tests for the platform-neutral parsers and
// interface classifiers in hostinfo.go / ipmi.go. They run on any host OS.

func TestIsIgnoredInterface(t *testing.T) {
	ignored := []string{
		"docker0", "veth1234@if5", "tap0", "fwbr0", "fwpr0", "fwln0",
		"vxlan0", "virbr0", "cni0", "flannel.1", "cali1a2b3c", "weave.0",
		"podman0", "kube-ipvs0",
	}
	for _, name := range ignored {
		if !isIgnoredInterface(name) {
			t.Errorf("expected %q to be ignored", name)
		}
	}
	kept := []string{"eth0", "enp3s0", "wlp2s0", "wlP1p1s0", "eno1", "lo", ""}
	for _, name := range kept {
		if isIgnoredInterface(name) {
			t.Errorf("expected %q not to be ignored", name)
		}
	}
}

func TestIsTunnelInterface(t *testing.T) {
	tunnels := []string{"meta", "Meta", "tun0", "utun3", "TUN0", "wg0", "tailscale0", "ztabc", "vpst0"}
	for _, name := range tunnels {
		if !isTunnelInterface(name) {
			t.Errorf("expected %q to be a tunnel interface", name)
		}
	}
	regular := []string{"eth0", "lo", "", "docker0", "tap0", "br0"}
	for _, name := range regular {
		if isTunnelInterface(name) {
			t.Errorf("expected %q not to be a tunnel interface", name)
		}
	}
}

func TestIsBenchmarkNet(t *testing.T) {
	tests := []struct {
		ip   string
		want bool
	}{
		{"198.18.0.1", true},
		{"198.19.255.254", true},
		{"::ffff:198.18.0.1", true}, // IPv4-mapped
		{"198.17.255.254", false},
		{"198.20.0.1", false},
		{"199.18.0.1", false},
		{"10.0.0.1", false},
		{"fe80::1", false},
	}
	for _, tt := range tests {
		if got := isBenchmarkNet(net.ParseIP(tt.ip)); got != tt.want {
			t.Errorf("isBenchmarkNet(%q) = %v, want %v", tt.ip, got, tt.want)
		}
	}
	if isBenchmarkNet(nil) {
		t.Error("isBenchmarkNet(nil) = true, want false")
	}
}

func TestIsCountedNetInterface(t *testing.T) {
	// Empty name and loopback are never counted, regardless of the phys map.
	for _, phys := range []map[string]bool{nil, {}, {"eno1": true}} {
		if IsCountedNetInterface("", phys) || IsCountedNetInterface("lo", phys) {
			t.Errorf("expected lo/empty to be uncounted with phys map %+v", phys)
		}
	}

	// With a physical interface map, only mapped entries count.
	phys := map[string]bool{"eno1": true, "eno2": true}
	if !IsCountedNetInterface("eno1", phys) || !IsCountedNetInterface("eno2", phys) {
		t.Error("expected mapped physical interfaces to count")
	}
	for _, name := range []string{"eno3", "br0", "vmbr0", "docker0", "tun0"} {
		if IsCountedNetInterface(name, phys) {
			t.Errorf("expected %q uncounted when phys map is present", name)
		}
	}

	// Without a phys map, virtual/tunnel/bridge interfaces are filtered by name.
	counted := []string{"eth0", "enp0s3", "wlp2s0"}
	for _, name := range counted {
		if !IsCountedNetInterface(name, nil) {
			t.Errorf("expected %q to count without phys map", name)
		}
	}
	uncounted := []string{
		"docker0", "veth1", "tap0", "br0", "vmbr0", "br-lan",
		"tun0", "utun1", "wg0", "tailscale0", "meta",
		"kube-ipvs0", "cni0", "flannel.1",
	}
	for _, name := range uncounted {
		if IsCountedNetInterface(name, nil) {
			t.Errorf("expected %q uncounted without phys map", name)
		}
	}
}

func TestParseOSReleasePrettyCorners(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"double quoted", `PRETTY_NAME="Ubuntu 24.04.1 LTS"` + "\n", "Ubuntu 24.04.1 LTS"},
		{"single quoted", `PRETTY_NAME='Alpine Linux v3.20'` + "\n", "Alpine Linux v3.20"},
		{"unquoted", "PRETTY_NAME=Fedora Linux 40 (Workstation Edition)\n", "Fedora Linux 40 (Workstation Edition)"},
		{"indented", "  PRETTY_NAME=\"Debian GNU/Linux 12\"\n", "Debian GNU/Linux 12"},
		{"empty value", "PRETTY_NAME=\n", ""},
		{"missing key", "NAME=\"Debian GNU/Linux\"\nVERSION_ID=\"13\"\n", ""},
		{"empty content", "", ""},
		{"only other keys", "ID=debian\nBUILD_ID=20240101\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseOSReleasePretty(tt.content); got != tt.want {
				t.Errorf("ParseOSReleasePretty() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseCPUModelCorners(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"proc cpuinfo", "model name\t: Intel(R) Core(TM) i7-9750H CPU @ 2.60GHz\n", "Intel(R) Core(TM) i7-9750H CPU @ 2.60GHz"},
		{"lscpu Model name", "Model name:                           Kunpeng-920\n", "Kunpeng-920"},
		{"BIOS Model name", "BIOS Model name: AMD Ryzen 9 5950X 16-Core Processor\n", "AMD Ryzen 9 5950X 16-Core Processor"},
		{"dash placeholder skipped", "model name\t: -\nmodel name\t: Real Model Here\n", "Real Model Here"},
		{"empty value skipped", "model name\t: \nmodel name\t: Second Model\n", "Second Model"},
		{"missing colon skipped", "model name Intelfoo\n", ""},
		{"no match", "processor\t: 0\nvendor_id\t: GenuineIntel\n", ""},
		{"empty content", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseCPUModel(tt.content); got != tt.want {
				t.Errorf("ParseCPUModel() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseSysctlHwModelCorners(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"space before colon", "hw.model : Macmini9,1\n", "Macmini9,1"},
		{"empty value", "hw.model:\nhw.memsize: 17179869184\n", ""},
		{"similar key ignored", "hw.machine: arm64\nhw.cpufrequency: 0\n", ""},
		{"empty content", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseSysctlHwModel(tt.content); got != tt.want {
				t.Errorf("ParseSysctlHwModel() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseSwVersSoftwareCorners(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"tab separated", "ProductName:\tmacOS\nProductVersion:\t15.1\n", "15.1"},
		{"empty value", "ProductVersion:\t\nBuildVersion:\t24B89\n", ""},
		{"only build version", "ProductName:\tmacOS\nBuildVersion:\t23E224\n", ""},
		{"empty content", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseSwVersSoftware(tt.content); got != tt.want {
				t.Errorf("ParseSwVersSoftware() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseWindowsOSVersionCorners(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"trailing spaces", "Caption                                   Version          \r\nMicrosoft Windows 11 Pro  10.0.22631  \r\n", "10.0.22631"},
		{"compact columns", "Caption Version\r\nWin11 23H2\r\n", "23H2"},
		{"single field row", "Caption\r\nShort\r\n", ""},
		{"header only", "Caption Version\r\n\r\n", ""},
		{"empty content", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseWindowsOSVersion(tt.content); got != tt.want {
				t.Errorf("ParseWindowsOSVersion() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseWindowsNumericCorners(t *testing.T) {
	uptimeTests := []struct {
		content string
		want    uint64
	}{
		{"  42  \n", 42},
		{"0\n", 0},
		{"-1\n", 0},
		{"12.5\n", 0},
		{"abc\n", 0},
		{"\n", 0},
		{"18446744073709551615\n", 18446744073709551615},
		{"99999999999999999999\n", 0}, // overflow
	}
	for _, tt := range uptimeTests {
		if got := ParseWindowsUptimeSec(tt.content); got != tt.want {
			t.Errorf("ParseWindowsUptimeSec(%q) = %d, want %d", tt.content, got, tt.want)
		}
		if got := ParseWindowsMemUsedBytes(tt.content); got != tt.want {
			t.Errorf("ParseWindowsMemUsedBytes(%q) = %d, want %d", tt.content, got, tt.want)
		}
	}
}

func TestParseWinRegProductNameCorners(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"lowercase key and type", "    productname    reg_sz    Windows 10 Pro\n", "Windows 10 Pro"},
		{"key with colon suffix", "ProductName: REG_SZ    Windows 11 Pro\n", "Windows 11 Pro"},
		{"missing reg marker", "    ProductName    Windows Server 2019\n", "Windows Server 2019"},
		{"displayversion", "    DisplayVersion    REG_SZ    24H2\n", "24H2"},
		{"value with many spaces", "    ProductName    REG_SZ    Windows 11 Pro N 23H2\n", "Windows 11 Pro N 23H2"},
		{"key only", "    ProductName\n", ""},
		{"other key", "    CurrentBuild    REG_DWORD    0x6df\n", ""},
		{"empty content", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseWinRegProductName(tt.content); got != tt.want {
				t.Errorf("ParseWinRegProductName() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseIPMILanPrintCorners(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantIP  string
		wantMAC string
	}{
		{
			"ipv6 rejected",
			"IP Address              : fe80::1\nMAC Address             : 7c:83:34:a0:34:c1\n",
			"", "7c:83:34:a0:34:c1",
		},
		{
			"invalid ipv4 rejected",
			"IP Address              : 999.1.1.1\n",
			"", "",
		},
		{
			"unspecified rejected",
			"IP Address              : 0.0.0.0\n",
			"", "",
		},
		{
			"first valid wins over later unspecified",
			"IP Address              : 10.0.0.1\nIP Address              : 0.0.0.0\n",
			"10.0.0.1", "",
		},
		{
			"uppercase mac normalized",
			"MAC Address             : 7C:83:34:A0:34:C1\n",
			"", "7c:83:34:a0:34:c1",
		},
		{
			// Go's ParseMAC treats hyphens and colons as interchangeable separators.
			"dash separated mac normalized",
			"MAC Address             : 7C-83-34-A0-34-C1\n",
			"", "7c:83:34:a0:34:c1",
		},
		{
			"malformed mac rejected",
			"MAC Address             : 11:22:33:44:55:66:77\n",
			"", "",
		},
		{
			"empty mac field",
			"MAC Address             :\n",
			"", "",
		},
		{
			"lines without colon ignored",
			"Get Channel Access   \nIP Address : 172.16.0.10\n",
			"172.16.0.10", "",
		},
		{
			"empty content",
			"", "", "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ip, mac := ParseIPMILanPrint(tt.content)
			if ip != tt.wantIP || mac != tt.wantMAC {
				t.Errorf("ParseIPMILanPrint() = (%q, %q), want (%q, %q)", ip, mac, tt.wantIP, tt.wantMAC)
			}
		})
	}
}

func TestParseMemInfoCorners(t *testing.T) {
	kb := uint64(1024)
	tests := []struct {
		name     string
		content  string
		wantTot  uint64
		wantUsed uint64
	}{
		{
			"available wins over free",
			"MemTotal: 4096000 kB\nMemFree: 3000000 kB\nMemAvailable: 1000000 kB\n",
			4096000 * kb, 3096000 * kb,
		},
		{
			"falls back to free without available",
			"MemTotal: 8192000 kB\nMemFree: 2048000 kB\n",
			8192000 * kb, 6144000 * kb,
		},
		{
			"available above total yields zero used",
			"MemTotal: 1000 kB\nMemAvailable: 2000 kB\n",
			1000 * kb, 0,
		},
		{
			"available equal to total",
			"MemTotal: 500 kB\nMemAvailable: 500 kB\n",
			500 * kb, 0,
		},
		{
			"key without colon",
			"MemTotal 2048 kB\nMemAvailable 1024 kB\n",
			2048 * kb, 1024 * kb,
		},
		{
			"non numeric values ignored",
			"MemTotal: abc kB\nMemAvailable: xyz kB\n",
			0, 0,
		},
		{
			"empty content",
			"",
			0, 0,
		},
		{
			"unrelated lines ignored",
			"SwapTotal: 0 kB\nSwapFree: 0 kB\nDirty: 12 kB\n",
			0, 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			total, used := ParseMemInfo(tt.content)
			if total != tt.wantTot || used != tt.wantUsed {
				t.Errorf("ParseMemInfo() = (%d, %d), want (%d, %d)", total, used, tt.wantTot, tt.wantUsed)
			}
		})
	}
}

func TestParseUptimeCorners(t *testing.T) {
	tests := []struct {
		content string
		want    uint64
	}{
		{"3600.50 28000.10\n", 3600},
		{"123\n", 123},
		{"0.9 0\n", 0},
		{"-0.5 0\n", 0},
		{"abc 1.0\n", 0},
		{"\n", 0},
		{"", 0},
	}
	for _, tt := range tests {
		if got := ParseUptime(tt.content); got != tt.want {
			t.Errorf("ParseUptime(%q) = %d, want %d", tt.content, got, tt.want)
		}
	}
}

func TestParseLoadAvgCorners(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantL1  float64
		wantL5  float64
		wantL15 float64
	}{
		{"full line", "1.00 0.50 0.25 1/234 5678\n", 1.00, 0.50, 0.25},
		{"extra fields", "0.1 0.2 0.3 0.4 0.5\n", 0.1, 0.2, 0.3},
		{"too few fields", "0.5 1.0\n", 0, 0, 0},
		{"empty", "", 0, 0, 0},
		{"non numeric", "a b c\n", 0, 0, 0},
		{"negative values parsed as-is", "-0.5 -1.0 -2.5\n", -0.5, -1.0, -2.5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l1, l5, l15 := ParseLoadAvg(tt.content)
			if l1 != tt.wantL1 || l5 != tt.wantL5 || l15 != tt.wantL15 {
				t.Errorf("ParseLoadAvg(%q) = (%v, %v, %v), want (%v, %v, %v)",
					tt.content, l1, l5, l15, tt.wantL1, tt.wantL5, tt.wantL15)
			}
		})
	}
}

func TestParseDarwinBoottimeCorners(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    uint64
		wantOK  bool
	}{
		{"standard", "{ sec = 1716000000, usec = 123456 } Wed Jun 18 09:20:00 2025", 1716000000, true},
		{"ends at closing brace", "kern.boottime = { sec = 42}", 42, true},
		{"ends at end of string", "sec = 99", 99, true},
		{"comma terminated", "sec = 999999, usec = 1", 999999, true},
		{"negative rejected", "sec = -5", 0, false},
		{"float rejected", "sec = 1.5", 0, false},
		{"no sec field", "kern.boottime: Mon Jun  2 00:00:00 2025", 0, false},
		{"empty content", "", 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sec, ok := ParseDarwinBoottime(tt.content)
			if sec != tt.want || ok != tt.wantOK {
				t.Errorf("ParseDarwinBoottime() = (%d, %v), want (%d, %v)", sec, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestParseProcStatCPUCorners(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantTot uint64
		wantId  uint64
		wantOK  bool
	}{
		{
			"skips non numeric fields",
			"cpu  100 x 200 8000 100\n",
			8400, 8100, true, // 100+200+8000+100; idle = 8000 + 100
		},
		{
			"all ten columns",
			"cpu  1 2 3 4 5 6 7 8 9 10\n",
			55, 9, true, // idle = col4 + col5 = 4 + 5
		},
		{
			"all zeros not ok",
			"cpu  0 0 0 0 0 0 0 0 0 0\n",
			0, 0, false,
		},
		{
			"per-cpu lines ignored",
			"cpu0 5 5 5 5 5\nintr 123\nctxt 456\n",
			0, 0, false,
		},
		{
			"cpu line too short",
			"cpu 1 2 3\n",
			0, 0, false,
		},
		{
			"empty content",
			"",
			0, 0, false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			total, idle, ok := ParseProcStatCPU(tt.content)
			if total != tt.wantTot || idle != tt.wantId || ok != tt.wantOK {
				t.Errorf("ParseProcStatCPU() = (%d, %d, %v), want (%d, %d, %v)",
					total, idle, ok, tt.wantTot, tt.wantId, tt.wantOK)
			}
		})
	}
}

func TestParseProcNetDevCorners(t *testing.T) {
	validLine := "    eth0: 100 1 2 3 4 5 6 7 200 1 2 3 4 5 6 7"
	got := ParseProcNetDev(validLine)
	if pair, ok := got["eth0"]; !ok || pair != [2]uint64{100, 200} {
		t.Fatalf("unexpected parse of valid line: %+v", got)
	}

	tests := []struct {
		name    string
		content string
		iface   string
		want    [2]uint64
	}{
		{"iface with leading spaces", "  eth1 : 1 1 1 1 1 1 1 1 9 1 2 3 4 5 6 7", "eth1", [2]uint64{1, 9}},
		{"no fields", "eth2:", "eth2", [2]uint64{}},
		{"too few fields", "eth3: 1 2 3", "eth3", [2]uint64{}},
		{"non numeric counters", "eth4: aa bb cc dd ee ff gg hh ii jj", "eth4", [2]uint64{}},
		{"no colon", "eth5 1 2 3 4 5 6 7 8 9", "eth5", [2]uint64{}},
		{"header lines", "Inter-|   Receive                                                |  Transmit\n", "eth6", [2]uint64{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed := ParseProcNetDev(tt.content)
			if pair, ok := parsed[tt.iface]; ok && pair != tt.want {
				t.Errorf("ParseProcNetDev()[%q] = %v, want absent or %v", tt.iface, pair, tt.want)
			}
			if tt.want == ([2]uint64{}) {
				if _, ok := parsed[tt.iface]; ok {
					t.Errorf("expected %q absent, got %v", tt.iface, parsed[tt.iface])
				}
			}
		})
	}

	// Duplicate interface names: last line wins.
	dup := ParseProcNetDev("eth0: 1 1 1 1 1 1 1 1 1 1 1 1 1 1 1 1\neth0: 5 1 1 1 1 1 1 1 6 1 1 1 1 1 1 1\n")
	if pair := dup["eth0"]; pair != ([2]uint64{5, 6}) {
		t.Errorf("expected last duplicate line to win, got %v", pair)
	}

	if parsed := ParseProcNetDev(""); len(parsed) != 0 {
		t.Errorf("expected empty map for empty content, got %+v", parsed)
	}
}

func TestParseProcMountsCorners(t *testing.T) {
	content := `/dev/sda1 / ext4 rw,relatime 0 0
/dev/loop0 /mnt/loop ext4 rw 0 0
/dev/loop1 /snap/core squashfs ro 0 0
/dev/fuse /dev/fuse fuse rw 0 0
fuse.gvfsd-fuse /run/user/1000/gvfs fuse.gvfsd-fuse rw 0 0
tmpfs /run tmpfs rw 0 0
devtmpfs /dev devtmpfs rw 0 0
efivarfs /sys/firmware/efi/efivarfs efivarfs rw 0 0
cgroup2 /sys/fs/cgroup cgroup2 rw 0 0
overlay /var/lib/docker/overlay2/x/merged overlay rw 0 0
/dev/sr0 /media/cdrom iso9660 ro 0 0
192.168.1.1:/export /mnt/nfs nfs rw 0 0
//share /mnt/smb smb3 rw 0 0
/dev/sdb1 /mnt/My\040Disk ext4 rw 0 0
/dev/sdc1 /mnt/a\134b ext4 rw 0 0
pool/data /mnt/pool zfs rw 0 0
pool/second /mnt/pool2 zfs rw 0 0
tank/data /mnt/tank zfs rw 0 0
/dev/sda1 /same/dev/dup ext4 rw 0 0
/dev/sda1`
	got := ParseProcMounts(content)
	want := []MountEntry{
		{Device: "/dev/sda1", MountPoint: "/", FSType: "ext4"},
		{Device: "/dev/sdb1", MountPoint: "/mnt/My Disk", FSType: "ext4"},
		{Device: "/dev/sdc1", MountPoint: `/mnt/a\b`, FSType: "ext4"},
		{Device: "pool/data", MountPoint: "/mnt/pool", FSType: "zfs"},
		{Device: "tank/data", MountPoint: "/mnt/tank", FSType: "zfs"},
	}
	if len(got) != len(want) {
		t.Fatalf("ParseProcMounts() returned %d entries, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	if parsed := ParseProcMounts(""); len(parsed) != 0 {
		t.Errorf("expected empty result for empty content, got %+v", parsed)
	}
	if parsed := ParseProcMounts("short line\n/dev/x\n"); len(parsed) != 0 {
		t.Errorf("expected empty result for short lines, got %+v", parsed)
	}
}

func TestUnescapeProcMountField(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{`/mnt/My\040Disk`, "/mnt/My Disk"},
		{`/mnt/a\011b`, "/mnt/a\tb"},
		{`/mnt/a\012b`, "/mnt/a\nb"},
		{`/mnt/a\134b`, `/mnt/a\b`},
		{`/mnt/plain`, "/mnt/plain"},
		{``, ``},
	}
	for _, tt := range tests {
		if got := unescapeProcMountField(tt.in); got != tt.want {
			t.Errorf("unescapeProcMountField(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
