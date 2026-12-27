// Package mcpserver implements `apex mcp serve`: a stdio JSON-RPC 2.0 MCP server directly backed by apex's ledger,
// board, skill/toolbox, and global-store packages with role-scoped tool gating (coordinator vs worker).
package mcpserver

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"apex/internal/board"
	"apex/internal/globalstore"
	"apex/internal/layout"
	"apex/internal/ledger"
	"apex/internal/repo"
	"apex/internal/skills"
)

const (
	RoleCoordinator = "coordinator"
	RoleWorker      = "worker"

	protocolVersion = "2024-11-05"
	maxMessageBytes = 10 * 1024 * 1024
)

// Server serves MCP JSON-RPC 2.0 requests over an io.Reader/io.Writer pair.
type Server struct {
	WorkDir string
	Role    string // coordinator | worker
	Version string
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolCallResult struct {
	Content []textContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// ValidateRole checks that role is "coordinator" or "worker".
func ValidateRole(role string) (string, error) {
	r := strings.ToLower(strings.TrimSpace(role))
	if r == "" {
		return RoleCoordinator, nil
	}
	if r != RoleCoordinator && r != RoleWorker {
		return "", fmt.Errorf("role must be %q or %q, got %q", RoleCoordinator, RoleWorker, role)
	}
	return r, nil
}

// Tools returns the MCP tools visible to the configured role. Workers never receive ledger-writing or state-sync tools.
func (s *Server) Tools() []toolDef {
	defs := []toolDef{
		{
			Name:        "ledger_list",
			Description: "List items in an agent/coordinator ledger.",
			InputSchema: objSchema(map[string]any{
				"agent":  strProp("Ledger agent/coordinator name (e.g. orchestrator, main, ui)."),
				"status": strProp("Comma-separated statuses (open,in-progress,closed) or 'all'. Default: in-progress,open."),
				"kind":   strProp("Optional kind filter: task or followup."),
				"dir":    strProp("Optional repo/worktree directory override."),
			}, "agent"),
		},
		{
			Name:        "ledger_show",
			Description: "Read one ledger item's frontmatter, claim state, and markdown body.",
			InputSchema: objSchema(map[string]any{
				"agent": strProp("Ledger agent/coordinator name."),
				"id":    intProp("Numeric item ID."),
				"dir":   strProp("Optional repo/worktree directory override."),
			}, "agent", "id"),
		},
		{
			Name:        "board_status",
			Description: "Read the multi-coordinator board: Needs-You items, coordinator cards, active claims, path overlaps, and merge queue.",
			InputSchema: objSchema(map[string]any{
				"coordinator": strProp("Optional coordinator name filter."),
				"dir":         strProp("Optional repo/worktree directory override."),
			}),
		},
		{
			Name:        "toolbox_search",
			Description: "Search discovered repo, toolbox, and global skills.",
			InputSchema: objSchema(map[string]any{
				"query": strProp("Search query terms (empty lists all discovered skills)."),
				"kind":  strProp("Optional skill kind filter (e.g. worker-skill, protocol, agent)."),
				"tag":   strProp("Optional tag filter."),
				"limit": intProp("Maximum results (default 10)."),
				"dir":   strProp("Optional repo/worktree directory override."),
			}),
		},
		{
			Name:        "toolbox_show",
			Description: "Show one discovered skill's metadata and optional full SKILL.md body.",
			InputSchema: objSchema(map[string]any{
				"name": strProp("Skill name or domain/name."),
				"body": boolProp("Include full SKILL.md body text (default true)."),
				"dir":  strProp("Optional repo/worktree directory override."),
			}, "name"),
		},
	}
	if s.Role == RoleWorker {
		return defs
	}
	defs = append(defs,
		toolDef{
			Name:        "ledger_add",
			Description: "File a new open task or followup item in a ledger (coordinator only).",
			InputSchema: objSchema(map[string]any{
				"agent": strProp("Ledger agent/coordinator name."),
				"kind":  strProp("Item kind: task or followup."),
				"title": strProp("Single-line item title."),
				"dir":   strProp("Optional repo/worktree directory override."),
			}, "agent", "kind", "title"),
		},
		toolDef{
			Name:        "ledger_update",
			Description: "Mutate a ledger item safely under per-item OS lock: start, claim, release, log, set, reopen, or retitle (coordinator only).",
			InputSchema: objSchema(map[string]any{
				"agent":   strProp("Ledger agent/coordinator name."),
				"id":      intProp("Numeric item ID."),
				"action":  strProp("Mutation: start, claim, release, log, set, reopen, or retitle."),
				"owner":   strProp("Owner name for claim/release."),
				"ttl":     strProp("Claim TTL duration (e.g. 30m)."),
				"start":   boolProp("For claim: also transition open -> in-progress."),
				"force":   boolProp("For release: force release another owner's claim."),
				"line":    strProp("For log: single-line bullet to append under ## Log."),
				"section": strProp("For set: goal, approach, log, or outcome."),
				"content": strProp("For set: replacement section content."),
				"title":   strProp("For retitle: new single-line title."),
				"dir":     strProp("Optional repo/worktree directory override."),
			}, "agent", "id", "action"),
		},
		toolDef{
			Name:        "ledger_close",
			Description: "Close a ledger item with a one-line reason and clear any active claim (coordinator only).",
			InputSchema: objSchema(map[string]any{
				"agent":  strProp("Ledger agent/coordinator name."),
				"id":     intProp("Numeric item ID."),
				"reason": strProp("One-line close reason (e.g. 'done: ...')."),
				"dir":    strProp("Optional repo/worktree directory override."),
			}, "agent", "id", "reason"),
		},
		toolDef{
			Name:        "state_sync",
			Description: "Sync the Global Apex Store or read/append Global Apex Notes (coordinator only).",
			InputSchema: objSchema(map[string]any{
				"action":  strProp("Action: sync (default), status, notes_show, or notes_append."),
				"message": strProp("Optional Git commit message for sync."),
				"no_pull": boolProp("Skip git pull --rebase during sync."),
				"no_push": boolProp("Skip git push during sync."),
				"file":    strProp("For notes actions: GLOBAL.md (default) or RULES.md."),
				"line":    strProp("For notes_append: single-line note to persist globally."),
			}),
		},
	)
	return defs
}

// Serve runs the stdio JSON-RPC loop until r reaches EOF.
func (s *Server) Serve(r io.Reader, w io.Writer) error {
	if s.Role == "" {
		s.Role = RoleCoordinator
	}
	if s.Version == "" {
		s.Version = "0.1.0"
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), maxMessageBytes)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
			})
			continue
		}
		resp := s.Handle(req)
		if resp == nil {
			continue // notification
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return sc.Err()
}

