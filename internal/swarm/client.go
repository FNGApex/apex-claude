package swarm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"apex/internal/privatefs"
)

const (
	daemonInfoFile = "swarmd.json"

	// maxRPCResponseBytes bounds the response Call reads.
	maxRPCResponseBytes = 16 << 20
)

// RPCCodeLocked is the JSON-RPC error code apex-swarmd answers when a swarm's lock refuses a call.
const RPCCodeLocked = -32001

// DaemonInfoPath returns <stateDir>/swarmd.json.
func DaemonInfoPath(stateDir string) string {
	return filepath.Join(filepath.Clean(stateDir), daemonInfoFile)
}

// ErrDaemonInfoPermission omits the private state path from discovery failures.
var ErrDaemonInfoPermission = fmt.Errorf("cannot read swarmd.json: %w", os.ErrPermission)

// ReadDaemonInfo reads daemon discovery metadata from <stateDir>/swarmd.json.
func ReadDaemonInfo(stateDir string) (DaemonInfo, error) {
	return readDaemonInfo(stateDir, readDiscoveryFile)
}

// A Windows writer can briefly hold the new file exclusively during rename.
// Keep retries on the same no-follow path, including during shutdown.
func readDiscoveryFile(path string) ([]byte, error) {
	data, err := privatefs.ReadFile(path)
	for attempt := 1; runtime.GOOS == "windows" && attempt < lockFileAttempts; attempt++ {
		if err == nil || errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			break
		}
		time.Sleep(lockFileRetryDelay)
		next, retryErr := privatefs.ReadFile(path)
		if errors.Is(retryErr, os.ErrNotExist) {
			break // Disappearing after a failed open is not evidence of an offline daemon.
		}
		data, err = next, retryErr
	}
	return data, err
}

func readDaemonInfo(stateDir string, readFile func(string) ([]byte, error)) (DaemonInfo, error) {
	data, err := readFile(DaemonInfoPath(stateDir))
	if errors.Is(err, os.ErrPermission) {
		return DaemonInfo{}, ErrDaemonInfoPermission
	}
	if errors.Is(err, os.ErrNotExist) {
		return DaemonInfo{}, os.ErrNotExist
	}
	if err != nil {
		return DaemonInfo{}, errors.New("cannot read swarmd.json")
	}
	var info DaemonInfo
	if !utf8.Valid(data) || json.Unmarshal(data, &info) != nil {
		return DaemonInfo{}, errors.New("cannot parse swarmd.json")
	}
	if endpoint, err := ResolveRemoteInfo(info.URL, info.Token); err != nil || endpoint.Token != info.Token {
		return DaemonInfo{}, errors.New("invalid endpoint or token in swarmd.json")
	}
	return info, nil
}

// WriteDaemonInfo writes <stateDir>/swarmd.json atomically with 0600 permissions.
func WriteDaemonInfo(stateDir string, info DaemonInfo) error {
	dir := filepath.Clean(stateDir)
	// Preserve the POSIX state directory mode. On Windows only privatefs
	// should create parents, so a junction cannot redirect directory creation.
	if runtime.GOOS != "windows" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	return privatefs.WriteFileAtomic(DaemonInfoPath(dir), append(data, '\n'))
}

