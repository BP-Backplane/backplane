package topology

import "testing"

func TestParseIPMIFanSDR(t *testing.T) {
	raw := `Fan1             | 30h | ok  |  7.1 | 6360 RPM
Fan2             | 31h | ok  |  7.1 | 6360 RPM
Fan7             | 36h | ns  |  7.1 | Disabled
Fan Redundancy   | 75h | ok  |  7.1 | Fully Redundant`

	got := ParseIPMIFanSDR(raw)
	if len(got) != 2 {
		t.Fatalf("expected 2 fan readings, got %d (%+v)", len(got), got)
	}
	if got[0].Name != "Fan1" || got[0].Kind != "fan" || got[0].Value != 6360 || got[0].Unit != "RPM" || got[0].Source != "ipmi" {
		t.Fatalf("unexpected first fan: %+v", got[0])
	}
}
