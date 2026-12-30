package shell

import (
	"testing"
	"time"

	"apex/internal/swarm"
)

// A remote host answers only after its hardware probe, so a shorter or equal
// deadline reports a slow GPU host as unreachable.
func TestSwarmHostProbeTimeoutExceedsHardwareProbe(t *testing.T) {
	if swarm.LiveHardwareProbeTimeout != 4*time.Second {
		t.Fatalf("LiveHardwareProbeTimeout = %v, want 4s", swarm.LiveHardwareProbeTimeout)
	}
	for name, got := range map[string]time.Duration{
		"swarmHostProbeTimeout":   swarmHostProbeTimeout,
		"fleetRemoteProbeTimeout": fleetRemoteProbeTimeout,
	} {
		if got < swarm.LiveHardwareProbeTimeout+time.Second {
			t.Errorf("%s = %v, want at least 1s above %v", name, got, swarm.LiveHardwareProbeTimeout)
		}
		if got != 6*time.Second {
			t.Errorf("%s = %v, want 6s", name, got)
		}
	}
}
