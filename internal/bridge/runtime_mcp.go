package bridge

import (
	"encoding/json"
	"net/url"
	"strings"
	"sync"
	"time"
)

// RuntimeToolsAccess is Paperclip's run-scoped runtime connection tool
// descriptor (delivered as paperclipRuntimeTools in adapter invocations).
type RuntimeToolsAccess struct {
	Version     int              `json:"version,omitempty"`
	Guidance    string           `json:"guidance,omitempty"`
	MCPEndpoint string           `json:"mcpEndpoint,omitempty"`
	Rest        RuntimeToolsREST `json:"rest,omitempty"`
	BearerToken string           `json:"bearerToken,omitempty"`
	ExpiresAt   string           `json:"expiresAt,omitempty"`
	Tools       []string         `json:"tools,omitempty"`
}

// RuntimeToolsREST holds Paperclip's REST fallbacks for the runtime tools.
type RuntimeToolsREST struct {
	ConnectionsSearch string `json:"connectionsSearch,omitempty"`
	ConnectionRequest string `json:"connectionRequest,omitempty"`
}

// RuntimeMCPServer is one run-scoped MCP server handed to the external
// Paperclip adapter (for example the assigned app gateway exposing Supabase
// tools). Token is an ephemeral bearer token valid only for the run.
type RuntimeMCPServer struct {
	Name         string `json:"name"`
	URL          string `json:"url"`
	Token        string `json:"token"`
	ConnectionID string `json:"connectionId,omitempty"`
}

// RuntimeMCPInfo is the active, run-scoped Paperclip runtime MCP access that
// the bridge proxies to PicoClaw. It lives only while the wake is running.
type RuntimeMCPInfo struct {
	RunID   string
	Tools   *RuntimeToolsAccess
	Servers []RuntimeMCPServer
	Started time.Time

	cacheMu   sync.Mutex
	toolCache map[string][]mcpUpstreamTool
}

func (r *RuntimeMCPInfo) hasServers() bool {
	return r != nil && len(r.Servers) > 0
}

func (r *RuntimeMCPInfo) hasRuntimeTools() bool {
	return r != nil && r.Tools != nil && strings.TrimSpace(r.Tools.MCPEndpoint) != "" && strings.TrimSpace(r.Tools.BearerToken) != ""
}

// runtimeMCPRegistry tracks the run-scoped runtime MCP contexts that are
// currently executing. PicoClaw's MCP configuration is static, so its proxy
// requests are resolved against the most recently registered active run (or
// an explicit run_id when a caller provides one).
type runtimeMCPRegistry struct {
	mu      sync.RWMutex
	entries map[string]*runtimeMCPEntry
	nextSeq uint64
}

type runtimeMCPEntry struct {
	info *RuntimeMCPInfo
	seq  uint64
}

func newRuntimeMCPRegistry() *runtimeMCPRegistry {
	return &runtimeMCPRegistry{entries: make(map[string]*runtimeMCPEntry)}
}

// Register adds a run context and returns a function that removes exactly that
// registration (safe even if another run reused the same id later).
func (r *runtimeMCPRegistry) Register(info *RuntimeMCPInfo) func() {
	if r == nil || info == nil || info.RunID == "" {
		return func() {}
	}
	r.mu.Lock()
	r.nextSeq++
	seq := r.nextSeq
	r.entries[info.RunID] = &runtimeMCPEntry{info: info, seq: seq}
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		if current, ok := r.entries[info.RunID]; ok && current.seq == seq {
			delete(r.entries, info.RunID)
		}
		r.mu.Unlock()
	}
}

// Resolve returns the named run when runID is non-empty, otherwise the most
// recently registered active run.
func (r *runtimeMCPRegistry) Resolve(runID string) (*RuntimeMCPInfo, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if runID = strings.TrimSpace(runID); runID != "" {
		entry, ok := r.entries[runID]
		if !ok {
			return nil, false
		}
		return entry.info, true
	}
	var best *runtimeMCPEntry
	for _, entry := range r.entries {
		if entry == nil || entry.info == nil {
			continue
		}
		if best == nil || entry.seq > best.seq {
			best = entry
		}
	}
	if best == nil {
		return nil, false
	}
	return best.info, true
}

func (r *runtimeMCPRegistry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.entries)
}

