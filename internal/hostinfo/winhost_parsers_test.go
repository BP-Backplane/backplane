package hostinfo

import (
	"strings"
	"testing"
)

// These tests cover parsers introduced for the Windows platform file.
// All Parse* helpers are platform-neutral, so they run on any host OS,
// including Linux CI.

func TestParseWinRegProductName(t *testing.T) {
	regOut := "\r\nHKEY_LOCAL_MACHINE\\SOFTWARE\\Microsoft\\Windows NT\\CurrentVersion\r\n\r\n    ProductName    REG_SZ    Windows 11 Pro\r\n    DisplayVersion    REG_SZ    23H2\r\n\r\n"
	if got := ParseWinRegProductName(regOut); got != "Windows 11 Pro" {
		t.Fatalf("unexpected ProductName: %q", got)
	}

	regOut2 := "\r\nHKEY_LOCAL_MACHINE\\SOFTWARE\\Microsoft\\Windows NT\\CurrentVersion\r\n\r\n    DisplayVersion    REG_SZ    24H2\r\n\r\n"
	if got := ParseWinRegProductName(regOut2); got != "24H2" {
		t.Fatalf("unexpected DisplayVersion: %q", got)
	}

	// REG_DWORD-typed rows and values without spaces must also parse.
	regOut3 := "    CurrentBuild    REG_DWORD    0x6df\r\n"
	if got := ParseWinRegProductName(regOut3); got != "" {
		t.Fatalf("expected empty for non-target key, got %q", got)
	}
	regOut4 := "    ProductName    REG_SZ    Windows Server 2022 Datacenter\r\n"
	if got := ParseWinRegProductName(regOut4); got != "Windows Server 2022 Datacenter" {
		t.Fatalf("unexpected multi-word ProductName: %q", got)
	}
	// Regression guard: the old buggy implementation returned "REG_SZ" here.
	if got := ParseWinRegProductName(regOut4); strings.EqualFold(got, "REG_SZ") {
		t.Fatal("parser returned the value-type marker instead of the value")
	}

	if got := ParseWinRegProductName("The operation completed successfully.\r\n\r\n"); got != "" {
		t.Fatalf("expected empty ProductName, got %q", got)
	}
}

func TestParseWindowsCPUName(t *testing.T) {
	wmicCPU := "Name                          \r\nIntel(R) Core(TM) i7-10710U CPU @ 1.10GHz\r\n\r\n\r\n"
	if got := ParseWindowsCPUName(wmicCPU); got != "Intel(R) Core(TM) i7-10710U CPU @ 1.10GHz" {
		t.Fatalf("unexpected CPU name: %q", got)
	}
	if got := ParseWindowsCPUName("Name\r\n\r\n\r\n"); got != "" {
		t.Fatalf("expected empty CPU name, got %q", got)
	}
}

func TestParseWindowsOSVersion(t *testing.T) {
	wmicOS := "Caption                                  Version          \r\nMicrosoft Windows 11 Pro  10.0.22631  \r\n\r\n"
	if got := ParseWindowsOSVersion(wmicOS); got != "10.0.22631" {
		t.Fatalf("unexpected OS version: %q", got)
	}
	if got := ParseWindowsOSVersion("Caption\r\n\r\n"); got != "" {
		t.Fatalf("expected empty OS version, got %q", got)
	}
}

func TestParseWindowsUptimeAndMemBytes(t *testing.T) {
	if got := ParseWindowsUptimeSec("123456\r\n"); got != 123456 {
		t.Fatalf("unexpected uptime: %d", got)
	}
	if got := ParseWindowsUptimeSec("not-a-number\r\n"); got != 0 {
		t.Fatalf("expected 0 uptime, got %d", got)
	}
	if got := ParseWindowsMemUsedBytes("8589934592\n"); got != 8589934592 {
		t.Fatalf("unexpected mem used: %d", got)
	}
	if got := ParseWindowsMemUsedBytes(""); got != 0 {
		t.Fatalf("expected 0 mem used, got %d", got)
	}
}
