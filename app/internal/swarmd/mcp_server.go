package swarmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"apex/internal/quota"
	"apex/internal/reflection"
	"apex/internal/swarm"
)

const (
	mcpServerName         = "apex-swarmd-mcp"
	mcpDefaultProtocolVer = "2025-06-18"
	maxMCPRequestBytes    = 1 << 20 // 1 MiB
	codeMCPParseError     = -32700
	codeMCPInvalidRequest = -32600
	codeMCPMethodNotFound = -32601
	codeMCPInvalidParams  = -32602
)

var mcpSupportedProtocolVersions = []string{
	"2025-06-18",
	"2025-03-26",
	"2024-11-05",
}

// Common tools available to every authenticated swarm member role.
var commonMCPTools = []string{
	"swarm_post",
	"swarm_read",
	"swarm_wait",
	"swarm_status",
	"swarm_reflect",
	"swarm_hardware_request",
	"quota_status",
}

// roleAllowedTools returns the strict allowlist of MCP tools permitted for role.
func roleAllowedTools(role string) []string {
	out := append([]string(nil), commonMCPTools...)
	switch role {
	case swarm.RoleHITL:
		return append(out, "swarm_request", "swarm_sleep", "swarm_wake", "swarm_conclude", "quota_select")
	case swarm.RoleSwarmWorker:
		// Strictly common tools ONLY: no spawning, no subagents, no swarm management.
		return out
	case swarm.RoleFeatureOrchestrator:
		return append(out,
			"swarm_member_add",
			"swarm_member_retire",
			"swarm_merge_submit",
			"swarm_feature_complete",
			"quota_select",
		)
	case swarm.RoleMergeResolver:
		return append(out,
			"swarm_merge_verdict",
			"swarm_spawn_subagent",
			"quota_select",
		)
	case swarm.RoleHardwareWatchdog:
		return append(out,
			"swarm_watchdog_status",
			"swarm_watchdog_decide",
		)
	case swarm.RoleSwarmOrchestrator:
		return append(out,
			"swarm_member_add",
			"swarm_member_retire",
			"swarm_feature_create",
			"swarm_merge_hold",
			"swarm_report_hitl",
			"swarm_set_plan",
			"quota_select",
		)
	default:
		return out
	}
}

func isToolAllowedForRole(role, tool string) bool {
	return slices.Contains(roleAllowedTools(role), tool)
}

type mcpToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func allMCPToolDefs() map[string]mcpToolDef {
	defs := []mcpToolDef{
		{
			Name:        "swarm_request",
			Description: "Send a feature request to the swarm orchestrator, waking the swarm if needed.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"prompt":           map[string]any{"type": "string"},
					"title":            map[string]any{"type": "string"},
					"repoPath":         map[string]any{"type": "string"},
					"tier":             map[string]any{"type": "string"},
					"preferredHarness": map[string]any{"type": "string"},
				},
				"required":             []string{"prompt"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_sleep",
			Description: "Suspend this swarm and its host session while preserving worktrees and history.",
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{"reason": map[string]any{"type": "string"}},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_wake",
			Description: "Wake this swarm and optionally start its host session.",
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{"startHostSession": map[string]any{"type": "boolean"}},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_conclude",
			Description: "Conclude and archive this swarm after explicit operator approval.",
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{"reflectionId": map[string]any{"type": "string"}},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_post",
			Description: "Post a message to the swarm board. Mention members with @name (or @all) to wake waiting agents.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text":    map[string]any{"type": "string", "description": "Message body."},
					"channel": map[string]any{"type": "string", "description": "Optional channel label."},
				},
				"required":             []string{"text"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_read",
			Description: "Read messages from the swarm board. Returns {posts, count}.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"since": map[string]any{"type": "integer", "description": "Return posts with seq > since."},
					"limit": map[string]any{"type": "integer", "description": "Maximum number of posts to return."},
					"seqs":  map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "Exact sequence numbers to fetch."},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_wait",
			Description: "swarm_wait is non-blocking and returns immediately. End your turn after calling it. apex-swarmd wakes you when a mention or event arrives.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"since":        map[string]any{"type": "integer", "description": "Highest seq already read."},
					"mentionsOnly": map[string]any{"type": "boolean", "description": "Wake only on @name or @all mentions (default true)."},
				},
				"required":             []string{"since"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_status",
			Description: "Inspect members, features, merge queue and pending or recent hardware requests. Compact by default.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"compact":       map[string]any{"type": "boolean", "description": "Summarize active work without prompts (default true). Set false for details and telemetry."},
					"includePosts":  map[string]any{"type": "boolean", "description": "Include recent board previews (default false). Use swarm_read for complete posts."},
					"includeKilled": map[string]any{"type": "boolean", "description": "Include killed members (default false)."},
					"postLimit":     map[string]any{"type": "integer", "minimum": 1, "maximum": 50, "description": "Recent posts per swarm when includePosts is true (default 5, maximum 50)."},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_reflect",
			Description: "Write a structured sign-off self-reflection to <stateDir>/reflections/ (separate from .apex/ledger/).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"featureId":        map[string]any{"type": "string"},
					"summary":          map[string]any{"type": "string"},
					"wentRight":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"wentWrong":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"inconsistencies":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"toolingProposals": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"evidence":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"notes":            map[string]any{"type": "string"},
				},
				"required":             []string{"summary"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_hardware_request",
			Description: "Request approval for hardware-intensive tooling or wrappers from the HA Hardware Watchdog.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"toolName":  map[string]any{"type": "string"},
					"purpose":   map[string]any{"type": "string"},
					"command":   map[string]any{"type": "string"},
					"pool":      map[string]any{"type": "string"},
					"commitSha": map[string]any{"type": "string", "description": "Limit approval to this full lowercase Git commit SHA."},
					"expiresAt": map[string]any{"type": "string", "format": "date-time", "description": "Approval expires at this future RFC3339 timestamp."},
				},
				"required":             []string{"toolName", "purpose"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "quota_status",
			Description: "Read live cross-provider quota headroom, cooldowns, and soft limits.",
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
		{
			Name:        "quota_select",
			Description: "Select the highest-headroom provider/model candidate for a capability tier (fast, standard, deep, audit, security).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"tier":             map[string]any{"type": "string"},
					"effort":           map[string]any{"type": "string"},
					"preferredHarness": map[string]any{"type": "string"},
					"excludeHarnesses": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"requireHealthy":   map[string]any{"type": "boolean"},
				},
				"required":             []string{"tier"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_member_add",
			Description: "Spawn a new swarm member (role-restricted: feature-orchestrator may only spawn swarm-worker).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name":      map[string]any{"type": "string"},
					"role":      map[string]any{"type": "string"},
					"brief":     map[string]any{"type": "string"},
					"harness":   map[string]any{"type": "string"},
					"accountId": map[string]any{"type": "string"},
					"model":     map[string]any{"type": "string"},
					"effort":    map[string]any{"type": "string"},
					"tier":      map[string]any{"type": "string"},
					"repoPath":  map[string]any{"type": "string"},
					"featureId": map[string]any{"type": "string"},
					"branch":    map[string]any{"type": "string"},
					"worktree":  map[string]any{"type": "boolean"},
				},
				"required":             []string{"name", "brief"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_member_retire",
			Description: "Retire a swarm member, stop its ACP session, clean up its managed worktree, and record an optional reflection.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name":       map[string]any{"type": "string"},
					"reflection": map[string]any{"type": "string"},
				},
				"required":             []string{"name"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_feature_create",
			Description: "Create a new FeatureTask mainline comb in the swarm.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":               map[string]any{"type": "string"},
					"title":            map[string]any{"type": "string"},
					"prompt":           map[string]any{"type": "string"},
					"repoPath":         map[string]any{"type": "string"},
					"branch":           map[string]any{"type": "string"},
					"orchestratorName": map[string]any{"type": "string"},
				},
				"required":             []string{"title"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_merge_submit",
			Description: "Submit a completed feature branch to the repository's sequential Merge Resolver queue.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"featureId":         map[string]any{"type": "string"},
					"repoPath":          map[string]any{"type": "string"},
					"branch":            map[string]any{"type": "string"},
					"baseBranch":        map[string]any{"type": "string"},
					"resolverName":      map[string]any{"type": "string"},
					"reviewedCommitSha": map[string]any{"type": "string"},
					"reviewedTreeSha":   map[string]any{"type": "string"},
					"reviewedBy":        map[string]any{"type": "string"},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_merge_hold",
			Description: "Set hold=true to pause a queued or reviewing merge request, or false to release it in queue order.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"mrId":       map[string]any{"type": "string"},
					"hold":       map[string]any{"type": "boolean"},
					"holdReason": map[string]any{"type": "string"},
				},
				"required":             []string{"mrId", "hold"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_merge_verdict",
			Description: "Render a DevOps merge verdict (approved or rejected) on the active reviewing merge request.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"mrId":              map[string]any{"type": "string"},
					"status":            map[string]any{"type": "string", "enum": []string{"approved", "rejected"}},
					"reason":            map[string]any{"type": "string"},
					"mergeCommit":       map[string]any{"type": "string"},
					"reviewedCommitSha": map[string]any{"type": "string"},
					"reviewedTreeSha":   map[string]any{"type": "string"},
					"reviewedBy":        map[string]any{"type": "string"},
				},
				"required":             []string{"mrId", "status", "reason"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_feature_complete",
			Description: "Close a feature task after its merge request is approved, notifying the Swarm Orchestrator.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"featureId":    map[string]any{"type": "string"},
					"summary":      map[string]any{"type": "string"},
					"reflectionId": map[string]any{"type": "string"},
				},
				"required":             []string{"summary"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_spawn_subagent",
			Description: "Spawn an ephemeral diagnostic subagent (permitted for merge-resolver CI/conflict diagnostics only).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"brief":   map[string]any{"type": "string"},
					"tier":    map[string]any{"type": "string"},
					"harness": map[string]any{"type": "string"},
					"model":   map[string]any{"type": "string"},
					"effort":  map[string]any{"type": "string"},
				},
				"required":             []string{"brief"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_watchdog_status",
			Description: "Inspect live host resource telemetry, lease pressure, and pending tool requests.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repoPath": map[string]any{"type": "string"},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_watchdog_decide",
			Description: "Approve or reject a pending hardware tool request (hardware-watchdog role only).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"requestId": map[string]any{"type": "string"},
					"status":    map[string]any{"type": "string", "enum": []string{"approved", "rejected"}},
					"note":      map[string]any{"type": "string"},
				},
				"required":             []string{"requestId", "status"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_report_hitl",
			Description: "Send a persisted update, completion summary, escalation, or approval request to the operator's HITL thread.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"kind":      map[string]any{"type": "string", "enum": []string{"update", "completed", "escalation", "approval_needed"}},
					"featureId": map[string]any{"type": "string"},
					"summary":   map[string]any{"type": "string"},
					"body":      map[string]any{"type": "string"},
				},
				"required":             []string{"summary"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "swarm_set_plan",
			Description: "Persist the swarm's structured plan.json.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"goal":    map[string]any{"type": "object"},
					"tasks":   map[string]any{"type": "object"},
					"threads": map[string]any{"type": "array"},
				},
				"additionalProperties": false,
			},
		},
	}

	m := make(map[string]mcpToolDef, len(defs))
	for _, d := range defs {
		m[d.Name] = d
	}
	return m
}

