package shell

import (
	"apex/internal/swarm"
)

// AttachHostSessionRequest attaches a thin frontend thread to a swarm's host-owned ACP session.
type AttachHostSessionRequest struct {
	HostID        string `json:"hostId"`
	SwarmID       string `json:"swarmId"`
	ForceTakeover bool   `json:"forceTakeover,omitempty"`
	Harness       string `json:"harness,omitempty"`
	Model         string `json:"model,omitempty"`
	Effort        string `json:"effort,omitempty"`
	Cwd           string `json:"cwd,omitempty"`
	Title         string `json:"title,omitempty"`
	AutoApprove   *bool  `json:"autoApprove,omitempty"`
}

// AttachHostSession attaches, or focuses, the thread bound to (HostID, SwarmID).
func (m *SessionManager) AttachHostSession(req AttachHostSessionRequest) (SessionSnapshot, error) {
	return SessionSnapshot{}, errNotImplemented
}

// DetachHostSession releases the lock and closes the proxy thread. The host swarm and its ACP session keep running.
func (m *SessionManager) DetachHostSession(threadID string) error {
	return errNotImplemented
}

// SwarmService calls the methods below from its SSE loops and lock keeper, with none of its locks held. They must not
// block on the network. A (hostID, swarmID) pair without an attached thread is ignored.

// remoteLockChanged applies the lock now known to be active, nil for none. It also runs for every heartbeat renewal, so
// each call must publish the roster.
func (m *SessionManager) remoteLockChanged(hostID, swarmID string, lock *swarm.SwarmLock, owned bool) {}

// remotePowerChanged applies a swarm's power state.
func (m *SessionManager) remotePowerChanged(hostID, swarmID, powerState string) {}

// remoteSessionEvent applies one host_session.event.
func (m *SessionManager) remoteSessionEvent(hostID, swarmID string, ev swarm.HostSessionEvent) {}

// remoteSessionState applies one host_session.state. Its Events are empty and its Lock is not authoritative.
func (m *SessionManager) remoteSessionState(hostID string, snap swarm.HostSessionSnapshot) {}

// remoteHostConnected runs after a host's event stream (re)connects: anything sent meanwhile was missed.
func (m *SessionManager) remoteHostConnected(hostID string) {}

// detachRemoteHost detaches every thread on a host that is being removed.
func (m *SessionManager) detachRemoteHost(hostID string) {}
