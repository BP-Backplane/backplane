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

func TestParseVirshAndContainerGuests(t *testing.T) {
	virshOut := ` Id   Name        State
----------------------------
 1    ai-worker   running
 -    cold-vm     shut off
`
	vms := ParseVirshList(virshOut)
	if len(vms) != 2 || vms[0].VMID != "1" || vms[0].Status != "running" || vms[1].VMID != "cold-vm" || vms[1].Status != "stopped" {
		t.Fatalf("unexpected virsh parse: %+v", vms)
	}

	psJSON := "{\"ID\":\"abc123\",\"Names\":\"vllm-server\",\"State\":\"running\"}\n{\"ID\":\"def456\",\"Names\":[\"redis\"],\"State\":\"exited\"}\n"
	cts := ParseContainerPSJSON(psJSON)
	if len(cts) != 2 || cts[0].Name != "vllm-server" || cts[0].Status != "running" || cts[1].Name != "redis" || cts[1].Status != "exited" {
		t.Fatalf("unexpected container parse: %+v", cts)
	}
}
