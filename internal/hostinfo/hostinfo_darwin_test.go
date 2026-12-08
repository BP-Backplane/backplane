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
