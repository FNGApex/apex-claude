package shell

import (
	"errors"
	"fmt"
	"log"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"apex/app/internal/acp"
)

// EventMCPServersChanged broadcasts the updated global MCP server list to all open windows.
const EventMCPServersChanged = "mcp:servers-changed"

const (
	mcpServersFileVersion = 1
	maxMCPServersFileSize = 256 << 10
	maxGlobalMCPServers   = 64
)

// GlobalMCPServer is one user-defined MCP server configured once in ApexCode and injected into every ACP session.
type GlobalMCPServer struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Transport string            `json:"transport"` // "stdio" | "http" | "sse"
	Enabled   bool              `json:"enabled"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	URL       string            `json:"url,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
}

type mcpServersFile struct {
	Version int               `json:"version"`
	NextID  int               `json:"nextId"`
	Servers []GlobalMCPServer `json:"servers"`
}

// MCPStore persists global MCP server definitions atomically under <stateDir>/mcp_servers.json.
type MCPStore struct {
	dir     string
	loadErr error      // immutable after construction, prevents replacing unavailable state
	writeMu sync.Mutex // serializes edits through persistence and publication
	mu      sync.Mutex // protects the committed snapshot
	nextID  int
	servers []GlobalMCPServer
}

// NewMCPStore opens an MCPStore rooted at dir ("" for memory-only) and loads mcp_servers.json if present.
func NewMCPStore(dir string) *MCPStore {
	s := &MCPStore{dir: strings.TrimSpace(dir)}
	if s.dir != "" {
		s.load()
	}
	return s
}

func (s *MCPStore) filePath() string {
	if s.dir == "" {
		return ""
	}
	return filepath.Join(s.dir, "mcp_servers.json")
}

func (s *MCPStore) load() {
	path := s.filePath()
	f, err := readPrivateJSON(path, maxMCPServersFileSize, func(v mcpServersFile) int { return v.Version })
	switch {
	case errors.Is(err, os.ErrNotExist):
		return
	case err != nil:
		s.loadErr = errors.New("Global MCP servers are disabled because ApexCode can't read their saved settings file")
		log.Print("apexcode: global MCP servers disabled because their configuration could not be read")
		return
	}
	s.nextID = f.NextID
	seenID := map[string]bool{}
	seenName := map[string]bool{}
	for _, raw := range f.Servers {
		if len(s.servers) >= maxGlobalMCPServers {
			break
		}
		clean, err := normalizeGlobalMCPServer(raw)
		if err != nil {
			continue
		}
		if clean.ID == "" {
			s.nextID++
			clean.ID = "mcp-" + strconv.Itoa(s.nextID)
		} else if n := parsePrefixedID(clean.ID, "mcp-"); n > s.nextID {
			s.nextID = n
		}
		nameKey := strings.ToLower(clean.Name)
		if seenID[clean.ID] || seenName[nameKey] {
			continue
		}
		seenID[clean.ID] = true
		seenName[nameKey] = true
		s.servers = append(s.servers, clean)
	}
	sortGlobalMCPServers(s.servers)
}