func toolDefinitionsForRole(role string) []mcpToolDef {
	byName := allMCPToolDefs()
	names := roleAllowedTools(role)
	out := make([]mcpToolDef, 0, len(names))
	for _, n := range names {
		if d, ok := byName[n]; ok {
			out = append(out, d)
		}
	}
	return out
}

type mcpRPCEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpTextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpCallToolResult struct {
	Content           []mcpTextContent `json:"content"`
	StructuredContent any              `json:"structuredContent,omitempty"`
	IsError           bool             `json:"isError,omitempty"`
}

func (d *Daemon) handleMCP(w http.ResponseWriter, r *http.Request) {
	// The TCP peer must be local even when the other endpoints accept LAN or public clients.
	if !swarm.IsLoopbackRemoteAddr(r.RemoteAddr) {
		writeHTTPJSON(w, http.StatusForbidden, map[string]string{"error": "loopback required"})
		return
	}
	id, ok := d.runner.LookupToken(r.Header.Get("Authorization"))
	if !ok {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeHTTPJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}

	// DNS-rebinding & CSRF checks (localhost only).
	if !validLocalHost(r.Host) {
		writeHTTPJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden host"})
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && !validLocalOrigin(origin) {
		writeHTTPJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden origin"})
		return
	}

	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Allow", "POST, DELETE")
		writeHTTPJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "SSE stream not offered on /mcp; use POST"})
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPost:
		d.handleMCPPost(w, r, id)
	default:
		w.Header().Set("Allow", "POST, DELETE")
		writeHTTPJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func (d *Daemon) handleMCPPost(w http.ResponseWriter, r *http.Request, id MemberIdentity) {
	if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || mediaType != "application/json" {
			writeHTTPJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "Content-Type must be application/json"})
			return
		}
	}

	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxMCPRequestBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeHTTPJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body exceeds 1 MiB"})
			return
		}
		writeHTTPJSON(w, http.StatusBadRequest, mcpErrResp(json.RawMessage("null"), codeMCPParseError, "failed to read request body"))
		return
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		writeHTTPJSON(w, http.StatusBadRequest, mcpErrResp(json.RawMessage("null"), codeMCPParseError, "empty request body"))
		return
	}
	// A client can hold the body open while its session is revoked.
	if _, ok := d.runner.LookupToken(r.Header.Get("Authorization")); !ok {
		writeHTTPJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}

	if trimmed[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			writeHTTPJSON(w, http.StatusOK, mcpErrResp(json.RawMessage("null"), codeMCPParseError, "invalid JSON: "+err.Error()))
			return
		}
		if len(batch) == 0 {
			writeHTTPJSON(w, http.StatusOK, mcpErrResp(json.RawMessage("null"), codeMCPInvalidRequest, "empty batch"))
			return
		}
		var responses []mcpRPCResponse
		for _, item := range batch {
			// A preceding sleep or conclude can revoke this very session.
			if _, ok := d.runner.LookupToken(r.Header.Get("Authorization")); !ok {
				break
			}
			if resp, hasResp := d.processMCPOne(r.Context(), id, item); hasResp {
				responses = append(responses, resp)
			}
		}
		if len(responses) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeHTTPJSON(w, http.StatusOK, responses)
		return
	}

	resp, hasResp := d.processMCPOne(r.Context(), id, trimmed)
	if !hasResp {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeHTTPJSON(w, http.StatusOK, resp)
}

