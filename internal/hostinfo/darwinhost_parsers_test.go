package hostinfo

import "testing"

// These tests cover parsers introduced for the macOS (darwin) platform file.
// All Parse* helpers are platform-neutral, so they run on any host OS,
// including Linux CI.

func TestParseSwVersSoftware(t *testing.T) {
	swVers := `ProductName:	macOS
ProductVersion:	14.4.1
BuildVersion:	23E224`
	if got := ParseSwVersSoftware(swVers); got != "14.4.1" {
		t.Fatalf("unexpected ProductVersion: %q", got)
	}
	if got := ParseSwVersSoftware("BuildVersion: 23E224\n"); got != "" {
		t.Fatalf("expected empty ProductVersion, got %q", got)
	}
}

func TestParseSwVersSoftwareCRLF(t *testing.T) {
	swVers := "ProductName:\tmacOS\r\nProductVersion:\t15.0\r\nBuildVersion:\t24A335\r\n"
	if got := ParseSwVersSoftware(swVers); got != "15.0" {
		t.Fatalf("unexpected ProductVersion with CRLF: %q", got)
	}
}

func TestParseSysctlHwModel(t *testing.T) {
	sysctl := `kern.ostype: Darwin
machdep.cpu.brand_string: Intel(R) Core(TM) i7-9750H CPU @ 2.60GHz
hw.model: MacBookPro15,2
hw.memsize: 17179869184`
	if got := ParseSysctlHwModel(sysctl); got != "MacBookPro15,2" {
		t.Fatalf("unexpected hw.model: %q", got)
	}
	if got := ParseSysctlHwModel("kernel.osrelease: 23.4.0\n"); got != "" {
		t.Fatalf("expected empty hw.model, got %q", got)
	}
}

func TestParseDarwinBoottime(t *testing.T) {
	boottime := `{ sec = 1716000000, usec = 123456 } Wed Jun 18 09:20:00 2025`
	sec, ok := ParseDarwinBoottime(boottime)
	if !ok || sec != 1716000000 {
		t.Fatalf("unexpected boottime parse: ok=%v sec=%d", ok, sec)
	}
	if _, ok := ParseDarwinBoottime("not a boottime"); ok {
		t.Fatal("expected parse failure for invalid boottime")
	}
	if _, ok := ParseDarwinBoottime("{ sec = abc, usec = 0 }"); ok {
		t.Fatal("expected parse failure for non-numeric sec")
	}
}

