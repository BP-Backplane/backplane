package agent

import (
	"context"
	"runtime"
	"testing"
)

func TestParseProcStatCPU(t *testing.T) {
	raw := `cpu  1000 50 500 8400 50 0 0 0 0 0
cpu0 500 25 250 4200 25 0 0 0 0 0
`
	st, ok := ParseProcStatCPU(raw)
	if !ok {
		t.Fatalf("expected cpu line parsed")
	}
	if st.total != 10000 || st.idle != 8450 {
		t.Fatalf("unexpected cpu counters: %+v", st)
	}
}

func TestParseProcDiskstatsAndBuildRates(t *testing.T) {
	raw0 := `   8       0 sda 100 0 2000 500 50 0 1000 200 0 400 700
   9       0 md0 80 0 1600 100 40 0 800 100 0 200 200
   7       0 loop0 1 0 2 0 0 0 0 0 0 0 0
`
	raw1 := `   8       0 sda 120 0 4048 700 60 0 3048 300 2 900 1000
   9       0 md0 90 0 2624 150 45 0 1824 150 0 450 300
`
	kinds := map[string]string{"sda": "disk", "md0": "raid"}
	d0 := ParseProcDiskstats(raw0, kinds)
	d1 := ParseProcDiskstats(raw1, kinds)
	if len(d0) != 2 || len(d1) != 2 {
		t.Fatalf("expected 2 allowed devs, got %d / %d", len(d0), len(d1))
	}

	readBps, writeBps, iops := sumPhysicalDiskRateDelta(d0, d1, kinds, 1.0)
	// Only sda (disk) counted in physical sum: (4048-2000)*512 = 1048576, writes = 1048576, iops = 20+10 = 30
	if readBps != 1048576 || writeBps != 1048576 || iops != 30 {
		t.Fatalf("unexpected physical disk sum: read=%d write=%d iops=%v", readBps, writeBps, iops)
	}

	stats := buildDiskIOStats(d0, d1, kinds, 1.0)
	if len(stats) != 2 {
		t.Fatalf("expected 2 stats, got %d", len(stats))
	}
	if stats[0].Name != "sda" || stats[0].UtilPct != 50.0 || stats[0].InFlight != 2 {
		t.Fatalf("unexpected sda stats: %+v", stats[0])
	}
}

func TestParseProcIOAndSSTinp(t *testing.T) {
	c, ok := ParseProcIO("rchar: 123\nwchar: 456\nread_bytes: 4096\nwrite_bytes: 8192\n")
	if !ok || c.readBytes != 4096 || c.writeBytes != 8192 {
		t.Fatalf("unexpected proc io: %+v ok=%v", c, ok)
	}

	ssOut := `ESTAB 0      0               100.69.1.1:52552            100.69.0.1:80    users:(("bp-agent",pid=3507349,fd=3))
	 cubic wscale:7,10 bytes_sent:1024 bytes_acked:1024 bytes_received:2048 segs_out:10
ESTAB 0      0               100.69.1.1:673              100.69.1.4:2049
	 cubic bytes_sent:5000 bytes_received:6000
`
	socks := ParseSSTinpOutput(ssOut)
	if len(socks) != 1 {
		t.Fatalf("expected 1 attributed socket, got %d (%+v)", len(socks), socks)
	}
	s, exists := socks["100.69.1.1:52552|100.69.0.1:80|3507349"]
	if !exists || s.pid != 3507349 || s.sent != 1024 || s.recv != 2048 {
		t.Fatalf("unexpected parsed socket: %+v exists=%v", s, exists)
	}
}

func TestParseProcPIDStatAndRealTimeCPU(t *testing.T) {
	// Comm contains spaces and parentheses to verify LastIndexByte(')') handling.
	statLine := "4242 (kworker/0:1 (events)) S 2 0 0 0 -1 69238880 0 0 0 0 150 50 0 0 20 0 1 0 98765 0 0"
	c, ok := ParseProcPIDStat(statLine)
	if !ok || c.ticks != 200 || c.startTime != 98765 {
		t.Fatalf("unexpected ParseProcPIDStat: %+v ok=%v", c, ok)
	}

	prev := map[int]rawProcCPUCounter{
		100: {ticks: 1000, startTime: 10},
		200: {ticks: 500, startTime: 20},
		300: {ticks: 500, startTime: 30}, // PID reused below
	}
	cur := map[int]rawProcCPUCounter{
		100: {ticks: 1100, startTime: 10}, // +100 ticks out of 400 total on 4 CPUs => 100.0% (1 full core)
		200: {ticks: 500, startTime: 20},  // +0 ticks => 0.0%
		300: {ticks: 900, startTime: 99},  // different startTime => skipped
	}
	pcts := ComputeProcessCPUPct(prev, cur, 400, 4)
	if pcts[100] != 100.0 {
		t.Fatalf("expected pid 100 = 100.0%%, got %v", pcts[100])
	}
	if pct, ok := pcts[200]; !ok || pct != 0.0 {
		t.Fatalf("expected pid 200 = 0.0%%, got %v ok=%v", pct, ok)
	}
	if _, ok := pcts[300]; ok {
		t.Fatalf("reused PID 300 must not produce a delta")
	}

	// Verify ss -tinp with header line is parsed cleanly without -H.
	withHeader := "State Recv-Q Send-Q Local Address:Port Peer Address:Port Process\n" +
		`ESTAB 0 0 10.0.0.1:443 10.0.0.2:50000 users:(("nginx",pid=777,fd=8))` + "\n" +
		"\t cubic bytes_sent:500 bytes_received:900\n"
	socks := ParseSSTinpOutput(withHeader)
	if len(socks) != 1 || socks["10.0.0.1:443|10.0.0.2:50000|777"].pid != 777 {
		t.Fatalf("expected ss -tinp with header parsed cleanly, got %+v", socks)
	}
}