// RemoveDaemonInfo deletes <stateDir>/swarmd.json if present.
func RemoveDaemonInfo(stateDir string) error {
	err := os.Remove(DaemonInfoPath(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// RemoveDaemonInfoIf deletes <stateDir>/swarmd.json only while it names the daemon with this pid and token, so that a
// daemon shutting down does not remove its successor's file. A missing file is success; one that cannot be read or
// parsed is left in place and reported.
func RemoveDaemonInfoIf(stateDir string, pid int, token string) error {
	info, err := ReadDaemonInfo(stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.PID != pid || info.Token != token {
		return nil
	}
	err = retryFileOp(func() error { return os.Remove(DaemonInfoPath(stateDir)) })
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// RPCError represents a JSON-RPC 2.0 error returned by apex-swarmd.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("swarmd rpc error %d: %s", e.Code, e.Message)
}

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// Client communicates with a running apex-swarmd instance over Bearer-authenticated
// HTTP JSON-RPC 2.0 (POST <url>/rpc) and Server-Sent Events (GET <url>/events).
type Client struct {
	info       DaemonInfo
	baseURL    string
	httpClient *http.Client
	sseClient  *http.Client
	nextID     atomic.Int64

	leaseMu sync.Mutex
	leases  map[leaseKey]grantedLease // the newest grant seen per swarm and client
	deadIDs map[string]struct{}       // lock ids released or refused, which a late reply must not restore
}

type leaseKey struct{ swarmID, clientID string }

type grantedLease struct {
	lockID string
	token  int64
}

// NewClient constructs a Client from DaemonInfo.
func NewClient(info DaemonInfo) *Client {
	// A redirect can target another service on the same hostname, where
	// net/http would otherwise forward the bearer token.
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{
		info:    info,
		baseURL: strings.TrimRight(strings.TrimSpace(info.URL), "/"),
		httpClient: &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: noRedirect,
		},
		sseClient: &http.Client{CheckRedirect: noRedirect},
	}
}

// Info returns the DaemonInfo backing this client.
func (c *Client) Info() DaemonInfo {
	return c.info
}

// Ping verifies the daemon is alive and accepting authenticated RPC calls.
func (c *Client) Ping(ctx context.Context) error {
	return c.Call(ctx, "ping", nil, nil)
}

// InstallHarness asks the host to start a managed install. Acknowledgement also covers a running install.
// Check harness.list for completion. Neither RPC error data nor HTTP response bodies are safe to display.
func (c *Client) InstallHarness(ctx context.Context, harness string) error {
	if !ValidInstallHarness(harness) {
		return HarnessInstallUnknown
	}
	var out struct {
		OK bool `json:"ok"`
	}
	err := c.Call(ctx, "harness.install", map[string]string{"harness": harness}, &out)
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) {
		switch rpcErr.Code {
		case -32601:
			return HarnessInstallUnsupported
		case RPCHarnessError:
			if msg := SafeInstallError(rpcErr.Message); msg != "" {
				return HarnessError(msg)
			}
		}
		return HarnessInstallFailed
	}
	if err != nil || !out.OK {
		return HarnessInstallUnavailable
	}
	return nil
}

// PingInfo asks for host metadata. Only method-not-found identifies an older
// daemon. Authentication, transport and other RPC errors must reach the caller.
func (c *Client) PingInfo(ctx context.Context) (HostInfo, error) {
	var host HostInfo
	err := c.Call(ctx, "host.info", nil, &host)
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == -32601 {
		// Legacy ping supplies version and PID. Fill discovery fields locally.
		host = HostInfo{
			URL: c.baseURL, StartedAt: c.info.StartedAt,
			Version: c.info.Version, PID: c.info.PID,
		}
		err = c.Call(ctx, "ping", nil, &host)
	}
	if err != nil {
		return HostInfo{}, err
	}
	return host, nil
}

// AcquireLock requests an exclusive attachment lease from the host. When this Client already holds the swarm's lease
// for clientID, it presents that lock id, which renews the lease.
func (c *Client) AcquireLock(ctx context.Context, swarmID, clientID, clientLabel, sessionID string, ttlSec int, force bool) (SwarmLock, error) {
	return c.AcquireLockWithID(ctx, swarmID, c.heldLockID(swarmID, clientID), clientID, clientLabel, sessionID, ttlSec, force)
}

// AcquireLockWithID is AcquireLock for a caller that kept the lock id itself, such as a later process. An empty lockID
// asks for a new lease.
func (c *Client) AcquireLockWithID(ctx context.Context, swarmID, lockID, clientID, clientLabel, sessionID string, ttlSec int, force bool) (SwarmLock, error) {
	params := map[string]any{
		"swarmId": swarmID, "clientId": clientID, "clientLabel": clientLabel,
		"sessionId": sessionID, "ttlSeconds": ttlSec, "force": force,
	}
	if lockID != "" {
		params["lockId"] = lockID
	}
	var lock SwarmLock
	err := c.Call(ctx, "swarm.lock.acquire", params, &lock)
	if err == nil && lock.LockID == "" {
		return SwarmLock{}, errors.New("swarm.lock.acquire result missing lockId")
	}
	if err == nil {
		c.rememberLease(swarmID, clientID, lock)
	}
	return lock, err
}

// HeartbeatLock renews an attachment lease.
func (c *Client) HeartbeatLock(ctx context.Context, swarmID, lockID, clientID string, ttlSec int) (SwarmLock, error) {
	var lock SwarmLock
	err := c.Call(ctx, "swarm.lock.heartbeat", map[string]any{
		"swarmId": swarmID, "lockId": lockID, "clientId": clientID, "ttlSeconds": ttlSec,
	}, &lock)
	if err == nil && lock.LockID == "" {
		return SwarmLock{}, errors.New("swarm.lock.heartbeat result missing lockId")
	}
	if err == nil {
		if clientID == "" {
			clientID = lock.ClientID
		}
		c.rememberLease(swarmID, clientID, lock)
	}
	return lock, err
}

// ReleaseLock relinquishes an attachment lease.
func (c *Client) ReleaseLock(ctx context.Context, swarmID, lockID, clientID string, force bool) error {
	err := c.Call(ctx, "swarm.lock.release", map[string]any{
		"swarmId": swarmID, "lockId": lockID, "clientId": clientID, "force": force,
	}, nil)
	if err == nil {
		c.forgetLock(lockID)
		// A forced release, or one that succeeds without an id, leaves no lease on the swarm at all.
		if force || lockID == "" {
			c.forgetSwarmLocks(swarmID)
		}
	}
	return err
}

func (c *Client) heldLockID(swarmID, clientID string) string {
	c.leaseMu.Lock()
	defer c.leaseMu.Unlock()
	held := c.leases[leaseKey{swarmID, strings.TrimSpace(clientID)}]
	if _, dead := c.deadIDs[held.lockID]; dead {
		return ""
	}
	return held.lockID
}

// rememberLease records a grant, unless a higher fencing token shows that the reply arrived late.
func (c *Client) rememberLease(swarmID, clientID string, lock SwarmLock) {
	key := leaseKey{swarmID, strings.TrimSpace(clientID)}
	c.leaseMu.Lock()
	defer c.leaseMu.Unlock()
	if lock.FencingToken < c.leases[key].token {
		return
	}
	if c.leases == nil {
		c.leases = map[leaseKey]grantedLease{}
	}
	c.leases[key] = grantedLease{lock.LockID, lock.FencingToken}
}

func (c *Client) forgetLock(lockID string) {
	c.leaseMu.Lock()
	defer c.leaseMu.Unlock()
	c.forgetLockHeld(lockID)
}

func (c *Client) forgetSwarmLocks(swarmID string) {
	c.leaseMu.Lock()
	defer c.leaseMu.Unlock()
	for key, held := range c.leases {
		if key.swarmID == swarmID {
			c.forgetLockHeld(held.lockID)
		}
	}
}

func (c *Client) forgetLockHeld(lockID string) {
	if lockID == "" {
		return
	}
	if c.deadIDs == nil {
		c.deadIDs = map[string]struct{}{}
	}
	c.deadIDs[lockID] = struct{}{}
}

// GetLock returns the active lease, or nil when the swarm is unlocked. A host redacts the lock id.
func (c *Client) GetLock(ctx context.Context, swarmID string) (*SwarmLock, error) {
	var lock *SwarmLock
	err := c.Call(ctx, "swarm.lock.status", map[string]string{"swarmId": swarmID}, &lock)
	if err == nil && lock != nil && lock.ClientID == "" {
		return nil, errors.New("swarm.lock.status result missing clientId")
	}
	return lock, err
}

// SleepSwarm asks the host to suspend a live swarm.
func (c *Client) SleepSwarm(ctx context.Context, swarmID, reason, lockID string) (SwarmMeta, error) {
	var meta SwarmMeta
	err := c.Call(ctx, "swarm.sleep", map[string]string{
		"swarmId": swarmID, "reason": reason, "lockId": lockID,
	}, &meta)
	if err == nil && meta.SwarmID == "" && meta.PowerState == "" {
		return SwarmMeta{}, errors.New("swarm.sleep result missing swarmId and powerState")
	}
	return meta, err
}

// WakeSwarm asks the host to resume a sleeping swarm.
func (c *Client) WakeSwarm(ctx context.Context, swarmID, lockID string) (SwarmMeta, error) {
	var meta SwarmMeta
	err := c.Call(ctx, "swarm.wake", map[string]string{"swarmId": swarmID, "lockId": lockID}, &meta)
	if err == nil && meta.SwarmID == "" && meta.PowerState == "" {
		return SwarmMeta{}, errors.New("swarm.wake result missing swarmId and powerState")
	}
	return meta, err
}

// Call invokes a JSON-RPC 2.0 method on POST <url>/rpc. With a non-nil out, a null result is an error unless out can
// hold it, that is, out points to a pointer, slice, map or interface.
func (c *Client) Call(ctx context.Context, method string, params any, out any) error {
	reqBody, err := json.Marshal(jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      c.nextID.Add(1),
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/rpc", bytes.NewReader(reqBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.info.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.info.Token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRPCResponseBytes+1))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = resp.Status
		}
		return fmt.Errorf("swarmd HTTP %d: %s", resp.StatusCode, msg)
	}
	if len(body) > maxRPCResponseBytes {
		return fmt.Errorf("swarmd rpc %s: response too large (over %d bytes)", method, maxRPCResponseBytes)
	}
	var rpcResp jsonRPCResponse
	if err := json.Unmarshal(body, &rpcResp); err != nil {
		return fmt.Errorf("decode swarmd rpc response: %w", err)
	}
	if rpcResp.Error != nil {
		if rpcResp.Error.Code == RPCCodeLocked {
			// The host refused whatever lock id the call presented.
			var sent struct {
				Params struct {
					LockID string `json:"lockId"`
				} `json:"params"`
			}
			if json.Unmarshal(reqBody, &sent) == nil {
				c.forgetLock(sent.Params.LockID)
			}
		}
		return rpcResp.Error
	}
	if len(rpcResp.Result) == 0 {
		return fmt.Errorf("decode swarmd rpc response for %s: missing result or error", method)
	}
	if out != nil {
		if bytes.Equal(bytes.TrimSpace(rpcResp.Result), []byte("null")) && !acceptsNull(out) {
			return fmt.Errorf("decode swarmd rpc response for %s: null result", method)
		}
		if err := json.Unmarshal(rpcResp.Result, out); err != nil {
			return fmt.Errorf("decode swarmd rpc result: %w", err)
		}
	}
	return nil
}

func acceptsNull(out any) bool {
	t := reflect.TypeOf(out)
	if t.Kind() != reflect.Pointer {
		return false
	}
	switch t.Elem().Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Interface:
		return true
	}
	return false
}

