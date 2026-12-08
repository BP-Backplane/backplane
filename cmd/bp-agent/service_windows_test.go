//go:build windows

package main

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unsafe"
)

// --- sc.exe argument construction (pure functions, no SCM involved) ---

func TestBuildScCreateArgsBasic(t *testing.T) {
	args := buildScCreateArgs(`C:\bp-agent\bp-agent.exe`, "http://127.0.0.1:8080", "", `C:\ProgramData\Backplane\agent`, 0)
	want := []string{
		"create", "bp-agent",
		"binPath=", `"C:\bp-agent\bp-agent.exe" -service -master http://127.0.0.1:8080 -state-dir C:\ProgramData\Backplane\agent`,
		"start=", "auto",
		"DisplayName=", "Backplane Node Agent",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("buildScCreateArgs mismatch:\n got: %#v\nwant: %#v", args, want)
	}
}

func TestBuildScCreateArgsSpacesInPaths(t *testing.T) {
	exe := `C:\Program Files\Backplane\bp-agent.exe`
	stateDir := `C:\Program Files (x86)\My Data\agent`
	args := buildScCreateArgs(exe, "http://master.local:9090", "tok123", stateDir, 30*time.Second)

	binPath := args[3] // index of "binPath=" value
	for _, want := range []string{
		`"` + exe + `"`,
		"-service",
		"-master http://master.local:9090",
		`-token tok123`,
		`-state-dir "` + stateDir + `"`,
		"-heartbeat-interval 30s",
	} {
		if !strings.Contains(binPath, want) {
			t.Errorf("binPath %q missing %q", binPath, want)
		}
	}
	// Service name and start mode must be fixed.
	if args[1] != serviceName || args[4] != "start=" || args[5] != "auto" {
		t.Errorf("unexpected create args: %#v", args)
	}
}

func TestBuildBinPathOmitsEmptyOptionals(t *testing.T) {
	bin := buildBinPath(`C:\bp-agent.exe`, "http://m", "", "", 0)
	if bin != `"C:\bp-agent.exe" -service -master http://m` {
		t.Fatalf("unexpected binPath: %q", bin)
	}
}

func TestQuoteScArg(t *testing.T) {
	if got := quoteScArg("plain"); got != "plain" {
		t.Errorf("plain path should not be quoted, got %q", got)
	}
	if got := quoteScArg(`C:\My Files\a.exe`); got != `"C:\My Files\a.exe"` {
		t.Errorf("path with space should be quoted, got %q", got)
	}
}

func TestBuildScDeleteArgs(t *testing.T) {
	want := []string{"delete", "bp-agent"}
	if !reflect.DeepEqual(buildScDeleteArgs(), want) {
		t.Fatalf("buildScDeleteArgs = %#v, want %#v", buildScDeleteArgs(), want)
	}
}

func TestBuildScFailureArgs(t *testing.T) {
	// Pin the exact sc failure subcommand vector: dedicated subcommand (sc config
	// does not accept failure=), separate reset=/actions= tokens per sc failure
	// documentation, no inner quoting.
	want := []string{"failure", "bp-agent", "reset=", "60", "actions=", "restart/5000/restart/5000/"}
	if !reflect.DeepEqual(buildScFailureArgs(), want) {
		t.Fatalf("buildScFailureArgs = %#v, want %#v", buildScFailureArgs(), want)
	}
}

// --- state dir default ---

func TestGetStateDirDefaultUsesProgramData(t *testing.T) {
	t.Setenv("ProgramData", `C:\ProgramData`)
	t.Setenv("SystemDrive", "C:")
	got := getStateDirDefault()
	want := filepath.Join(`C:\ProgramData`, "Backplane", "agent")
	if got != want {
		t.Fatalf("getStateDirDefault = %q, want %q", got, want)
	}
}

func TestGetStateDirDefaultSystemDriveFallback(t *testing.T) {
	t.Setenv("ProgramData", "")
	t.Setenv("SystemDrive", "D:")
	got := getStateDirDefault()
	if !strings.HasPrefix(got, `D:\ProgramData\Backplane\agent`) {
		t.Fatalf("expected SystemDrive fallback, got %q", got)
	}
}

// --- SERVICE_STATUS layout sanity (Win32 x64: 7 x DWORD, no padding) ---

func TestServiceStatusLayout(t *testing.T) {
	var st serviceStatus
	unsafePtr := uintptr(0)
	_ = unsafePtr
	if unsafe.Sizeof(st) != 28 {
		t.Fatalf("SERVICE_STATUS must be 28 bytes (7 x DWORD), got %d", unsafe.Sizeof(st))
	}
	// Field offsets must be contiguous 4-byte DWORDs.
	if unsafe.Offsetof(st.dwCurrentState) != 4 ||
		unsafe.Offsetof(st.dwControlsAccepted) != 8 ||
		unsafe.Offsetof(st.dwWin32ExitCode) != 12 ||
		unsafe.Offsetof(st.dwServiceSpecificExitCode) != 16 ||
		unsafe.Offsetof(st.dwCheckPoint) != 20 ||
		unsafe.Offsetof(st.dwWaitHint) != 24 {
		t.Fatal("SERVICE_STATUS field offsets do not match the Win32 layout")
	}
}

func TestServiceTableEntryLayout(t *testing.T) {
	var e serviceTableEntry
	// x64: pointer + uintptr, each 8 bytes.
	if unsafe.Sizeof(e) != 16 || unsafe.Offsetof(e.serviceProc) != 8 {
		t.Fatalf("SERVICE_TABLE_ENTRY layout unexpected: size=%d procOffset=%d", unsafe.Sizeof(e), unsafe.Offsetof(e.serviceProc))
	}
}

// --- Win32 constants ---

func TestWin32Constants(t *testing.T) {
	if serviceControlStop != 1 || serviceControlShutdown != 5 {
		t.Error("service control codes must match Win32 values")
	}
	if serviceRunningState != 4 || serviceStoppedState != 1 || serviceStartPending != 2 {
		t.Error("service state constants must match Win32 values")
	}
	if serviceAcceptStop != 0x01 || serviceAcceptShutdown != 0x80 {
		t.Error("service accept mask must match Win32 values")
	}
	if errorServiceNotActive != 1062 || noError != 0 {
		t.Error("error constants must match Win32 values")
	}
}