func normalizeGlobalMCPServer(in GlobalMCPServer) (GlobalMCPServer, error) {
	out := GlobalMCPServer{
		ID:        strings.TrimSpace(in.ID),
		Name:      strings.TrimSpace(in.Name),
		Transport: strings.ToLower(strings.TrimSpace(in.Transport)),
		Enabled:   in.Enabled,
	}
	if out.Name == "" {
		return GlobalMCPServer{}, errors.New("MCP server name is required")
	}
	if isReservedMCPServerName(out.Name) {
		return GlobalMCPServer{}, fmt.Errorf("MCP server name %q is reserved for a built-in ApexCode MCP server", out.Name)
	}
	if out.Transport == "" {
		if strings.TrimSpace(in.URL) != "" && strings.TrimSpace(in.Command) == "" {
			out.Transport = "http"
		} else {
			out.Transport = "stdio"
		}
	}
	switch out.Transport {
	case "stdio":
		out.Command = strings.TrimSpace(in.Command)
		if out.Command == "" {
			return GlobalMCPServer{}, errors.New("stdio MCP server requires a command")
		}
		if len(in.Args) > 0 {
			out.Args = make([]string, 0, len(in.Args))
			for _, a := range in.Args {
				if a != "" {
					out.Args = append(out.Args, a)
				}
			}
		}
		if len(in.Env) > 0 {
			env := make(map[string]string, len(in.Env))
			for k, v := range in.Env {
				k = strings.TrimSpace(k)
				if k != "" {
					env[k] = v
				}
			}
			if len(env) > 0 {
				out.Env = env
			}
		}
	case "http", "sse":
		rawURL := strings.TrimSpace(in.URL)
		if rawURL == "" {
			return GlobalMCPServer{}, fmt.Errorf("%s MCP server requires a URL", out.Transport)
		}
		parsed, err := url.Parse(rawURL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return GlobalMCPServer{}, fmt.Errorf("invalid %s MCP server URL %q (must be http:// or https://)", out.Transport, rawURL)
		}
		out.URL = rawURL
		if len(in.Headers) > 0 {
			hdrs := make(map[string]string, len(in.Headers))
			for k, v := range in.Headers {
				k = strings.TrimSpace(k)
				if k != "" {
					hdrs[k] = v
				}
			}
			if len(hdrs) > 0 {
				out.Headers = hdrs
			}
		}
	default:
		return GlobalMCPServer{}, fmt.Errorf("unsupported MCP transport %q (must be stdio, http, or sse)", out.Transport)
	}
	return out, nil
}

func isReservedMCPServerName(name string) bool {
	return strings.EqualFold(name, "apexcode") ||
		strings.EqualFold(name, "apexcode-vault") ||
		strings.EqualFold(name, "apexcode-browser")
}

func cloneGlobalMCPServer(s GlobalMCPServer) GlobalMCPServer {
	cp := s
	if len(s.Args) > 0 {
		cp.Args = append([]string(nil), s.Args...)
	}
	if len(s.Env) > 0 {
		cp.Env = maps.Clone(s.Env)
	}
	if len(s.Headers) > 0 {
		cp.Headers = maps.Clone(s.Headers)
	}
	return cp
}

