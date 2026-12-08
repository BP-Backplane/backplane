package topology

import "testing"

func TestCountSystemdServices(t *testing.T) {
	units := `bp-agent.service     loaded    active   running Backplane Agent
apparmor.service     not-found inactive dead    apparmor.service
getty@tty1.service   loaded    active   running Getty on tty1
`
	unitFiles := `bp-agent.service enabled enabled
unused.service   disabled disabled
getty@.service   enabled enabled
`
	got := CountSystemdServices(units, unitFiles)
	// Unique: bp-agent.service, getty@tty1.service, unused.service (apparmor not-found and getty@.service excluded)
	if got != 3 {
		t.Fatalf("expected 3 unique systemd services, got %d", got)
	}
}

func TestParseLSBLKSkipsVirtualBlockDevices(t *testing.T) {
	raw := `{"blockdevices":[
		{"name":"nvme0n1","type":"disk","size":"1.9T","model":"PM9A3","serial":"S1","tran":"nvme"},
		{"name":"zram0","type":"disk","size":"8G","model":"","serial":"","tran":""},
		{"name":"nbd0","type":"disk","size":"0B","model":"","serial":"","tran":""},
		{"name":"rbd0","type":"disk","size":"100G","model":"","serial":"","tran":""}
	]}`
	disks := ParseLSBLK(raw)
	if len(disks) != 1 || disks[0].Name != "nvme0n1" {
		t.Fatalf("expected only physical disk nvme0n1, got %+v", disks)
	}
}
