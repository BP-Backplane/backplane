package agent

import (
	"testing"

	"git.itouc.cn/Backplane/backplane/internal/hostinfo"
)

func TestParseDarwinSwapUsage(t *testing.T) {
	tot, used, free := ParseDarwinSwapUsage("total = 2048.00M  used = 512.00M  free = 1536.00M  (encrypted)")
	if tot != 2048*1024*1024 || used != 512*1024*1024 || free != 1536*1024*1024 {
		t.Fatalf("unexpected swap usage: total=%d used=%d free=%d", tot, used, free)
	}
}

func TestParseDarwinNetstatTCP(t *testing.T) {
	summary := `
tcp:
	125000 packets sent
		90000 data packets (12345678 bytes)
		45 data packets (4500 bytes) retransmitted
		5 keepalive probes sent
`
	outSegs, retrans, ok := ParseDarwinNetstatTCPSummary(summary)
	if !ok || outSegs != 125000 || retrans != 45 {
		t.Fatalf("unexpected tcp summary: out=%d retrans=%d ok=%v", outSegs, retrans, ok)
	}

	states := `
tcp4       0      0  192.168.1.10.22        192.168.1.50.54120     ESTABLISHED
tcp6       0      0  ::1.18080              ::1.50101              ESTABLISHED
tcp4       0      0  192.168.1.10.443       1.2.3.4.55555          TIME_WAIT
tcp4       0      0  192.168.1.10.8080      1.2.3.4.55556          CLOSE_WAIT
`
	est, tw, cw := ParseDarwinNetstatTCPStates(states)
	if est != 2 || tw != 1 || cw != 1 {
		t.Fatalf("unexpected tcp states: est=%d tw=%d cw=%d", est, tw, cw)
	}

	ibOut := `
Name       Mtu   Network       Address            Ipkts Ierrs     Ibytes    Opkts Oerrs     Obytes  Coll
lo0        16384 <Link#1>                        100000     0   10000000   100000     0   10000000     0
en0        1500  <Link#6>      aa:bb:cc:dd:ee:ff  50000     3   90000000    40000     1   60000000     0
`
	rxErr, txErr, errOK := ParseDarwinNetstatIBErrors(ibOut)
	if !errOK || rxErr != 3 || txErr != 1 {
		t.Fatalf("unexpected netstat ib errors: rx=%d tx=%d ok=%v", rxErr, txErr, errOK)
	}
}

func TestParseDarwinPSProcessesAndSnapshot(t *testing.T) {
	psRaw := `
  101     1 R     38.5  20480 /Applications/Xcode.app/Contents/MacOS/Xcode
  202     1 U      2.1  10240 /sbin/nfsd
  303   101 S     12.0  40960 /usr/local/bin/bp-agent
`
	running, blocked, dState, topCPU := ParseDarwinPSProcesses(psRaw)
	if running != 1 || blocked != 1 || len(dState) != 1 || dState[0].Pid != 202 || dState[0].State != "D" {
		t.Fatalf("unexpected ps states: running=%d blocked=%d dState=%+v", running, blocked, dState)
	}
	if len(topCPU) != 3 || topCPU[0].Pid != 101 || topCPU[0].RSSBytes != 20480*1024 {
		t.Fatalf("unexpected top cpu: %+v", topCPU)
	}

	prevVM, _ := hostinfo.ParseDarwinVMStat("Mach Virtual Memory Statistics: (page size of 16384 bytes)\nPages free: 10000.\nPages active: 20000.\nPages wired down: 5000.\nSwapins: 100.\nSwapouts: 10.\n", 16384)
	curVM, ok := hostinfo.ParseDarwinVMStat("Mach Virtual Memory Statistics: (page size of 16384 bytes)\nPages free: 9000.\nPages active: 22000.\nPages wired down: 5000.\nSwapins: 110.\nSwapouts: 14.\n", 16384)

	snap := BuildDarwinPerfSnapshot(darwinPerfInput{
		CollectedAtUnix: 1796900000,
		DtSec:           2.0,
		TopCPUOut:       "CPU usage: 18.5% user, 6.5% sys, 75.0% idle",
		TotalMemBytes:   16 * 1024 * 1024 * 1024,
		SwapUsageOut:    "total = 1024.00M  used = 256.00M  free = 768.00M",
		TCPStatesOut:    "tcp4 0 0 127.0.0.1.80 127.0.0.1.12345 ESTABLISHED",
		PSOut:           psRaw,
		Prev: darwinPerfRawSample{
			vmStat:     prevVM,
			vmOK:       ok,
			disks:      map[string]darwinDiskByteCounter{"disk0": {bytesRead: 1000, bytesWrite: 2000, opsRead: 10, opsWrite: 10, nsRead: 5_000_000, nsWrite: 5_000_000}},
			outSegs:    1000,
			retransSeg: 10,
			tcpSumOK:   true,
			rxErrs:     1,
			txErrs:     0,
			ifErrOK:    true,
		},
		Cur: darwinPerfRawSample{
			vmStat:     curVM,
			vmOK:       ok,
			disks:      map[string]darwinDiskByteCounter{"disk0": {bytesRead: 5000, bytesWrite: 10000, opsRead: 20, opsWrite: 20, nsRead: 25_000_000, nsWrite: 25_000_000}},
			outSegs:    2000,
			retransSeg: 20,
			tcpSumOK:   true,
			rxErrs:     3,
			txErrs:     2,
			ifErrOK:    true,
		},
	})

	if !snap.PlatformSupported || snap.AggregateCPU == nil || snap.AggregateCPU.BusyPct != 25.0 {
		t.Fatalf("unexpected aggregate CPU: %+v", snap.AggregateCPU)
	}
	if snap.MemoryPressure == nil || snap.MemoryPressure.PswpinPerSec != 5.0 || snap.MemoryPressure.PswpoutPerSec != 2.0 {
		t.Fatalf("unexpected memory pressure: %+v", snap.MemoryPressure)
	}
	if snap.NetworkPerf == nil || snap.NetworkPerf.RetransPct != 1.0 || snap.NetworkPerf.TcpEstablished != 1 {
		t.Fatalf("unexpected network perf: %+v", snap.NetworkPerf)
	}
	if len(snap.Disks) != 1 || snap.Disks[0].ReadBps != 2000 || snap.Disks[0].AwaitMs != 2.0 {
		t.Fatalf("unexpected darwin perf disks: %+v", snap.Disks)
	}
	if snap.PSI.Available || snap.Softirqs != nil {
		t.Fatalf("expected Linux-only PSI/Softirqs to stay unavailable/nil")
	}
}