// Handle processes a single JSON-RPC request and returns nil for notifications.
func (s *Server) Handle(req rpcRequest) *rpcResponse {
	isNotification := len(req.ID) == 0 || string(req.ID) == "null"
	switch req.Method {
	case "initialize":
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": protocolVersion,
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "apex",
					"version": s.Version,
				},
			},
		}
	case "notifications/initialized":
		if isNotification {
			return nil
		}
		return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "ping":
		return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": s.Tools()},
		}
	case "tools/call":
		var params toolCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return &rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: "invalid params: " + err.Error()},
			}
		}
		res := s.callTool(params.Name, params.Arguments)
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  res,
		}
	default:
		if isNotification {
			return nil
		}
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)},
		}
	}
}

func (s *Server) resolveRoot(overrideDir string) (string, error) {
	d := strings.TrimSpace(overrideDir)
	if d == "" {
		d = s.WorkDir
	}
	return repo.Main(d)
}

func (s *Server) callTool(name string, rawArgs json.RawMessage) toolCallResult {
	if s.Role == RoleWorker {
		switch name {
		case "ledger_add", "ledger_update", "ledger_close", "state_sync":
			return errResult(fmt.Sprintf("tool %q is denied for role %q (read-only worker boundary)", name, s.Role))
		}
	}
	switch name {
	case "ledger_list":
		var args struct {
			Agent  string `json:"agent"`
			Status string `json:"status"`
			Kind   string `json:"kind"`
			Dir    string `json:"dir"`
		}
		if err := unmarshalArgs(rawArgs, &args); err != nil {
			return errResult(err.Error())
		}
		root, err := s.resolveRoot(args.Dir)
		if err != nil {
			return errResult(err.Error())
		}
		l, err := ledger.Open(root, args.Agent)
		if err != nil {
			return errResult(err.Error())
		}
		items, err := l.List()
		if err != nil {
			return errResult(err.Error())
		}
		statusFilter := parseStatusSet(args.Status)
		now := time.Now().UTC()
		out := make([]map[string]any, 0, len(items))
		for _, it := range items {
			if statusFilter != nil && !statusFilter[it.Status] {
				continue
			}
			if args.Kind != "" && it.Kind != args.Kind {
				continue
			}
			out = append(out, map[string]any{
				"id":            fmt.Sprintf("%03d", it.ID),
				"title":         it.Title,
				"kind":          it.Kind,
				"status":        it.Status,
				"claimed_by":    it.ClaimedBy,
				"claimed_until": it.ClaimedUntil,
				"claim_active":  it.IsClaimActive(now),
			})
		}
		return jsonResult(map[string]any{"agent": args.Agent, "items": out, "count": len(out)})

	case "ledger_show":
		var args struct {
			Agent string `json:"agent"`
			ID    int    `json:"id"`
			Dir   string `json:"dir"`
		}
		if err := unmarshalArgs(rawArgs, &args); err != nil {
			return errResult(err.Error())
		}
		root, err := s.resolveRoot(args.Dir)
		if err != nil {
			return errResult(err.Error())
		}
		l, err := ledger.Open(root, args.Agent)
		if err != nil {
			return errResult(err.Error())
		}
		it, err := l.Get(args.ID)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(map[string]any{
			"id":            fmt.Sprintf("%03d", it.ID),
			"title":         it.Title,
			"kind":          it.Kind,
			"status":        it.Status,
			"created":       it.Created,
			"closed":        it.Closed,
			"reason":        it.Reason,
			"claimed_by":    it.ClaimedBy,
			"claimed_until": it.ClaimedUntil,
			"claim_active":  it.IsClaimActive(time.Now().UTC()),
			"body":          it.Body,
			"path":          l.Path(args.ID),
		})

	case "ledger_add":
		var args struct {
			Agent string `json:"agent"`
			Kind  string `json:"kind"`
			Title string `json:"title"`
			Dir   string `json:"dir"`
		}
		if err := unmarshalArgs(rawArgs, &args); err != nil {
			return errResult(err.Error())
		}
		root, err := s.resolveRoot(args.Dir)
		if err != nil {
			return errResult(err.Error())
		}
		l, err := ledger.Open(root, args.Agent)
		if err != nil {
			return errResult(err.Error())
		}
		it, p, err := l.Add(args.Kind, args.Title)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(map[string]any{"id": fmt.Sprintf("%03d", it.ID), "path": p, "title": it.Title, "status": it.Status})

	case "ledger_update":
		var args struct {
			Agent   string `json:"agent"`
			ID      int    `json:"id"`
			Action  string `json:"action"`
			Owner   string `json:"owner"`
			TTL     string `json:"ttl"`
			Start   bool   `json:"start"`
			Force   bool   `json:"force"`
			Line    string `json:"line"`
			Section string `json:"section"`
			Content string `json:"content"`
			Title   string `json:"title"`
			Dir     string `json:"dir"`
		}
		if err := unmarshalArgs(rawArgs, &args); err != nil {
			return errResult(err.Error())
		}
		root, err := s.resolveRoot(args.Dir)
		if err != nil {
			return errResult(err.Error())
		}
		l, err := ledger.Open(root, args.Agent)
		if err != nil {
			return errResult(err.Error())
		}
		switch strings.ToLower(strings.TrimSpace(args.Action)) {
		case "start":
			err = l.Start(args.ID)
		case "claim":
			ttl := ledger.DefaultClaimTTL
			if strings.TrimSpace(args.TTL) != "" {
				d, pErr := time.ParseDuration(args.TTL)
				if pErr != nil || d <= 0 {
					return errResult(fmt.Sprintf("invalid ttl %q", args.TTL))
				}
				ttl = d
			}
			_, err = l.Claim(args.ID, args.Owner, ttl, args.Start)
		case "release":
			_, err = l.Release(args.ID, args.Owner, args.Force)
		case "log":
			err = l.Log(args.ID, args.Line)
		case "set":
			err = l.SetSection(args.ID, args.Section, args.Content)
		case "reopen":
			err = l.Reopen(args.ID)
		case "retitle":
			err = l.Retitle(args.ID, args.Title)
		default:
			return errResult(fmt.Sprintf("unknown action %q", args.Action))
		}
		if err != nil {
			return errResult(err.Error())
		}
		it, err := l.Get(args.ID)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(map[string]any{
			"id":            fmt.Sprintf("%03d", it.ID),
			"status":        it.Status,
			"title":         it.Title,
			"claimed_by":    it.ClaimedBy,
			"claimed_until": it.ClaimedUntil,
			"path":          l.Path(args.ID),
		})

	case "ledger_close":
		var args struct {
			Agent  string `json:"agent"`
			ID     int    `json:"id"`
			Reason string `json:"reason"`
			Dir    string `json:"dir"`
		}
		if err := unmarshalArgs(rawArgs, &args); err != nil {
			return errResult(err.Error())
		}
		root, err := s.resolveRoot(args.Dir)
		if err != nil {
			return errResult(err.Error())
		}
		l, err := ledger.Open(root, args.Agent)
		if err != nil {
			return errResult(err.Error())
		}
		if err := l.Close(args.ID, args.Reason); err != nil {
			return errResult(err.Error())
		}
		return jsonResult(map[string]any{"id": fmt.Sprintf("%03d", args.ID), "status": ledger.StatusClosed, "reason": args.Reason})

	case "board_status":
		var args struct {
			Coordinator string `json:"coordinator"`
			Dir         string `json:"dir"`
		}
		if err := unmarshalArgs(rawArgs, &args); err != nil {
			return errResult(err.Error())
		}
		root, err := s.resolveRoot(args.Dir)
		if err != nil {
			return errResult(err.Error())
		}
		st, err := board.Open(root)
		if err != nil {
			return errResult(err.Error())
		}
		snap, err := st.Snapshot(args.Coordinator)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(snap)

	case "toolbox_search":
		var args struct {
			Query string `json:"query"`
			Kind  string `json:"kind"`
			Tag   string `json:"tag"`
			Limit int    `json:"limit"`
			Dir   string `json:"dir"`
		}
		if err := unmarshalArgs(rawArgs, &args); err != nil {
			return errResult(err.Error())
		}
		root, err := s.resolveRoot(args.Dir)
		if err != nil {
			return errResult(err.Error())
		}
		all, _ := skills.Discover(layout.SkillRoots(root))
		limit := args.Limit
		if limit <= 0 {
			limit = 10
		}
		var pool []*skills.Skill
		for _, sk := range all {
			if args.Kind != "" && sk.Kind != args.Kind {
				continue
			}
			if args.Tag != "" && !containsString(sk.Tags, args.Tag) {
				continue
			}
			pool = append(pool, sk)
		}
		if strings.TrimSpace(args.Query) == "" {
			if len(pool) > limit {
				pool = pool[:limit]
			}
			return jsonResult(map[string]any{"skills": pool, "count": len(pool)})
		}
		hits := skills.Search(pool, args.Query, limit)
		return jsonResult(map[string]any{"hits": hits, "count": len(hits)})

	case "toolbox_show":
		var args struct {
			Name string `json:"name"`
			Body *bool  `json:"body"`
			Dir  string `json:"dir"`
		}
		if err := unmarshalArgs(rawArgs, &args); err != nil {
			return errResult(err.Error())
		}
		root, err := s.resolveRoot(args.Dir)
		if err != nil {
			return errResult(err.Error())
		}
		all, _ := skills.Discover(layout.SkillRoots(root))
		sk := skills.Find(all, args.Name)
		if sk == nil {
			return errResult(fmt.Sprintf("skill %q not found", args.Name))
		}
		includeBody := args.Body == nil || *args.Body
		res := map[string]any{"skill": sk}
		if includeBody {
			if raw, err := os.ReadFile(sk.Path); err == nil {
				res["body"] = string(raw)
			}
		}
		return jsonResult(res)

	case "state_sync":
		var args struct {
			Action  string `json:"action"`
			Message string `json:"message"`
			NoPull  bool   `json:"no_pull"`
			NoPush  bool   `json:"no_push"`
			File    string `json:"file"`
			Line    string `json:"line"`
		}
		if err := unmarshalArgs(rawArgs, &args); err != nil {
			return errResult(err.Error())
		}
		act := strings.ToLower(strings.TrimSpace(args.Action))
		if act == "" {
			act = "sync"
		}
		switch act {
		case "sync":
			res, err := globalstore.Sync(globalstore.SyncOptions{
				Message: args.Message,
				NoPull:  args.NoPull,
				NoPush:  args.NoPush,
			})
			if err != nil {
				return errResult(err.Error())
			}
			return jsonResult(res)
		case "status":
			st, err := globalstore.Status()
			if err != nil {
				return errResult(err.Error())
			}
			return jsonResult(st)
		case "notes_show":
			p, content, err := globalstore.ReadNotes(args.File)
			if err != nil {
				return errResult(err.Error())
			}
			return jsonResult(map[string]string{"path": p, "content": content})
		case "notes_append":
			p, err := globalstore.AppendNote(args.File, args.Line)
			if err != nil {
				return errResult(err.Error())
			}
			return jsonResult(map[string]string{"path": p})
		default:
			return errResult(fmt.Sprintf("unknown state_sync action %q", act))
		}

	default:
		return errResult(fmt.Sprintf("unknown tool %q", name))
	}
}

func unmarshalArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func parseStatusSet(raw string) map[string]bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return map[string]bool{ledger.StatusInProgress: true, ledger.StatusOpen: true}
	}
	if strings.EqualFold(s, "all") {
		return nil
	}
	out := map[string]bool{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out[part] = true
		}
	}
	return out
}

func containsString(list []string, target string) bool {
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}

func jsonResult(v any) toolCallResult {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return errResult(err.Error())
	}
	return toolCallResult{Content: []textContent{{Type: "text", Text: string(b)}}}
}

func errResult(msg string) toolCallResult {
	return toolCallResult{
		Content: []textContent{{Type: "text", Text: msg}},
		IsError: true,
	}
}

func objSchema(props map[string]any, required ...string) map[string]any {
	m := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		m["required"] = required
	}
	return m
}

func strProp(desc string) map[string]any  { return map[string]any{"type": "string", "description": desc} }
func intProp(desc string) map[string]any  { return map[string]any{"type": "integer", "description": desc} }
func boolProp(desc string) map[string]any { return map[string]any{"type": "boolean", "description": desc} }