func (d *Daemon) processMCPOne(ctx context.Context, id MemberIdentity, raw json.RawMessage) (mcpRPCResponse, bool) {
	var env mcpRPCEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return mcpErrResp(json.RawMessage("null"), codeMCPParseError, "invalid JSON: "+err.Error()), true
	}
	if env.JSONRPC != "2.0" {
		return mcpErrResp(normalizeRPCID(env.ID), codeMCPInvalidRequest, `jsonrpc must be "2.0"`), true
	}
	hasID := len(env.ID) > 0 && string(bytes.TrimSpace(env.ID)) != "null"
	if env.Method == "" {
		if len(env.Result) > 0 || len(env.Error) > 0 {
			return mcpRPCResponse{}, false
		}
		return mcpErrResp(normalizeRPCID(env.ID), codeMCPInvalidRequest, "missing method"), true
	}
	if !hasID {
		// Notifications such as notifications/initialized return 202 Accepted.
		return mcpRPCResponse{}, false
	}

	res, rpcErr := d.dispatchMCP(ctx, id, env.Method, env.Params)
	if rpcErr != nil {
		return mcpRPCResponse{JSONRPC: "2.0", ID: env.ID, Error: rpcErr}, true
	}
	return mcpRPCResponse{JSONRPC: "2.0", ID: env.ID, Result: res}, true
}

func (d *Daemon) dispatchMCP(ctx context.Context, id MemberIdentity, method string, params json.RawMessage) (any, *mcpRPCError) {
	switch method {
	case "initialize":
		var req struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(params) > 0 && string(bytes.TrimSpace(params)) != "null" {
			if err := json.Unmarshal(params, &req); err != nil {
				return nil, &mcpRPCError{Code: codeMCPInvalidParams, Message: "initialize params: " + err.Error()}
			}
		}
		ver := mcpDefaultProtocolVer
		if slices.Contains(mcpSupportedProtocolVersions, req.ProtocolVersion) {
			ver = req.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": ver,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    mcpServerName,
				"version": d.cfg.Version,
			},
			"instructions": fmt.Sprintf("Authenticated swarm member %q (role=%s, swarm=%s). Only tools allowed for your role are exposed and permitted.",
				id.MemberName, id.Role, id.SwarmID),
		}, nil

	case "ping":
		return map[string]any{}, nil

	case "tools/list":
		return map[string]any{
			"tools": toolDefinitionsForRole(id.Role),
		}, nil

	case "tools/call":
		var call struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
			Meta      json.RawMessage `json:"_meta,omitempty"`
		}
		if err := decodeStrictJSON(params, &call); err != nil {
			return nil, &mcpRPCError{Code: codeMCPInvalidParams, Message: "tools/call params: " + err.Error()}
		}
		if strings.TrimSpace(call.Name) == "" {
			return nil, &mcpRPCError{Code: codeMCPInvalidParams, Message: "tools/call requires name"}
		}
		return d.callMCPTool(ctx, id, call.Name, call.Arguments), nil

	default:
		return nil, &mcpRPCError{Code: codeMCPMethodNotFound, Message: "method not found: " + method}
	}
}