// StreamEvents subscribes to GET <url>/events (SSE) and invokes onEvent for each
// dispatched event until ctx is cancelled or the stream closes.
func (c *Client) StreamEvents(ctx context.Context, onEvent func(DaemonEvent)) error {
	return c.StreamEventsSince(ctx, "", onEvent)
}

// StreamEventsSince resumes a subscription after lastEventID. As with
// StreamEvents, the caller decides when to reconnect after a disconnect.
func (c *Client) StreamEventsSince(ctx context.Context, lastEventID string, onEvent func(DaemonEvent)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/events", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	if c.info.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.info.Token)
	}

	resp, err := c.sseClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("swarmd SSE HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	reader := bufio.NewReader(resp.Body)
	var (
		curID    string
		curEvent string
		dataBuf  []string
	)
	dispatch := func() {
		if len(dataBuf) == 0 && curEvent == "" {
			curID = ""
			return
		}
		joined := strings.Join(dataBuf, "\n")
		evType := curEvent
		if evType == "" {
			evType = "message"
		}
		if onEvent != nil {
			var raw json.RawMessage
			if json.Valid([]byte(joined)) {
				raw = json.RawMessage(joined)
			} else if joined != "" {
				encoded, _ := json.Marshal(joined)
				raw = json.RawMessage(encoded)
			}
			onEvent(DaemonEvent{
				ID:   curID,
				Type: evType,
				Data: raw,
			})
		}
		curID = ""
		curEvent = ""
		dataBuf = dataBuf[:0]
	}

	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			line = strings.TrimRight(line, "\r\n")
			switch {
			case line == "":
				dispatch()
			case strings.HasPrefix(line, ":"):
				// SSE comment / heartbeat.
			case strings.HasPrefix(line, "id:"):
				curID = strings.TrimPrefix(strings.TrimPrefix(line, "id:"), " ")
			case strings.HasPrefix(line, "event:"):
				curEvent = strings.TrimPrefix(strings.TrimPrefix(line, "event:"), " ")
			case strings.HasPrefix(line, "data:"):
				dataBuf = append(dataBuf, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				dispatch()
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return readErr
		}
	}
}