func TestProcHelpersNonLinuxGuard(t *testing.T) {
	// The guard must be consistent with runtime.GOOS on every platform, and the
	// /proc-reading helpers must return zero values (never panic, never block)
	// when procfs is unavailable.
	if runtime.GOOS != "linux" {
		if procMetricsSupported() {
			t.Fatalf("procMetricsSupported must be false on %s", runtime.GOOS)
		}
		if runtime.GOOS != "darwin" {
			if rb, wb, io := CollectDiskThroughputDelta(); rb != 0 || wb != 0 || io != 0 {
				t.Fatalf("unsupported CollectDiskThroughputDelta must be zero: %d %d %v", rb, wb, io)
			}
		}
		if _, ok := readProcCPUStat(); ok {
			t.Fatalf("non-linux readProcCPUStat must fail")
		}
		if used, total, pct := readProcMemStats(); used != 0 || total != 0 || pct != 0 {
			t.Fatalf("non-linux readProcMemStats must be zero")
		}
		if devs := listMonitoredBlockDevices(); len(devs) != 0 {
			t.Fatalf("non-linux listMonitoredBlockDevices must be empty: %+v", devs)
		}
		if ioOut, cpuOut := scanAllProcStats(); ioOut != nil || cpuOut != nil {
			t.Fatalf("non-linux scanAllProcStats must be nil")
		}
		if u := lookupProcessCgroupUnit(1); u != "" {
			t.Fatalf("non-linux lookupProcessCgroupUnit must be empty: %q", u)
		}
		if snap := collectServicesSnapshot(context.Background()); snap["service_manager"] != "unsupported" ||
			snap["platform_supported"] != false {
			t.Fatalf("non-linux snapshot must report unsupported: %+v", snap)
		}
	}
}

func TestParseDarwinIORegDiskStatsAndDelta(t *testing.T) {
	raw0 := `+-o IOBlockStorageDriver  <class IOBlockStorageDriver, id 0x100000412>
    | {
    |   "Statistics" = {"Bytes (Write)"=1000000,"Bytes (Read)"=2000000,"Operations (Write)"=100,"Operations (Read)"=200}
    | }
    +-o APPLE SSD AP0512Q Media  <class IOMedia, id 0x100000413>
      | {
      |   "BSD Name" = "disk0"
      | }
+-o IOBlockStorageDriver  <class IOBlockStorageDriver, id 0x100000999>
    | {
    |   "Statistics" = {"Bytes (Write)"=0,"Bytes (Read)"=500000,"Operations (Write)"=0,"Operations (Read)"=10}
    |   "Physical Interconnect" = "Virtual Interface"
    | }
    +-o Apple Disk Image Media  <class IOMedia, id 0x10000099a>
      | {
      |   "BSD Name" = "disk5"
      | }
`
	raw1 := `+-o IOBlockStorageDriver  <class IOBlockStorageDriver, id 0x100000412>
    | {
    |   "Statistics" = {"Bytes (Write)"=3097152,"Bytes (Read)"=6194304,"Operations (Write)"=160,"Operations (Read)"=240}
    | }
    +-o APPLE SSD AP0512Q Media  <class IOMedia, id 0x100000413>
      | {
      |   "BSD Name" = "disk0"
      | }
`
	d0 := ParseDarwinIORegDiskStats(raw0)
	if len(d0) != 1 {
		t.Fatalf("expected 1 physical disk (virtual DMG filtered), got %d (%+v)", len(d0), d0)
	}
	d1 := ParseDarwinIORegDiskStats(raw1)
	rb, wb, iops := sumDarwinDiskRateDelta(d0, d1, 2.0)
	// Read delta = (6194304 - 2000000)/2 = 2097152; Write delta = (3097152 - 1000000)/2 = 1048576; IOPS = (40+60)/2 = 50
	if rb != 2097152 || wb != 1048576 || iops != 50 {
		t.Fatalf("unexpected darwin disk delta: read=%d write=%d iops=%v", rb, wb, iops)
	}
}
