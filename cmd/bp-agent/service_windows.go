//go:build windows

// Windows 真机验证清单（本环境无 Windows，以下项需真机复核）：
//  1. 非 SCM 直接拉起：bp-agent.exe -service
//     预期：log 输出 "not started by the SCM (...code=87.../1062)"，回退前台模式，
//     日志注明真实错误码（Go runtime 提前消费 SCM 候选标志，87 与 1062 均可能）。
//  2. 安装并启动服务：bp-agent.exe -install-service && sc start bp-agent
//     预期：不出现 Error 1053（serviceMain 立即报告 SERVICE_RUNNING），
//     sc query bp-agent 显示 RUNNING。
//  3. 停止服务：sc stop bp-agent（以及系统 shutdown 事件）
//     预期：干净停止，日志 "service control dispatcher finished"，状态 STOPPED。
//  4. 核对故障自愈：sc qfailure bp-agent（sc qc 不显示恢复动作）
//     预期：ACTIONS 为 restart/5000 restart/5000（空第三段表示放弃），
//     RESET FAILURE COUNT 60000ms；sc failure 安装后一律用 sc qfailure 核对。
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// serviceName is the SCM service name used for install/uninstall.
const serviceName = "bp-agent"

// Win32 service constants (SERVICE_STATUS / control codes per MSDN).
const (
	serviceWin32OwnProcess = 0x00000010 // SERVICE_WIN32_OWN_PROCESS
	serviceAcceptStop      = 0x00000001 // SERVICE_ACCEPT_STOP
	serviceAcceptShutdown  = 0x00000080 // SERVICE_ACCEPT_SHUTDOWN
	serviceControlStop     = 1          // SERVICE_CONTROL_STOP
	serviceControlShutdown = 5          // SERVICE_CONTROL_SHUTDOWN
	serviceStoppedState    = 1          // SERVICE_STOPPED
	serviceStartPending    = 2          // SERVICE_START_PENDING
	serviceStopPending     = 3          // SERVICE_STOP_PENDING
	serviceRunningState    = 4          // SERVICE_RUNNING
	noError                = 0          // NO_ERROR / ERROR_SUCCESS
	infiniteWait           = 0xFFFFFFFF
)

// serviceStatus mirrors the Win32 SERVICE_STATUS structure.
type serviceStatus struct {
	dwServiceType             uint32
	dwCurrentState            uint32
	dwControlsAccepted        uint32
	dwWin32ExitCode           uint32
	dwServiceSpecificExitCode uint32
	dwCheckPoint              uint32
	dwWaitHint                uint32
}

// serviceTableEntry mirrors the Win32 SERVICE_TABLE_ENTRY structure.
type serviceTableEntry struct {
	serviceName *uint16
	serviceProc uintptr // MAINUNCTION
}

var (
	modAdvapi32 = syscall.NewLazyDLL("advapi32.dll")
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")

	procStartServiceCtrlDispatcherW = modAdvapi32.NewProc("StartServiceCtrlDispatcherW")
	procRegisterServiceCtrlHandlerW = modAdvapi32.NewProc("RegisterServiceCtrlHandlerW")
	procSetServiceStatus            = modAdvapi32.NewProc("SetServiceStatus")
	procCreateEventW                = modKernel32.NewProc("CreateEventW")
	procSetEvent                    = modKernel32.NewProc("SetEvent")
	procWaitForSingleObject         = modKernel32.NewProc("WaitForSingleObject")
)

// stopEvent is the manual-reset event the SCM control handler signals to
// unblock serviceMain. It is created once per process so repeated dispatcher
// attempts reuse the same event.
var (
	stopEvent        uintptr
	statusHandle     uintptr
	serviceNameUTF16 *uint16
	serviceStartedCh chan error
	serviceDoneCh    chan struct{}
	serviceCtxCancel context.CancelFunc
)

// setupContext returns the agent runtime context and its cancel function.
//
// When runService is false (foreground mode, the historical default) it behaves
// exactly like signal.NotifyContext(SIGINT/SIGTERM), so Linux/darwin semantics
// are preserved via service_other.go on those platforms.
func setupContext(runService bool, logger *log.Logger) (context.Context, context.CancelFunc) {
	if !runService {
		ctx, stop := signalNotifyContext()
		return ctx, stop
	}
	return scmContext(logger)
}

