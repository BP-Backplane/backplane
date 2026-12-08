//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// serviceName is the SCM service name used for install/uninstall.
const serviceName = "bp-agent"

// Win32 service constants (SERVICE_STATUS / control codes per MSDN).
const (
	serviceAcceptStop      = 0x00000001 // SERVICE_ACCEPT_STOP
	serviceAcceptShutdown  = 0x00000080 // SERVICE_ACCEPT_SHUTDOWN
	serviceControlStop     = 1          // SERVICE_CONTROL_STOP
	serviceControlShutdown = 5          // SERVICE_CONTROL_SHUTDOWN
	serviceStoppedState    = 1          // SERVICE_STOPPED
	serviceStartPending    = 2          // SERVICE_START_PENDING
	serviceRunningState    = 4          // SERVICE_RUNNING
	errorServiceNotActive  = 1062       // ERROR_SERVICE_NOT_ACTIVE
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
// unblock the MAINUNCTION. It is created once per process so repeated dispatcher
// attempts reuse the same event.
var stopEvent uintptr

// errServiceNotActive marks the ERROR_SERVICE_NOT_ACTIVE dispatcher failure so
// setupContext can fall back to foreground mode.
var errServiceNotActive = errors.New("scm reports ERROR_SERVICE_NOT_ACTIVE (1062)")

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

// scmContext attaches the process to the SCM control dispatcher.
//
// StartServiceCtrlDispatcherW takes over the calling thread for the service's
// lifetime; when the service stops it returns. If it fails with
// ERROR_SERVICE_NOT_ACTIVE (1062) the process was started outside the SCM — we
// log and fall back to a signal-driven foreground context instead of exiting
// fatally. When the dispatcher succeeds it means the service already stopped
// (serviceMain only returns on STOP/SHUTDOWN); in that case the agent is done
// and we return a cancelled context so client.Run exits immediately.
func scmContext(logger *log.Logger) (context.Context, context.CancelFunc) {
	err := dispatchToScm()
	if err == nil {
		logger.Println("service control dispatcher finished; agent stopping")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx, cancel
	}
	if errors.Is(err, errServiceNotActive) {
		logger.Printf("-service passed but process was not started by the SCM (%v); falling back to foreground mode", err)
	} else {
		logger.Printf("service dispatcher failed (%v); falling back to foreground mode", err)
	}
	ctx, stop := signalNotifyContext()
	return ctx, stop
}

// signalNotifyContext is the plain SIGINT/SIGTERM context used in foreground
// mode (and as the graceful fallback when the SCM dispatcher is unavailable).
func signalNotifyContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
}

// dispatchToScm creates the stop event, registers the control handler, builds
// the service table, and calls StartServiceCtrlDispatcherW. It blocks until the
// service stops and only returns once.
func dispatchToScm() error {
	if err := ensureStopEvent(); err != nil {
		return fmt.Errorf("create stop event: %w", err)
	}

	// Register the control handler before dispatching: SCM may deliver
	// SERVICE_CONTROL_STOP almost immediately after the dispatcher starts.
	hand, _, err := procRegisterServiceCtrlHandlerW.Call(0, syscall.NewCallback(serviceCtrlHandler))
	if hand == 0 {
		return fmt.Errorf("RegisterServiceCtrlHandlerW: %w", err)
	}
	statusHandle = hand

	// Keep the table (and its UTF-16 name buffer) alive for the whole
	// dispatcher call: syscall.StringToUTF16Ptr copies into the heap.
	namePtr, err := syscall.UTF16PtrFromString(serviceName)
	if err != nil {
		return err
	}
	table := []serviceTableEntry{
		{serviceName: namePtr, serviceProc: syscall.NewCallback(serviceMain)},
		{serviceName: nil, serviceProc: 0},
	}

	r, _, derr := procStartServiceCtrlDispatcherW.Call(uintptr(unsafe.Pointer(&table[0])))
	if r == 0 {
		if derr == syscall.Errno(errorServiceNotActive) {
			return errServiceNotActive
		}
		return fmt.Errorf("StartServiceCtrlDispatcherW: %w", derr)
	}
	return nil
}

// ensureStopEvent creates the manual-reset stop event exactly once.
func ensureStopEvent() error {
	if stopEvent != 0 {
		return nil
	}
	h, _, err := procCreateEventW.Call(0, 1, 0, uintptr(unsafe.Pointer(nil))) // manual-reset, initially non-signalled
	if h == 0 {
		return err
	}
	stopEvent = h
	return nil
}

// statusHandle is the SERVICE_STATUS handle returned by RegisterServiceCtrlHandlerW.
var statusHandle uintptr

// serviceMain is the SCM MAINUNCTION callback. It must never return while the
// service is running; it blocks on the stop event until STOP/SHUTDOWN arrives.
func serviceMain(argc int32, argv **uint16) uintptr {
	// Report SERVICE_RUNNING immediately — this is what keeps the SCM
	// Error 1053 deadline (~30s from process start).
	reportStatus(serviceRunningState, noError, 0)

	procWaitForSingleObject.Call(stopEvent, infiniteWait)

	reportStatus(serviceStoppedState, noError, 0)
	return noError
}

// serviceCtrlHandler is the SCM HANDLER_ROUTINE. On STOP/SHUTDOWN it signals
// the stop event so the blocking serviceMain unblocks; the dispatcher then
// returns and the process shuts down.
func serviceCtrlHandler(control uint32) uintptr {
	switch control {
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
	switch state {
	case serviceStartPending, serviceRunningState:
		accepted = serviceAcceptStop | serviceAcceptShutdown
	}
	st := serviceStatus{
		dwCurrentState:     state,
		dwControlsAccepted: accepted,
		dwWin32ExitCode:    exitCode,
		dwWaitHint:         waitHint,
	}
	procSetServiceStatus.Call(statusHandle,
		uintptr(unsafe.Pointer(&st)),
		uintptr(unsafe.Sizeof(st)))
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

// buildScConfigArgs returns the sc.exe failure-recovery argument vector so the
// SCM restarts the agent on crash (twice, then give up; counter reset after 60s).
func buildScConfigArgs() []string {
	return []string{"config", serviceName,
		"start=", "auto",
		"failure=", "reset= 60/ actions= restart/5000/restart/5000/",
	}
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
	// Failure recovery is best-effort: report but do not fail the install.
	if err := runSc(buildScConfigArgs()...); err != nil {
		logger.Printf("warning: sc.exe config failed: %v", err)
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