// List returns a copy of all configured global MCP servers sorted by name.
func (s *MCPStore) List() []GlobalMCPServer {
	if s == nil {
		return []GlobalMCPServer{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cloneServersLocked()
}

func (s *MCPStore) cloneServersLocked() []GlobalMCPServer {
	out := make([]GlobalMCPServer, len(s.servers))
	for i, srv := range s.servers {
		out[i] = cloneGlobalMCPServer(srv)
	}
	return out
}

func sortGlobalMCPServers(out []GlobalMCPServer) {
	sort.Slice(out, func(i, j int) bool {
		li, lj := strings.ToLower(out[i].Name), strings.ToLower(out[j].Name)
		if li != lj {
			return li < lj
		}
		return out[i].ID < out[j].ID
	})
}

// Keep List and ForSession on the committed snapshot during protected write retries.
func (s *MCPStore) update(edit func(*mcpServersFile) error) ([]GlobalMCPServer, error) {
	if s == nil {
		return []GlobalMCPServer{}, nil
	}
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.Lock()
	next := mcpServersFile{NextID: s.nextID, Servers: s.cloneServersLocked()}
	s.mu.Unlock()
	if err := edit(&next); err != nil {
		return nil, err
	}
	sortGlobalMCPServers(next.Servers)
	if err := s.persist(next.NextID, next.Servers); err != nil {
		return nil, err
	}

	s.mu.Lock()
	s.nextID, s.servers = next.NextID, next.Servers
	s.mu.Unlock()
	return s.List(), nil
}

// Save creates or updates a global MCP server and persists the updated list to disk.
func (s *MCPStore) Save(in GlobalMCPServer) ([]GlobalMCPServer, error) {
	return s.update(func(next *mcpServersFile) error {
		clean, err := normalizeGlobalMCPServer(in)
		if err != nil {
			return err
		}
		idx := -1
		for i, existing := range next.Servers {
			if clean.ID != "" && existing.ID == clean.ID {
				idx = i
				continue
			}
			if strings.EqualFold(existing.Name, clean.Name) {
				return fmt.Errorf("MCP server named %q already exists", clean.Name)
			}
		}
		if idx >= 0 {
			next.Servers[idx] = clean
			return nil
		}
		if len(next.Servers) >= maxGlobalMCPServers {
			return fmt.Errorf("too many global MCP servers (limit %d)", maxGlobalMCPServers)
		}
		if clean.ID == "" {
			next.NextID++
			clean.ID = "mcp-" + strconv.Itoa(next.NextID)
		}
		next.Servers = append(next.Servers, clean)
		return nil
	})
}

// SetEnabled toggles a global MCP server's enabled state.
func (s *MCPStore) SetEnabled(id string, enabled bool) ([]GlobalMCPServer, error) {
	id = strings.TrimSpace(id)
	return s.update(func(next *mcpServersFile) error {
		for i := range next.Servers {
			if next.Servers[i].ID == id {
				next.Servers[i].Enabled = enabled
				return nil
			}
		}
		return fmt.Errorf("unknown MCP server %q", id)
	})
}

// Delete removes a global MCP server by id.
func (s *MCPStore) Delete(id string) ([]GlobalMCPServer, error) {
	id = strings.TrimSpace(id)
	return s.update(func(next *mcpServersFile) error {
		for i := range next.Servers {
			if next.Servers[i].ID == id {
				next.Servers = slices.Delete(next.Servers, i, i+1)
				return nil
			}
		}
		return fmt.Errorf("unknown MCP server %q", id)
	})
}

// ForSession converts all enabled global MCP servers compatible with the agent's advertised capabilities
// into ACP v1 McpServer descriptors.
func (s *MCPStore) ForSession(supportsHTTP, supportsSSE bool) []acp.McpServer {
	if s == nil {
		return nil
	}
	servers := s.List()
	if len(servers) == 0 {
		return nil
	}
	out := make([]acp.McpServer, 0, len(servers))
	for _, srv := range servers {
		if !srv.Enabled || isReservedMCPServerName(srv.Name) {
			continue
		}
		switch srv.Transport {
		case "stdio":
			envKeys := make([]string, 0, len(srv.Env))
			for k := range srv.Env {
				envKeys = append(envKeys, k)
			}
			sort.Strings(envKeys)
			envVars := make([]acp.EnvVariable, 0, len(envKeys))
			for _, k := range envKeys {
				envVars = append(envVars, acp.EnvVariable{Name: k, Value: srv.Env[k]})
			}
			out = append(out, acp.McpServer{
				Name:    srv.Name,
				Command: srv.Command,
				Args:    append([]string(nil), srv.Args...),
				Env:     envVars,
			})
		case "http":
			if !supportsHTTP {
				continue
			}
			out = append(out, acp.McpServer{
				Type:    "http",
				Name:    srv.Name,
				URL:     srv.URL,
				Headers: sortedHTTPHeaders(srv.Headers),
			})
		case "sse":
			if !supportsSSE {
				continue
			}
			out = append(out, acp.McpServer{
				Type:    "sse",
				Name:    srv.Name,
				URL:     srv.URL,
				Headers: sortedHTTPHeaders(srv.Headers),
			})
		}
	}
	return out
}

func sortedHTTPHeaders(m map[string]string) []acp.HTTPHeader {
	if len(m) == 0 {
		return []acp.HTTPHeader{}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]acp.HTTPHeader, 0, len(keys))
	for _, k := range keys {
		out = append(out, acp.HTTPHeader{Name: k, Value: m[k]})
	}
	return out
}

func (s *MCPStore) persist(nextID int, servers []GlobalMCPServer) error {
	path := s.filePath()
	if path == "" {
		return nil
	}
	return writePrivateJSON(path, mcpServersFile{
		Version: mcpServersFileVersion,
		NextID:  nextID,
		Servers: servers,
	})
}