// scmContext attaches the process to the Windows SCM control dispatcher on a
// dedicated OS thread so StartServiceCtrlDispatcherW runs concurrently with
// client.Run(ctx). Once serviceMain reports SERVICE_RUNNING, scmContext returns
// a live context that cancels when SCM sends STOP or SHUTDOWN. If the process
// was not started by the SCM (win32 1063/1062/87), it gracefully falls back to
// foreground signal handling.
func scmContext(logger *log.Logger) (context.Context, context.CancelFunc) {
	if err := ensureStopEvent(); err != nil {
		logger.Printf("create stop event failed (%v); falling back to foreground mode", err)
		return signalNotifyContext()
	}
	namePtr, err := syscall.UTF16PtrFromString(serviceName)
	if err != nil {
		logger.Printf("encode service name failed (%v); falling back to foreground mode", err)
		return signalNotifyContext()
	}

	ctx, cancel := context.WithCancel(context.Background())
	serviceNameUTF16 = namePtr
	serviceStartedCh = make(chan error, 1)
	serviceDoneCh = make(chan struct{})
	serviceCtxCancel = cancel

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		table := []serviceTableEntry{
			{serviceName: serviceNameUTF16, serviceProc: syscall.NewCallback(serviceMain)},
			{serviceName: nil, serviceProc: 0},
		}
		r, _, derr := procStartServiceCtrlDispatcherW.Call(uintptr(unsafe.Pointer(&table[0])))
		if r == 0 {
			var dispatchErr error
			if dispatcherFailure(derr) == outcomeNotSCMLaunched {
				dispatchErr = fmt.Errorf("%w (win32 code %d)", errServiceNotActive, uint32(derr.(syscall.Errno)))
			} else {
				dispatchErr = fmt.Errorf("StartServiceCtrlDispatcherW: %w", derr) //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
			}
			select {
			case serviceStartedCh <- dispatchErr:
			default:
			}
		}
	}()

	startErr := <-serviceStartedCh
	if startErr == nil {
		var once sync.Once
		stop := func() {
			once.Do(func() {
				cancel()
				close(serviceDoneCh)
				if stopEvent != 0 {
					procSetEvent.Call(stopEvent)
				}
			})
		}
		return ctx, stop
	}

	cancel()
	switch decideContext(dispatcherFailure(startErr)).mode {
	case "not-scm-launched":
		logger.Printf("-service passed but process was not started by the SCM (%v); falling back to foreground mode", startErr)
	default:
		logger.Printf("service dispatcher failed (%v); falling back to foreground mode", startErr)
	}
	return signalNotifyContext()
}

// signalNotifyContext is the plain SIGINT/SIGTERM context used in foreground
// mode (and as the graceful fallback when the SCM dispatcher is unavailable).
func signalNotifyContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
}

// ensureStopEvent creates the manual-reset stop event exactly once.
func ensureStopEvent() error {
	if stopEvent != 0 {
		return nil
	}
	h, _, err := procCreateEventW.Call(0, 1, 0, 0) // manual-reset, initially non-signalled
	if h == 0 {
		return err
	}
	stopEvent = h
	return nil
}

// serviceMain is the SCM ServiceMain callback (all parameters MUST be uintptr
// for Go's syscall.NewCallback on 64-bit Windows). It registers the control
// handler, reports SERVICE_RUNNING so SCM doesn't hit Error 1053, unblocks
// scmContext so client.Run starts, and waits until STOP/SHUTDOWN arrives.
func serviceMain(argc, argv uintptr) uintptr {
	hand, _, err := procRegisterServiceCtrlHandlerW.Call(
		uintptr(unsafe.Pointer(serviceNameUTF16)),
		syscall.NewCallback(serviceCtrlHandler),
	)
	if hand == 0 {
		select {
		case serviceStartedCh <- fmt.Errorf("RegisterServiceCtrlHandlerW: %w", err): //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
		default:
		}
		return 1
	}
	statusHandle = hand
	reportStatus(serviceStartPending, noError, 3000)
	reportStatus(serviceRunningState, noError, 0)

	select {
	case serviceStartedCh <- nil:
	default:
	}

	procWaitForSingleObject.Call(stopEvent, infiniteWait)

	reportStatus(serviceStopPending, noError, 15000)
	if serviceCtxCancel != nil {
		serviceCtxCancel()
	}
	select {
	case <-serviceDoneCh:
	case <-time.After(15 * time.Second):
	}
	reportStatus(serviceStoppedState, noError, 0)
	return noError
}

// serviceCtrlHandler is the SCM HANDLER_ROUTINE (uintptr parameter required by
// syscall.NewCallback on 64-bit Windows). On STOP/SHUTDOWN it signals stopEvent.
func serviceCtrlHandler(control uintptr) uintptr {
	switch uint32(control) {
	case serviceControlStop, serviceControlShutdown:
		if stopEvent != 0 {
			procSetEvent.Call(stopEvent)
		}
		return 1
	}
	return 0
}

