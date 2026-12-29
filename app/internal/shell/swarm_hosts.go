package shell

import (
	"context"
	"errors"

	"apex/internal/swarm"
)

// localSwarmHostID names the implicit host backed by this machine's apex-swarmd.
const localSwarmHostID = "local"

var errNotImplemented = errors.New("not implemented")

// SwarmHostProfile is a configured host as the frontend sees it. The bearer token is only ever on disk.
type SwarmHostProfile struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	URL             string `json:"url"`
	Mode            string `json:"mode"` // local | lan | tunnel
	DefaultRepoPath string `json:"defaultRepoPath,omitempty"`
	CreatedAt       string `json:"createdAt,omitempty"`
	LastSeenAt      string `json:"lastSeenAt,omitempty"`
	HasToken        bool   `json:"hasToken,omitempty"`
}

// SwarmHostStatus is a host profile with its live connectivity.
type SwarmHostStatus struct {
	Profile    SwarmHostProfile `json:"profile"`
	Connected  bool             `json:"connected"`
	HostInfo   *swarm.HostInfo  `json:"hostInfo,omitempty"`
	SwarmCount int              `json:"swarmCount"`
	Error      string           `json:"error,omitempty"`
}

// AddSwarmHostRequest pairs a networked host by URL and bearer token.
type AddSwarmHostRequest struct {
	Name            string `json:"name"`
	URL             string `json:"url"`
	Token           string `json:"token"`
	Mode            string `json:"mode,omitempty"`
	DefaultRepoPath string `json:"defaultRepoPath,omitempty"`
}

// LocalPairingInfo is what another machine needs to attach to this one.
type LocalPairingInfo struct {
	Running      bool   `json:"running"`
	NetworkMode  string `json:"networkMode"`
	URL          string `json:"url"`
	AdvertiseURL string `json:"advertiseUrl,omitempty"`
	ListenAddr   string `json:"listenAddr,omitempty"`
	Token        string `json:"token"`
	HostName     string `json:"hostName,omitempty"`
	CommandHint  string `json:"commandHint,omitempty"`
}

// The methods below are what SessionManager's remote threads need from SwarmService. SwarmService is the only owner of
// host clients, SSE loops, lock ids and lock heartbeats. Neither side may call the other while holding its own locks.

// hostClient returns the client and redacted profile of a host. For "local" it may launch apex-swarmd.
func (s *SwarmService) hostClient(hostID string) (*swarm.Client, SwarmHostProfile, error) {
	return nil, SwarmHostProfile{}, errNotImplemented
}

// acquireHostLock acquires or renews this frontend's lock, tracks it, and heartbeats it until it is released, lost or
// the service shuts down. A conflict satisfies errors.Is(err, swarm.ErrSwarmLocked).
func (s *SwarmService) acquireHostLock(ctx context.Context, hostID, swarmID string, force bool) (swarm.SwarmLock, error) {
	return swarm.SwarmLock{}, errNotImplemented
}

// releaseHostLock stops the heartbeat, forgets the lock, then releases it on the host. Without a tracked lock it is a
// no-op.
func (s *SwarmService) releaseHostLock(ctx context.Context, hostID, swarmID string) error {
	return errNotImplemented
}

// ownedHostLock returns the tracked lock while its lease is unexpired.
func (s *SwarmService) ownedHostLock(hostID, swarmID string) (swarm.SwarmLock, bool) {
	return swarm.SwarmLock{}, false
}

// hostLockRejected reports that the host refused lockID. If it is still the tracked lock, it is treated as lost.
func (s *SwarmService) hostLockRejected(hostID, swarmID, lockID string) {}

// swarmHostError converts the host's lock conflict RPC error (-32001) to one satisfying swarm.ErrSwarmLocked. Other
// errors are returned unchanged.
func swarmHostError(err error) error { return err }
