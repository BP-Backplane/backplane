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
}
