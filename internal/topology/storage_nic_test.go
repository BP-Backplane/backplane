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
