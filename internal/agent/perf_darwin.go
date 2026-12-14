//go:build darwin

package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/hostinfo"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

type darwinPerfSamplerState struct {
	mu       sync.Mutex
	havePrev bool
	prevTime time.Time
	prev     darwinPerfRawSample
}

var darwinPerfSampler = &darwinPerfSamplerState{}

func runDarwinPerfCmd(ctx context.Context, timeout time.Duration, name string, args ...string) string {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		return ""
	}
	return string(out)
}

func takeDarwinPerfRawSample(ctx context.Context) darwinPerfRawSample {
	var (
		vmOut     string
		ioregOut  string
		tcpSumOut string
		ibOut     string
		wg        sync.WaitGroup
	)
	wg.Add(4)
	go func() {
		defer wg.Done()
		vmOut = runDarwinPerfCmd(ctx, 2*time.Second, "vm_stat")
	}()
	go func() {
		defer wg.Done()
		ioregOut = runDarwinPerfCmd(ctx, 3*time.Second, "ioreg", "-r", "-c", "IOBlockStorageDriver", "-w", "0")
	}()
	go func() {
		defer wg.Done()
		tcpSumOut = runDarwinPerfCmd(ctx, 2*time.Second, "netstat", "-s", "-p", "tcp")
	}()
	go func() {
		defer wg.Done()
		ibOut = runDarwinPerfCmd(ctx, 2*time.Second, "netstat", "-ibn")
	}()
	wg.Wait()

	vm, vmOK := hostinfo.ParseDarwinVMStat(vmOut, uint64(os.Getpagesize()))
	outSegs, retransSegs, tcpSumOK := ParseDarwinNetstatTCPSummary(tcpSumOut)
	rxErrs, txErrs, ifErrOK := ParseDarwinNetstatIBErrors(ibOut)

	return darwinPerfRawSample{
		vmStat:     vm,
		vmOK:       vmOK,
		disks:      ParseDarwinIORegDiskStats(ioregOut),
		outSegs:    outSegs,
		retransSeg: retransSegs,
		tcpSumOK:   tcpSumOK,
		rxErrs:     rxErrs,
		txErrs:     txErrs,
		ifErrOK:    ifErrOK,
	}
}

func collectDarwinPerfSnapshot(ctx context.Context) protocol.PerfSnapshot {
	darwinPerfSampler.mu.Lock()
	defer darwinPerfSampler.mu.Unlock()

	if !darwinPerfSampler.havePrev {
		darwinPerfSampler.prev = takeDarwinPerfRawSample(ctx)
		darwinPerfSampler.prevTime = time.Now()
		select {
		case <-time.After(perfInitInterval):
		case <-ctx.Done():
		}
		darwinPerfSampler.havePrev = true
	}

	var (
		topCPUOut    string
		memTotalOut  string
		swapUsageOut string
		tcpStateOut  string
		psOut        string
		cur          darwinPerfRawSample
		wg           sync.WaitGroup
	)
	wg.Add(6)
	go func() {
		defer wg.Done()
		topCPUOut = runDarwinPerfCmd(ctx, 4*time.Second, "top", "-l", "2", "-n", "0", "-s", "1")
	}()
	go func() {
		defer wg.Done()
		memTotalOut = runDarwinPerfCmd(ctx, 2*time.Second, "sysctl", "-n", "hw.memsize")
	}()
	go func() {
		defer wg.Done()
		swapUsageOut = runDarwinPerfCmd(ctx, 2*time.Second, "sysctl", "-n", "vm.swapusage")
	}()
	go func() {
		defer wg.Done()
		tcpStateOut = runDarwinPerfCmd(ctx, 3*time.Second, "netstat", "-an", "-p", "tcp")
	}()
	go func() {
		defer wg.Done()
		psOut = runDarwinPerfCmd(ctx, 3*time.Second, "ps", "-axo", "pid=,ppid=,state=,%cpu=,rss=,comm=")
	}()
	go func() {
		defer wg.Done()
		cur = takeDarwinPerfRawSample(ctx)
	}()
	wg.Wait()

	now := time.Now()
	dtSec := now.Sub(darwinPerfSampler.prevTime).Seconds()
	totalMem, _ := strconv.ParseUint(strings.TrimSpace(memTotalOut), 10, 64)

	snap := BuildDarwinPerfSnapshot(darwinPerfInput{
		CollectedAtUnix: now.Unix(),
		DtSec:           dtSec,
		TopCPUOut:       topCPUOut,
		TotalMemBytes:   totalMem,
		SwapUsageOut:    swapUsageOut,
		TCPStatesOut:    tcpStateOut,
		PSOut:           psOut,
		Prev:            darwinPerfSampler.prev,
		Cur:             cur,
	})

	darwinPerfSampler.prev = cur
	darwinPerfSampler.prevTime = now
	return snap
}

func handlePerfDeepSnapshot(ctx context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	if ctx.Err() != nil {
		return protocol.CommandResponse{OK: false, Error: "上下文已取消: " + ctx.Err().Error()}
	}
	snap := collectDarwinPerfSnapshot(ctx)
	var summary []string
	if snap.AggregateCPU != nil {
		summary = append(summary, fmt.Sprintf("整机CPU busy %.1f%%", snap.AggregateCPU.BusyPct))
	}
	summary = append(summary,
		fmt.Sprintf("磁盘 %d 块", len(snap.Disks)),
		fmt.Sprintf("阻塞进程 %d 个", len(snap.DStateProcesses)),
	)
	return protocol.CommandResponse{
		OK:     true,
		Output: "macOS 性能深度快照采集成功（" + strings.Join(summary, "，") + "）",
		Data:   map[string]any{"snapshot": snap},
	}
}
