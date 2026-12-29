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
	"strings"
	"sync/atomic"
	"time"
)

const daemonInfoFile = "swarmd.json"

// DaemonInfoPath returns <stateDir>/swarmd.json.
func DaemonInfoPath(stateDir string) string {
	return filepath.Join(filepath.Clean(stateDir), daemonInfoFile)
}

// ReadDaemonInfo reads daemon discovery metadata from <stateDir>/swarmd.json.
func ReadDaemonInfo(stateDir string) (DaemonInfo, error) {
	data, err := os.ReadFile(DaemonInfoPath(stateDir))
	if err != nil {
		return DaemonInfo{}, err
	}
	var info DaemonInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return DaemonInfo{}, fmt.Errorf("parse %s: %w", daemonInfoFile, err)
	}
	if strings.TrimSpace(info.URL) == "" {
		return DaemonInfo{}, errors.New("swarmd.json missing url")
	}
	return info, nil
}

// WriteDaemonInfo writes <stateDir>/swarmd.json atomically with 0600 permissions.
func WriteDaemonInfo(stateDir string, info DaemonInfo) error {
	dir := filepath.Clean(stateDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".swarmd-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), DaemonInfoPath(dir))
}

// RemoveDaemonInfo deletes <stateDir>/swarmd.json if present.
func RemoveDaemonInfo(stateDir string) error {
	err := os.Remove(DaemonInfoPath(stateDir))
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
}

// NewClient constructs a Client from DaemonInfo.
func NewClient(info DaemonInfo) *Client {
	return &Client{
		info:    info,
		baseURL: strings.TrimRight(strings.TrimSpace(info.URL), "/"),
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
		sseClient: &http.Client{},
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

// Call invokes a JSON-RPC 2.0 method on POST <url>/rpc.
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

	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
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
	var rpcResp jsonRPCResponse
	if err := json.Unmarshal(body, &rpcResp); err != nil {
		return fmt.Errorf("decode swarmd rpc response: %w", err)
	}
	if rpcResp.Error != nil {
		return rpcResp.Error
	}
	if out != nil && len(rpcResp.Result) > 0 && !bytes.Equal(bytes.TrimSpace(rpcResp.Result), []byte("null")) {
		if err := json.Unmarshal(rpcResp.Result, out); err != nil {
			return fmt.Errorf("decode swarmd rpc result: %w", err)
		}
	}
	return nil
}

// StreamEvents subscribes to GET <url>/events (SSE) and invokes onEvent for each
// dispatched event until ctx is cancelled or the stream closes.
func (c *Client) StreamEvents(ctx context.Context, onEvent func(DaemonEvent)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/events", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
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
// Ping succeeds; otherwise it spawns binaryPath detached in a new session so it
// survives caller exit and waits until Ping succeeds or ctx expires.
func EnsureDaemon(ctx context.Context, stateDir, binaryPath string) (*Client, DaemonInfo, error) {
	if info, err := ReadDaemonInfo(stateDir); err == nil {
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
	if err := cmd.Start(); err != nil {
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
		if info, err := ReadDaemonInfo(stateDir); err == nil {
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