func TestParseMacSystemVersionPlist(t *testing.T) {
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>BuildProductVersion</key>
	<string>23E224</string>
	<key>ProductBrowserVersion</key>
	<string>10.0 (14.4.1)</string>
	<key>ProductVersion</key>
	<string>14.4.1</string>
	<key>ProductName</key>
	<string>macOS</string>
	<key>ProductUserVisibleVersion</key>
	<string>14.4.1</string>
</dict>
</plist>`
	name, ver := ParseMacSystemVersionPlist(plist)
	if name != "macOS" || ver != "14.4.1" {
		t.Fatalf("unexpected plist parse: name=%q ver=%q", name, ver)
	}

	// Empty/irrelevant content yields empty strings, never a wrong key's value.
	if name, ver := ParseMacSystemVersionPlist(""); name != "" || ver != "" {
		t.Fatalf("expected empty plist parse, got name=%q ver=%q", name, ver)
	}
	if name, ver := ParseMacSystemVersionPlist("<key>BuildVersion</key>\n<string>23E224</string>\n"); name != "" || ver != "" {
		t.Fatalf("expected empty for unrelated key, got name=%q ver=%q", name, ver)
	}
}

func TestParseDarwinCPUModel(t *testing.T) {
	appleSilicon := `hw.model: Mac14,6
machdep.cpu.brand_string: Apple M2 Max
`
	if got := ParseDarwinCPUModel(appleSilicon); got != "Apple M2 Max" {
		t.Fatalf("got %q, want Apple M2 Max", got)
	}
	fallbackOnly := "hw.model: MacBookPro15,2\n"
	if got := ParseDarwinCPUModel(fallbackOnly); got != "MacBookPro15,2" {
		t.Fatalf("got %q, want MacBookPro15,2", got)
	}
}

func TestParseDarwinLoadAvg(t *testing.T) {
	l1, l5, l15 := ParseDarwinLoadAvg("{ 2.45 2.18 1.97 }\n")
	if l1 != 2.45 || l5 != 2.18 || l15 != 1.97 {
		t.Fatalf("unexpected loadavg: %v %v %v", l1, l5, l15)
	}
	l1, l5, l15 = ParseDarwinLoadAvg("bad")
	if l1 != 0 || l5 != 0 || l15 != 0 {
		t.Fatalf("expected zeros for bad loadavg, got %v %v %v", l1, l5, l15)
	}
}

func TestParseDarwinVMStat(t *testing.T) {
	vmOut := `Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:                               100000.
Pages active:                             300000.
Pages inactive:                           250000.
Pages speculative:                         20000.
Pages throttled:                               0.
Pages wired down:                         150000.
Pages purgeable:                           30000.
"Translation faults":                   12345678.
Pages occupied by compressor:             100000.
`
	st, ok := ParseDarwinVMStat(vmOut, 4096)
	if !ok {
		t.Fatal("expected vm_stat parsed")
	}
	if st.PageSize != 16384 {
		t.Fatalf("expected 16384 header pagesize, got %d", st.PageSize)
	}
	total := uint64(16 * 1024 * 1024 * 1024)
	wantUsed := uint64(300000+150000+100000) * 16384
	if got := st.UsedBytes(total); got != wantUsed {
		t.Fatalf("UsedBytes = %d, want %d", got, wantUsed)
	}
	if _, ok := ParseDarwinVMStat("garbage", 0); ok {
		t.Fatal("expected parse failure for garbage vm_stat")
	}
}

func TestParseDarwinTopCPU(t *testing.T) {
	// First sample is boot cumulative; parser must take the second sample.
	topOut := `Processes: 412 total, 3 running, 409 sleeping, 2100 threads
2026/12/14 19:55:00
Load Avg: 2.15, 2.08, 1.96
CPU usage: 30.00% user, 20.00% sys, 50.00% idle

Processes: 412 total, 2 running, 410 sleeping, 2090 threads
2026/12/14 19:55:01
Load Avg: 2.12, 2.07, 1.96
CPU usage: 14.28% user, 6.12% sys, 79.59% idle
`
	pct, ok := ParseDarwinTopCPU(topOut)
	if !ok || pct != 20.4 {
		t.Fatalf("got pct=%v ok=%v, want 20.4 true", pct, ok)
	}
	if _, ok := ParseDarwinTopCPU("no cpu line"); ok {
		t.Fatal("expected ok=false when CPU usage line missing")
	}
}

func TestParseDarwinNetstatIBAndFilter(t *testing.T) {
	netstatOut := `Name  Mtu   Network       Address            Ipkts Ierrs     Ibytes    Opkts Oerrs     Obytes  Coll
lo0   16384 <Link#1>                        123456     0   12345678   123456     0   12345678     0
lo0   16384 ::1/128     ::1                 123456     -          -   123456     -          -     -
en0   1500  <Link#6>    a4:83:e7:11:22:33  9876543     0 8765432100  5432100     0 1234567890     0
en0   1500  192.168.1   192.168.1.50       9876543     -          -  5432100     -          -     -
awdl0 1500  <Link#8>    aa:bb:cc:dd:ee:ff     1000     0      50000     2000     0     100000     0
utun3 1380  <Link#15>                          500     0      25000      600     0      30000     0
`
	got := ParseDarwinNetstatIB(netstatOut)
	if len(got) != 4 {
		t.Fatalf("expected 4 link rows, got %d (%+v)", len(got), got)
	}
	if got["en0"] != [2]uint64{8765432100, 1234567890} {
		t.Fatalf("unexpected en0 counters: %+v", got["en0"])
	}
	if got["utun3"] != [2]uint64{25000, 30000} {
		t.Fatalf("unexpected 10-col utun3 counters: %+v", got["utun3"])
	}
	if !IsCountedDarwinNetInterface("en0") || !IsCountedDarwinNetInterface("en5") {
		t.Fatal("en0 and en5 must be counted")
	}
	for _, ignored := range []string{"lo0", "awdl0", "llw0", "anpi1", "bridge0", "utun3", "gif0", "stf0"} {
		if IsCountedDarwinNetInterface(ignored) {
			t.Fatalf("%s must be filtered", ignored)
		}
	}
}

func TestParseDarwinDfStorageAPFSDedupe(t *testing.T) {
	dfOut := `Filesystem     1024-blocks      Used Available Capacity  Mounted on
/dev/disk3s1s1   971350180  10732168 512345672     3%    /
devfs                  203       203         0   100%    /dev
/dev/disk3s6     971350180        20 512345672     1%    /System/Volumes/VM
/dev/disk3s2     971350180   6789012 512345672     2%    /System/Volumes/Preboot
/dev/disk3s4     971350180      1234 512345672     1%    /System/Volumes/Update
/dev/disk3s5     971350180 440123456 512345672    47%    /System/Volumes/Data
map auto_home            0         0         0   100%    /System/Volumes/Data/home
/dev/disk4s1     488378640 120000000 368378640    25%    /Volumes/My External SSD
/dev/disk5s1      50000000  10000000  40000000    20%    /Volumes/.timemachine/backup
`
	mountOut := `/dev/disk3s1s1 on / (apfs, sealed, local, read-only, journaled)
/dev/disk3s5 on /System/Volumes/Data (apfs, local, journaled, nobrowse)
/dev/disk4s1 on /Volumes/My External SSD (exfat, local, nodev, nosuid, noowners)
`
	fsTypes := ParseDarwinMountFSTypes(mountOut)
	total, used, parts := ParseDarwinDfStorage(dfOut, fsTypes)

	wantRootTotal := uint64(971350180) * 1024
	wantRootUsed := uint64(971350180-512345672) * 1024
	wantExtTotal := uint64(488378640) * 1024
	wantExtUsed := uint64(120000000) * 1024

	if len(parts) != 2 {
		t.Fatalf("expected 2 deduplicated partitions, got %d: %+v", len(parts), parts)
	}
	if total != wantRootTotal+wantExtTotal || used != wantRootUsed+wantExtUsed {
		t.Fatalf("total/used = (%d, %d), want (%d, %d)", total, used, wantRootTotal+wantExtTotal, wantRootUsed+wantExtUsed)
	}
	if parts[0].MountPoint != "/" || parts[0].FSType != "apfs" {
		t.Fatalf("unexpected root partition: %+v", parts[0])
	}
	if parts[1].MountPoint != "/Volumes/My External SSD" || parts[1].FSType != "exfat" {
		t.Fatalf("unexpected external partition: %+v", parts[1])
	}
}