// reportStatus pushes a SERVICE_STATUS snapshot to the SCM.
func reportStatus(state uint32, exitCode uint32, waitHint uint32) {
	if statusHandle == 0 {
		return
	}
	accepted := uint32(0)
	if state == serviceRunningState {
		accepted = serviceAcceptStop | serviceAcceptShutdown
	}
	st := serviceStatus{
		dwServiceType:      serviceWin32OwnProcess,
		dwCurrentState:     state,
		dwControlsAccepted: accepted,
		dwWin32ExitCode:    exitCode,
		dwWaitHint:         waitHint,
	}
	procSetServiceStatus.Call(statusHandle, uintptr(unsafe.Pointer(&st)))
}

// getStateDirDefault returns the default credential persistence directory.
// On Windows it prefers C:\ProgramData\Backplane\agent (machine-wide), falling
// back to the environment-derived ProgramData path, then the user profile.
func getStateDirDefault() string {
	if pd := os.Getenv("ProgramData"); pd != "" {
		return filepath.Join(pd, "Backplane", "agent")
	}
	if up := os.Getenv("SystemDrive"); up != "" {
		return filepath.Join(up, "ProgramData", "Backplane", "agent")
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, "AppData", "Local", "Backplane", "agent")
	}
	return "./data/agent"
}

// buildScCreateArgs returns the sc.exe argument vector that registers bp-agent
// as an auto-start service running the current executable in -service mode.
// It is a pure function so it can be unit tested without invoking sc.exe.
func buildScCreateArgs(exePath, masterURL, token, stateDir string, hbInterval time.Duration) []string {
	binPath := buildBinPath(exePath, masterURL, token, stateDir, hbInterval)
	return []string{"create", serviceName,
		"binPath=", binPath,
		"start=", "auto",
		"DisplayName=", "Backplane Node Agent"}
}

// buildBinPath quotes the executable and appends the service runtime flags.
// Paths containing spaces are wrapped in quotes as required by sc.exe binPath=.
func buildBinPath(exePath, masterURL, token, stateDir string, hbInterval time.Duration) string {
	var b strings.Builder
	b.WriteString(quoteScArg(exePath))
	b.WriteString(" -service")
	b.WriteString(" -master " + quoteScArg(masterURL))
	if token != "" {
		b.WriteString(" -token " + quoteScArg(token))
	}
	if stateDir != "" {
		b.WriteString(" -state-dir " + quoteScArg(stateDir))
	}
	if hbInterval > 0 {
		b.WriteString(" -heartbeat-interval " + hbInterval.String())
	}
	return b.String()
}

// quoteScArg wraps a value in double quotes when it contains spaces.
func quoteScArg(s string) string {
	if strings.ContainsAny(s, " \t") {
		return `"` + s + `"`
	}
	return s
}

// buildScDeleteArgs returns the sc.exe argument vector that removes bp-agent.
func buildScDeleteArgs() []string {
	return []string{"delete", serviceName}
}

// buildScFailureArgs returns the dedicated sc.exe failure subcommand that
// configures crash recovery: reset the failure counter after 60s, then run
// restart/5000 twice and give up (the empty third action token).
//
// Per sc failure documentation the reset= and actions= values are separate
// argv tokens separated by spaces (not a single quoted failure= value, which
// sc config does not accept), so no inner quoting is needed here.
func buildScFailureArgs() []string {
	return []string{"failure", serviceName, "reset=", "60", "actions=", "restart/5000/restart/5000/"}
}

// installOptions carries the runtime flags baked into the service binPath.
type installOptions struct {
	masterURL  string
	token      string
	stateDir   string
	hbInterval time.Duration
}

// installServiceWindows registers bp-agent with the SCM via sc.exe.
func installServiceWindows(opts installOptions, logger *log.Logger) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable path: %w", err)
	}
	if opts.stateDir == "" {
		opts.stateDir = getStateDirDefault()
	}
	if err := runSc(buildScCreateArgs(exe, opts.masterURL, opts.token, opts.stateDir, opts.hbInterval)...); err != nil {
		return err
	}
	// Failure recovery is best-effort: report clearly but do not fail the
	// install (the service works without it, just without crash restart).
	if err := runSc(buildScFailureArgs()...); err != nil {
		logger.Printf("warning: sc failure %s failed (crash auto-restart disabled): %v", serviceName, err)
	} else {
		logger.Printf("crash auto-restart configured (verify with: sc qfailure %s)", serviceName)
	}
	logger.Printf("service %q installed (executable %s, state-dir %s)", serviceName, exe, opts.stateDir)
	return nil
}

// uninstallServiceWindows removes the bp-agent service via sc.exe.
func uninstallServiceWindows(logger *log.Logger) error {
	if err := runSc(buildScDeleteArgs()...); err != nil {
		return err
	}
	logger.Printf("service %q removed", serviceName)
	return nil
}

// runSc executes sc.exe with the given args and returns combined output on error.
func runSc(args ...string) error {
	cmd := exec.Command("sc.exe", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