// Only declared tool arguments may cross the trusted boundary. In particular,
// the session chooses neither its swarm, its posting identity nor a lock ID.
func (d *Daemon) callHITLTool(ctx context.Context, id MemberIdentity, name string, rawArgs json.RawMessage) mcpCallToolResult {
	args := make(map[string]json.RawMessage)
	if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
		return mcpToolError(err)
	}
	props, _ := allMCPToolDefs()[name].InputSchema["properties"].(map[string]any)
	for key := range args {
		if _, ok := props[key]; !ok {
			return mcpToolError(fmt.Errorf("unknown argument %q", key))
		}
	}
	args["swarmId"], _ = json.Marshal(id.SwarmID)
	raw, err := json.Marshal(args)
	if err != nil {
		return mcpToolError(err)
	}
	result, rpcErr := d.dispatchHITL(ctx, strings.Replace(name, "_", ".", 1), raw)
	if rpcErr != nil {
		return mcpToolError(errors.New(rpcErr.Message))
	}
	return mcpToolOutcome(result, nil)
}

func (d *Daemon) callMCPTool(ctx context.Context, id MemberIdentity, name string, rawArgs json.RawMessage) mcpCallToolResult {
	// STRICT server-side RBAC check before any tool execution.
	if !isToolAllowedForRole(id.Role, name) {
		return mcpToolError(fmt.Errorf("permission denied: role %q is not allowed to call tool %q", id.Role, name))
	}

	if id.Role == swarm.RoleHITL {
		switch name {
		case "swarm_request", "swarm_post", "swarm_sleep", "swarm_wake", "swarm_conclude":
			return d.callHITLTool(ctx, id, name, rawArgs)
		}
	}
	caller := d.lookupMember(id.SwarmID, id.MemberName)

	switch name {
	case "swarm_post":
		var args struct {
			Text    string `json:"text"`
			Channel string `json:"channel,omitempty"`
		}
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		res, err := d.postAndWake(id.SwarmID, id.MemberName, args.Text, args.Channel)
		return mcpToolOutcome(res, err)

	case "swarm_read":
		var args struct {
			Since int   `json:"since,omitempty"`
			Limit int   `json:"limit,omitempty"`
			Seqs  []int `json:"seqs,omitempty"`
		}
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		posts, err := d.store.ReadBoard(id.SwarmID, args.Since, args.Limit, args.Seqs)
		return mcpToolOutcome(swarm.NewBoardReadResult(posts), err)

	case "swarm_wait":
		var args struct {
			Since        int   `json:"since"`
			MentionsOnly *bool `json:"mentionsOnly,omitempty"`
		}
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		mentionsOnly := true
		if args.MentionsOnly != nil {
			mentionsOnly = *args.MentionsOnly
		}
		since := max(args.Since, 0)
		if id.Role == swarm.RoleHITL {
			// The host session parks between prompts without a member record.
			return mcpToolOutcome(map[string]any{"state": swarm.MemberStateWaiting, "waitSince": since, "mentionsOnly": mentionsOnly}, nil)
		}
		// Preserve working until delivery completes. Never undo a concurrent sleep.
		m, err := d.store.UpdateMember(id.SwarmID, id.MemberName, func(member *swarm.Member) error {
			if member.Killed || member.State == swarm.MemberStateKilled || member.State == swarm.MemberStateStopped {
				return fmt.Errorf("cannot wait inactive member %q", id.MemberName)
			}
			if member.State != swarm.MemberStateWorking {
				member.State = swarm.MemberStateWaiting
			}
			member.WaitSince = since
			member.MentionsOnly = mentionsOnly
			member.LastReadSeq = max(member.LastReadSeq, since)
			return nil
		})
		if err == nil {
			d.emitSwarmUpdated(id.SwarmID)
		}
		return mcpToolOutcome(map[string]any{
			"name": m.Name, "role": m.Role, "state": m.State, "waitSince": m.WaitSince,
			"mentionsOnly": m.MentionsOnly, "lastReadSeq": m.LastReadSeq,
		}, err)

	case "swarm_status":
		var args swarm.StatusOptions
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		snap, err := d.store.LoadSwarm(id.SwarmID)
		return mcpToolOutcome(d.clientSnapshot(snap).Status(args), err)

	case "swarm_reflect":
		var args struct {
			FeatureID        string   `json:"featureId,omitempty"`
			Summary          string   `json:"summary"`
			WentRight        []string `json:"wentRight,omitempty"`
			WentWrong        []string `json:"wentWrong,omitempty"`
			Inconsistencies  []string `json:"inconsistencies,omitempty"`
			ToolingProposals []string `json:"toolingProposals,omitempty"`
			Evidence         []string `json:"evidence,omitempty"`
			Notes            string   `json:"notes,omitempty"`
		}
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		fid := args.FeatureID
		if fid == "" && caller != nil {
			fid = caller.FeatureID
		}
		repoPath := ""
		harness := ""
		model := ""
		if caller != nil {
			repoPath = caller.RepoPath
			harness = caller.Harness
			model = caller.Model
		}
		entry, err := d.reflectionStore(repoPath).Write(reflection.Reflection{
			SwarmID:          id.SwarmID,
			FeatureID:        fid,
			RepoPath:         repoPath,
			Role:             id.Role,
			AgentName:        id.MemberName,
			Harness:          harness,
			Model:            model,
			Summary:          args.Summary,
			WentRight:        args.WentRight,
			WentWrong:        args.WentWrong,
			Inconsistencies:  args.Inconsistencies,
			ToolingProposals: args.ToolingProposals,
			Evidence:         args.Evidence,
			Notes:            args.Notes,
		})
		if err == nil {
			_, _ = d.store.UpdateMember(id.SwarmID, id.MemberName, func(m *swarm.Member) error {
				m.ReflectionID = entry.ID
				return nil
			})
			d.emitSwarmUpdated(id.SwarmID)
		}
		return mcpToolOutcome(entry, err)

	case "swarm_hardware_request":
		var args hardwareToolArgs
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		req, err := d.requestHardwareTool(id.SwarmID, id.MemberName, args)
		return mcpToolOutcome(req, err)

	case "quota_status":
		return mcpToolOutcome(d.quota.Snapshot(), nil)

	case "quota_select":
		var args quota.RouteRequest
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		dec, err := d.quota.SelectForTier(args)
		return mcpToolOutcome(dec, err)

	case "swarm_member_add":
		var args struct {
			Name      string `json:"name"`
			Role      string `json:"role,omitempty"`
			Brief     string `json:"brief"`
			Harness   string `json:"harness,omitempty"`
			AccountID string `json:"accountId,omitempty"`
			Model     string `json:"model,omitempty"`
			Effort    string `json:"effort,omitempty"`
			Tier      string `json:"tier,omitempty"`
			RepoPath  string `json:"repoPath,omitempty"`
			FeatureID string `json:"featureId,omitempty"`
			Branch    string `json:"branch,omitempty"`
			Worktree  *bool  `json:"worktree,omitempty"`
		}
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		targetRole := strings.TrimSpace(args.Role)
		if id.Role == swarm.RoleFeatureOrchestrator {
			if targetRole == "" {
				targetRole = swarm.RoleSwarmWorker
			}
			if targetRole != swarm.RoleSwarmWorker {
				return mcpToolError(fmt.Errorf("permission denied: role %q may only spawn %q (got %q)",
					id.Role, swarm.RoleSwarmWorker, targetRole))
			}
			if caller != nil && caller.FeatureID != "" && args.FeatureID == "" {
				args.FeatureID = caller.FeatureID
			}
		} else if id.Role == swarm.RoleSwarmOrchestrator {
			if targetRole == "" {
				return mcpToolError(errors.New("role is required"))
			}
			switch targetRole {
			case swarm.RoleFeatureOrchestrator, swarm.RoleMergeResolver, swarm.RoleHardwareWatchdog, swarm.RoleSwarmWorker:
			default:
				return mcpToolError(fmt.Errorf("permission denied: role %q cannot spawn %q", id.Role, targetRole))
			}
		}
		repoPath := args.RepoPath
		if repoPath == "" && caller != nil {
			repoPath = caller.RepoPath
		}
		m, err := d.runner.SpawnMember(ctx, SpawnMemberOpts{
			SwarmID:          id.SwarmID,
			Name:             args.Name,
			Role:             targetRole,
			Brief:            args.Brief,
			Harness:          args.Harness,
			AccountID:        args.AccountID,
			Model:            args.Model,
			Effort:           args.Effort,
			Tier:             args.Tier,
			PreferredHarness: d.getPreferredHarness(id.SwarmID),
			RepoPath:         repoPath,
			FeatureID:        args.FeatureID,
			SpawnedBy:        id.MemberName,
			Branch:           args.Branch,
			Worktree:         args.Worktree,
			Lazy:             targetRole == swarm.RoleHardwareWatchdog && strings.TrimSpace(args.Brief) == "",
		})
		return memberOutcome(m, err)

	case "swarm_member_retire":
		var args struct {
			Name       string `json:"name"`
			Reflection string `json:"reflection,omitempty"`
		}
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		target := d.lookupMember(id.SwarmID, args.Name)
		if target == nil {
			return mcpToolError(fmt.Errorf("member %q not found", args.Name))
		}
		if id.Role == swarm.RoleFeatureOrchestrator {
			if target.Role != swarm.RoleSwarmWorker {
				return mcpToolError(fmt.Errorf("permission denied: %q can only retire %q members", id.Role, swarm.RoleSwarmWorker))
			}
			if caller != nil && caller.FeatureID != "" && target.FeatureID != caller.FeatureID {
				return mcpToolError(fmt.Errorf("permission denied: worker %q belongs to feature %q, not %q",
					args.Name, target.FeatureID, caller.FeatureID))
			}
		}
		m, err := d.retireMemberWithReflection(id.SwarmID, args.Name, jsonStringOrRaw(args.Reflection))
		return memberOutcome(m, err)

	case "swarm_feature_create":
		var args swarm.CreateFeatureOpts
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		ft, err := d.store.CreateFeature(id.SwarmID, args)
		if err == nil {
			_ = d.store.TouchSwarmActivity(id.SwarmID)
			d.emitSwarmUpdated(id.SwarmID)
		}
		return mcpToolOutcome(ft, err)

	case "swarm_merge_submit":
		var args swarm.SubmitMergeRequestOpts
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		if args.FeatureID == "" && caller != nil {
			args.FeatureID = caller.FeatureID
		}
		if args.RepoPath == "" && caller != nil {
			args.RepoPath = caller.RepoPath
		}
		args.SubmittedBy = id.MemberName
		mr, err := d.submitMergeAndWake(id.SwarmID, args)
		return mcpToolOutcome(mr, err)

	case "swarm_merge_hold":
		var args mergeHoldArgs
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		mr, err := d.holdMergeAndWake(id.SwarmID, id.MemberName, args)
		return mcpToolOutcome(mr, err)

	case "swarm_merge_verdict":
		var args struct {
			MRID        string `json:"mrId"`
			Status      string `json:"status"`
			Reason      string `json:"reason"`
			MergeCommit string `json:"mergeCommit,omitempty"`
			swarm.MergeReview
		}
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		mr, err := d.reviewMergeAndWake(id.SwarmID, args.MRID, id.MemberName, args.Status, args.Reason, args.MergeCommit, args.MergeReview)
		return mcpToolOutcome(mr, err)

	case "swarm_feature_complete":
		var args struct {
			FeatureID    string `json:"featureId,omitempty"`
			Summary      string `json:"summary"`
			ReflectionID string `json:"reflectionId,omitempty"`
		}
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		fid := args.FeatureID
		if fid == "" && caller != nil {
			fid = caller.FeatureID
		}
		ft, err := d.completeFeatureAndWake(id.SwarmID, fid, args.Summary, args.ReflectionID)
		return mcpToolOutcome(ft, err)

	case "swarm_spawn_subagent":
		var args struct {
			Brief   string `json:"brief"`
			Tier    string `json:"tier,omitempty"`
			Harness string `json:"harness,omitempty"`
			Model   string `json:"model,omitempty"`
			Effort  string `json:"effort,omitempty"`
		}
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		repoPath := ""
		if caller != nil {
			repoPath = caller.RepoPath
		}
		res, err := d.runner.SpawnDiagnosticSubagent(
			ctx,
			id.SwarmID,
			id.MemberName,
			repoPath,
			args.Brief,
			args.Tier,
			d.getPreferredHarness(id.SwarmID),
			args.Harness,
			args.Model,
			args.Effort,
		)
		return mcpToolOutcome(res, err)

	case "swarm_watchdog_status":
		var args struct {
			RepoPath string `json:"repoPath,omitempty"`
		}
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		snap := d.watchdog.Snapshot(args.RepoPath)
		reqs, _ := d.watchdogFor(id.SwarmID).ListToolRequests("")
		return mcpToolOutcome(map[string]any{
			"snapshot":     snap,
			"toolRequests": reqs,
		}, nil)

	case "swarm_watchdog_decide":
		var args struct {
			RequestID string `json:"requestId"`
			Status    string `json:"status"`
			Note      string `json:"note,omitempty"`
		}
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		decided, err := d.decideHardwareTool(id.SwarmID, args.RequestID, id.Role, args.Status, args.Note)
		return mcpToolOutcome(decided, err)

	case "swarm_report_hitl":
		var args struct {
			Kind      string `json:"kind,omitempty"`
			FeatureID string `json:"featureId,omitempty"`
			Summary   string `json:"summary"`
			Body      string `json:"body,omitempty"`
		}
		if err := decodeOptionalStrictJSON(rawArgs, &args); err != nil {
			return mcpToolError(err)
		}
		msg, err := d.store.EnqueueHITL(id.SwarmID, swarm.HITLMessage{
			From:      id.MemberName,
			Kind:      args.Kind,
			FeatureID: args.FeatureID,
			Summary:   args.Summary,
			Body:      args.Body,
		})
		if err == nil {
			d.broadcast("swarm.hitl", msg)
			d.emitSwarmUpdated(id.SwarmID)
			if d.hostSessions != nil {
				report := fmt.Sprintf("%s [%s] %s\n%s\n%s", msg.From, msg.Kind, msg.FeatureID, msg.Summary, msg.Body)
				d.hostSessions.Notify(id.SwarmID, strings.TrimSpace(report))
			}
		}
		return mcpToolOutcome(msg, err)

	case "swarm_set_plan":
		var plan swarm.Plan
		if err := decodeOptionalStrictJSON(rawArgs, &plan); err != nil {
			return mcpToolError(err)
		}
		err := d.store.SetPlan(id.SwarmID, &plan)
		if err == nil {
			d.emitSwarmUpdated(id.SwarmID)
		}
		return mcpToolOutcome(map[string]any{"ok": err == nil}, err)

	default:
		return mcpToolError(fmt.Errorf("unknown tool %q", name))
	}
}