// EnsureDaemon reuses a live apex-swarmd referenced by <stateDir>/swarmd.json if
// Ping succeeds. Unreadable discovery aborts because a daemon may already own the
// store. Otherwise it spawns binaryPath detached in a new session so it
// survives caller exit and waits until Ping succeeds or ctx expires.
func EnsureDaemon(ctx context.Context, stateDir, binaryPath string) (*Client, DaemonInfo, error) {
	return ensureDaemon(ctx, stateDir, binaryPath, readDiscoveryFile, (*exec.Cmd).Start)
}

func ensureDaemon(ctx context.Context, stateDir, binaryPath string, readFile func(string) ([]byte, error), start func(*exec.Cmd) error) (*Client, DaemonInfo, error) {
	if info, err := readDaemonInfo(stateDir, readFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, DaemonInfo{}, err
	} else if err == nil {
		client := NewClient(info)
		pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		pErr := client.Ping(pingCtx)
		cancel()
		if pErr == nil {
			return client, info, nil
		}
	}
	if strings.TrimSpace(binaryPath) == "" {
		return nil, DaemonInfo{}, errors.New("apex-swarmd is not running and binaryPath is empty")
	}

	cmd := exec.Command(binaryPath, "--state-dir", filepath.Clean(stateDir))
	cmd.Env = append(os.Environ(), "APEX_STATE_DIR="+filepath.Clean(stateDir))
	configureDetachedCommand(cmd)
	devNull, _ := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if devNull != nil {
		cmd.Stdin = devNull
		cmd.Stdout = devNull
		cmd.Stderr = devNull
		defer devNull.Close()
	}
	if err := start(cmd); err != nil {
		return nil, DaemonInfo{}, fmt.Errorf("launch apex-swarmd (%s): %w", binaryPath, err)
	}
	if cmd.Process != nil {
		_ = cmd.Process.Release()
	}

	waitCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
	}

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if info, err := readDaemonInfo(stateDir, readFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, DaemonInfo{}, err
		} else if err == nil {
			client := NewClient(info)
			pingCtx, cancel := context.WithTimeout(waitCtx, 1*time.Second)
			pErr := client.Ping(pingCtx)
			cancel()
			if pErr == nil {
				return client, info, nil
			}
		}
		select {
		case <-waitCtx.Done():
			return nil, DaemonInfo{}, fmt.Errorf("timed out waiting for apex-swarmd to become ready: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}
