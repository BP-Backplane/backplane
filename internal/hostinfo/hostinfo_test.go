package hostinfo

import "testing"

func TestParsers(t *testing.T) {
	osRelease := `PRETTY_NAME="Debian GNU/Linux 13 (trixie)"
NAME="Debian GNU/Linux"
VERSION_ID="13"`
	if got := ParseOSReleasePretty(osRelease); got != "Debian GNU/Linux 13 (trixie)" {
		t.Fatalf("unexpected PRETTY_NAME: %q", got)
	}

	cpuinfo := `processor	: 0
vendor_id	: GenuineIntel
model name	: Intel(R) Xeon(R) Platinum 8259CL CPU @ 2.50GHz
stepping	: 7`
	if got := ParseCPUModel(cpuinfo); got != "Intel(R) Xeon(R) Platinum 8259CL CPU @ 2.50GHz" {
		t.Fatalf("unexpected CPUModel: %q", got)
	}
	lscpuArm := `Architecture:                         aarch64
Model name:                           Kunpeng-920`
	if got := ParseCPUModel(lscpuArm); got != "Kunpeng-920" {
		t.Fatalf("unexpected ARM64 lscpu CPUModel: %q", got)
	}

	meminfo := `MemTotal:       16384000 kB
MemFree:         2000000 kB
MemAvailable:   12384000 kB`
	total, used := ParseMemInfo(meminfo)
	if total != 16384000*1024 || used != 4000000*1024 {
		t.Fatalf("unexpected meminfo: total=%d used=%d", total, used)
	}

	if up := ParseUptime("123456.78 987654.32\n"); up != 123456 {
		t.Fatalf("unexpected uptime: %d", up)
	}

	l1, l5, l15 := ParseLoadAvg("0.45 1.20 2.05 2/512 9876\n")
	if l1 != 0.45 || l5 != 1.20 || l15 != 2.05 {
		t.Fatalf("unexpected loadavg: %v %v %v", l1, l5, l15)
	}

	stat1 := "cpu  1000 0 200 8000 100 0 0 0 0 0\ncpu0 500 0 100 4000 50 0 0 0 0 0\n"
	tot, idle, ok := ParseProcStatCPU(stat1)
	if !ok || tot != 9300 || idle != 8100 {
		t.Fatalf("unexpected proc/stat parse: ok=%v tot=%d idle=%d", ok, tot, idle)
	}

	netDev := `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 12345 10 0 0 0 0 0 0 12345 10 0 0 0 0 0 0
eno1: 500000 100 0 0 0 0 0 0 250000 80 0 0 0 0 0 0
vmbr0: 500000 100 0 0 0 0 0 0 250000 80 0 0 0 0 0 0`
	devs := ParseProcNetDev(netDev)
	if devs["eno1"][0] != 500000 || devs["eno1"][1] != 250000 {
		t.Fatalf("unexpected proc/net/dev parse: %+v", devs)
	}
	phys := map[string]bool{"eno1": true}
	if !IsCountedNetInterface("eno1", phys) || IsCountedNetInterface("vmbr0", phys) || IsCountedNetInterface("lo", phys) {
		t.Fatalf("unexpected interface filter with phys map")
	}

	mounts := `/dev/mapper/pve-root / ext4 rw,relatime 0 0
/dev/md1 /mnt/srv xfs rw,relatime 0 0
/dev/md1 /mnt/srv-bind xfs rw,relatime 0 0
100.69.1.7:/mnt/srv /mnt/pve/hdd0 nfs4 rw,relatime 0 0
/dev/fuse /etc/pve fuse rw,nosuid 0 0
overlay /var/lib/docker/overlay2/abc/merged overlay rw 0 0`
	parsedMounts := ParseProcMounts(mounts)
	if len(parsedMounts) != 2 || parsedMounts[0].Device != "/dev/mapper/pve-root" || parsedMounts[1].Device != "/dev/md1" {
		t.Fatalf("unexpected parsed mounts: %+v", parsedMounts)
	}
}