// parseRuntimeAccess extracts Paperclip's run-scoped runtime MCP descriptors
// from the wake body. Invalid optional blocks are ignored so a Paperclip
// format change cannot break ordinary heartbeats.
func parseRuntimeAccess(raw map[string]any) (*RuntimeToolsAccess, []RuntimeMCPServer) {
	var tools *RuntimeToolsAccess
	if value, ok := raw["paperclipRuntimeTools"]; ok && value != nil {
		if data, err := json.Marshal(value); err == nil {
			var parsed RuntimeToolsAccess
			if json.Unmarshal(data, &parsed) == nil && parsed.MCPEndpoint != "" && parsed.BearerToken != "" {
				parsed.MCPEndpoint = strings.TrimSpace(parsed.MCPEndpoint)
				parsed.BearerToken = strings.TrimSpace(parsed.BearerToken)
				if validHTTPURL(parsed.MCPEndpoint) {
					tools = &parsed
				}
			}
		}
	} else if ctx, ok := raw["context"].(map[string]any); ok {
		if value, ok := ctx["paperclipRuntimeTools"]; ok && value != nil {
			if data, err := json.Marshal(value); err == nil {
				var parsed RuntimeToolsAccess
				if json.Unmarshal(data, &parsed) == nil && parsed.MCPEndpoint != "" && parsed.BearerToken != "" {
					parsed.MCPEndpoint = strings.TrimSpace(parsed.MCPEndpoint)
					parsed.BearerToken = strings.TrimSpace(parsed.BearerToken)
					if validHTTPURL(parsed.MCPEndpoint) {
						tools = &parsed
					}
				}
			}
		}
	}

	var servers []RuntimeMCPServer
	for _, key := range []string{"paperclipRuntimeMcpServers", "paperclipRuntimeMcp"} {
		value, ok := raw[key]
		if !ok || value == nil {
			continue
		}
		data, err := json.Marshal(value)
		if err != nil {
			continue
		}
		var parsed []RuntimeMCPServer
		if json.Unmarshal(data, &parsed) != nil {
			continue
		}
		seen := make(map[string]struct{}, len(parsed))
		for _, server := range parsed {
			server.Name = strings.TrimSpace(server.Name)
			server.URL = strings.TrimSpace(server.URL)
			server.Token = strings.TrimSpace(server.Token)
			server.ConnectionID = strings.TrimSpace(server.ConnectionID)
			if server.Name == "" || server.URL == "" || server.Token == "" || !validHTTPURL(server.URL) {
				continue
			}
			if _, dup := seen[server.Name]; dup {
				continue
			}
			seen[server.Name] = struct{}{}
			servers = append(servers, server)
		}
		if len(servers) > 0 {
			break
		}
	}
	return tools, servers
}

// rewriteRuntimeMCPForBridge rewrites loopback Paperclip URLs (Paperclip builds
// runtime MCP URLs from PAPERCLIP_PUBLIC_URL, which is often
// http://localhost:3100) to the Paperclip API base the bridge can actually reach
// (for example http://192.168.1.50:3100 from inside its container). Only URLs
// targeting the same port as the Paperclip API base are rewritten so unrelated
// local endpoints keep working.
func rewriteRuntimeMCPForBridge(info *RuntimeMCPInfo, apiBase string) {
	if info == nil {
		return
	}
	rewrite := func(raw string) string {
		return rewriteLoopbackPaperclipURL(raw, apiBase)
	}
	if info.Tools != nil {
		info.Tools.MCPEndpoint = rewrite(info.Tools.MCPEndpoint)
		info.Tools.Rest.ConnectionsSearch = rewrite(info.Tools.Rest.ConnectionsSearch)
		info.Tools.Rest.ConnectionRequest = rewrite(info.Tools.Rest.ConnectionRequest)
	}
	for i := range info.Servers {
		info.Servers[i].URL = rewrite(info.Servers[i].URL)
	}
}

func rewriteLoopbackPaperclipURL(raw, apiBase string) string {
	raw = strings.TrimSpace(raw)
	apiBase = strings.TrimSpace(apiBase)
	if raw == "" || apiBase == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	base, err := url.Parse(apiBase)
	if err != nil || base.Host == "" {
		return raw
	}
	if !isLoopbackHost(u.Hostname()) || isLoopbackHost(base.Hostname()) {
		return raw
	}
	if effectiveURLPort(u) != effectiveURLPort(base) {
		return raw
	}
	u.Scheme = base.Scheme
	u.Host = base.Host
	return u.String()
}

func isLoopbackHost(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "localhost", "127.0.0.1", "::1", "0.0.0.0":
		return true
	default:
		return false
	}
}

func effectiveURLPort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func validHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return u.Host != ""
}