func (d *Daemon) lookupMember(swarmID, name string) *swarm.Member {
	snap, err := d.store.LoadSwarm(swarmID)
	if err != nil {
		return nil
	}
	for i := range snap.Members {
		if snap.Members[i].Name == name {
			cp := snap.Members[i]
			return &cp
		}
	}
	return nil
}

func jsonStringOrRaw(s string) json.RawMessage {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	b, _ := json.Marshal(s)
	return b
}

func memberOutcome(m swarm.Member, err error) mcpCallToolResult {
	m.Task, m.LastPostSnippet = "", ""
	return mcpToolOutcome(m, err)
}

func mcpToolError(err error) mcpCallToolResult {
	return mcpCallToolResult{
		Content: []mcpTextContent{{Type: "text", Text: err.Error()}},
		IsError: true,
	}
}

func mcpToolOutcome(res any, err error) mcpCallToolResult {
	if err != nil {
		return mcpToolError(err)
	}
	b, mErr := json.Marshal(res)
	if mErr != nil {
		return mcpToolError(mErr)
	}
	result := mcpCallToolResult{
		Content: []mcpTextContent{{Type: "text", Text: string(b)}},
	}
	// MCP requires structuredContent to be an object.
	if len(b) > 0 && b[0] == '{' {
		result.StructuredContent = res
	}
	return result
}

func mcpErrResp(id json.RawMessage, code int, msg string) mcpRPCResponse {
	return mcpRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &mcpRPCError{Code: code, Message: msg},
	}
}

func normalizeRPCID(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func decodeOptionalStrictJSON(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	return decodeStrictJSON(trimmed, dst)
}

func decodeStrictJSON(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("empty JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

func validLocalHost(host string) bool {
	if host == "" {
		return false
	}
	h := host
	if u, err := url.Parse("http://" + host); err == nil {
		h = u.Hostname()
	}
	return h == "127.0.0.1" || strings.EqualFold(h, "localhost") || h == "::1"
}

func validLocalOrigin(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	h := u.Hostname()
	return h == "127.0.0.1" || strings.EqualFold(h, "localhost") || h == "::1"
}

func writeHTTPJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}
