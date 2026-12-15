package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/afjcjsbx/paperclip-picoclaw-bridge/internal/a2a"
)

type fakeMCPUpstream struct {
	t      *testing.T
	token  string
	server *httptest.Server

	mu     sync.Mutex
	tools  []mcpUpstreamTool
	calls  []fakeMCPCall
	fail   bool
	handle func(method string, params map[string]any) (any, *upstreamRPCError)
}

type fakeMCPCall struct {
	Method string
	Name   string
	Args   string
	Auth   string
}

func newFakeMCPUpstream(t *testing.T, token string, tools []mcpUpstreamTool) *fakeMCPUpstream {
	t.Helper()
	f := &fakeMCPUpstream{t: t, token: token, tools: tools}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeMCPUpstream) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		http.Error(w, `{"error":"bad token"}`, http.StatusUnauthorized)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var req struct {
		ID     any            `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.calls = append(f.calls, fakeMCPCall{
		Method: req.Method,
		Name:   stringArgument(req.Params, "name"),
		Args:   rawArgument(req.Params, "arguments"),
		Auth:   r.Header.Get("Authorization"),
	})
	fail := f.fail
	handler := f.handle
	tools := append([]mcpUpstreamTool(nil), f.tools...)
	f.mu.Unlock()

	writeErr := func(code int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"error":   map[string]any{"code": code, "message": msg},
		})
	}
	if fail {
		writeErr(-32603, "upstream boom")
		return
	}
	if handler != nil {
		result, rpcErr := handler(req.Method, req.Params)
		if rpcErr != nil {
			writeErr(rpcErr.Code, rpcErr.Message)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		return
	}
	switch req.Method {
	case "tools/list":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": tools}})
	case "tools/call":
		name := stringArgument(req.Params, "name")
		args := rawArgument(req.Params, "arguments")
		found := false
		for _, tool := range tools {
			if tool.Name == name {
				found = true
				break
			}
		}
		if !found {
			writeErr(-32602, "unknown upstream tool "+name)
			return
		}
		result := map[string]any{
			"content":           []map[string]any{{"type": "text", "text": "upstream:" + f.token + ":" + name + ":" + args}},
			"structuredContent": map[string]any{"name": name, "args": args},
			"isError":           false,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	default:
		writeErr(-32601, "method not found")
	}
}

func stringArgument(params map[string]any, key string) string {
	if params == nil {
		return ""
	}
	s, _ := params[key].(string)
	return s
}

func rawArgument(params map[string]any, key string) string {
	if params == nil {
		return ""
	}
	v, ok := params[key]
	if !ok {
		return ""
	}
	data, _ := json.Marshal(v)
	return string(data)
}

type testRPCEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *mcpRPCError    `json:"error"`
}

type testMCPToolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

// testMCPRequest posts a JSON-RPC request to the bridge MCP endpoint.
func testMCPRequest(t *testing.T, handler http.Handler, token, method string, params any) (*httptest.ResponseRecorder, testRPCEnvelope) {
	t.Helper()
	payload := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
	if params != nil {
		payload["params"] = params
	}
	data, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/mcp/paperclip", bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	var env testRPCEnvelope
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode MCP response %s: %v", rec.Body.String(), err)
		}
	}
	return rec, env
}

func testToolCall(t *testing.T, handler http.Handler, token, name string, args any) testMCPToolResult {
	t.Helper()
	rec, env := testMCPRequest(t, handler, token, "tools/call", map[string]any{"name": name, "arguments": args})
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/call %s HTTP %d: %s", name, rec.Code, rec.Body.String())
	}
	if env.Error != nil {
		t.Fatalf("tools/call %s RPC error: %+v", name, env.Error)
	}
	var result testMCPToolResult
	if err := json.Unmarshal(env.Result, &result); err != nil {
		t.Fatalf("decode tool result %s: %v (%s)", name, err, string(env.Result))
	}
	return result
}

func toolResultText(r testMCPToolResult) string {
	var parts []string
	for _, c := range r.Content {
		parts = append(parts, c.Text)
	}
	return strings.Join(parts, "\n")
}

func TestMCPStableHandshakeAndAuth(t *testing.T) {
	runner := &fakeRunner{}
	s := newTestServer(t, testConfig(), runner)
	s.cfg.MCPToken = "mcp-secret"
	handler := s.Handler()

	// Unauthenticated requests are rejected.
	req := httptest.NewRequest(http.MethodPost, "/mcp/paperclip", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated MCP status = %d, want 401", rec.Code)
	}

	// GET is rejected with 405 (no standalone SSE stream).
	req = httptest.NewRequest(http.MethodGet, "/mcp/paperclip", nil)
	req.Header.Set("Authorization", "Bearer mcp-secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
		t.Fatalf("GET MCP = %d Allow=%q, want 405 POST", rec.Code, rec.Header().Get("Allow"))
	}

	// SEP-2575 clients probe server/discover first and must fall back cleanly.
	rec, env := testMCPRequest(t, handler, "mcp-secret", "server/discover", map[string]any{})
	if rec.Code != http.StatusOK || env.Error == nil || env.Error.Code != -32601 {
		t.Fatalf("server/discover = HTTP %d env=%+v, want JSON-RPC -32601", rec.Code, env)
	}

	// Legacy initialize echoes a supported protocol version.
	rec, env = testMCPRequest(t, handler, "mcp-secret", "initialize", map[string]any{
		"protocolVersion": "2025-11-25",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test", "version": "1"},
	})
	if rec.Code != http.StatusOK || env.Error != nil {
		t.Fatalf("initialize failed: HTTP %d body=%s", rec.Code, rec.Body.String())
	}
	var initResult struct {
		ProtocolVersion string         `json:"protocolVersion"`
		Capabilities    map[string]any `json:"capabilities"`
		ServerInfo      map[string]any `json:"serverInfo"`
	}
	if err := json.Unmarshal(env.Result, &initResult); err != nil {
		t.Fatalf("decode initialize: %v", err)
	}
	if initResult.ProtocolVersion != "2025-11-25" || initResult.ServerInfo["name"] != "paperclip-picoclaw-bridge" {
		t.Fatalf("unexpected initialize result: %+v", initResult)
	}
	if _, ok := initResult.Capabilities["tools"]; !ok {
		t.Fatalf("tools capability missing: %+v", initResult.Capabilities)
	}

	// notifications/initialized is accepted with 202 and no body.
	req = httptest.NewRequest(http.MethodPost, "/mcp/paperclip", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	req.Header.Set("Authorization", "Bearer mcp-secret")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
		t.Fatalf("notifications/initialized = HTTP %d body=%q, want 202 empty", rec.Code, rec.Body.String())
	}

	// Stable tool list works with no active wake.
	rec, env = testMCPRequest(t, handler, "mcp-secret", "tools/list", map[string]any{})
	if rec.Code != http.StatusOK || env.Error != nil {
		t.Fatalf("tools/list failed: HTTP %d body=%s", rec.Code, rec.Body.String())
	}
	var listResult struct {
		Tools []mcpToolDefinition `json:"tools"`
	}
	if err := json.Unmarshal(env.Result, &listResult); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	var names []string
	for _, tool := range listResult.Tools {
		names = append(names, tool.Name)
		if len(tool.InputSchema) == 0 || !json.Valid(tool.InputSchema) {
			t.Errorf("tool %s has invalid inputSchema", tool.Name)
		}
	}
	want := []string{"connections_search", "connection_request", "list_assigned_tools", "call_assigned_tool"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("stable tools = %v, want %v", names, want)
	}

	// MCPToken absent falls back to BRIDGE_AUTH_TOKEN.
	s2 := newTestServer(t, testConfig(), &fakeRunner{})
	s2.cfg.MCPToken = ""
	rec, env = testMCPRequest(t, s2.Handler(), "bridge-secret", "tools/list", map[string]any{})
	if rec.Code != http.StatusOK || env.Error != nil {
		t.Fatalf("fallback auth tools/list failed: HTTP %d body=%s", rec.Code, rec.Body.String())
	}

	// No active run: proxy tools return an explanatory tool error, not a
	// protocol failure.
	res := testToolCall(t, handler, "mcp-secret", "list_assigned_tools", map[string]any{})
	if !res.IsError || !strings.Contains(toolResultText(res), "No active Paperclip run") {
		t.Fatalf("list_assigned_tools without run = %+v text=%q", res, toolResultText(res))
	}
	res = testToolCall(t, handler, "mcp-secret", "call_assigned_tool", map[string]any{"name": "x"})
	if !res.IsError || !strings.Contains(toolResultText(res), "No active Paperclip run") {
		t.Fatalf("call_assigned_tool without run = %+v", res)
	}

	// Unknown tool is a protocol error.
	_, env = testMCPRequest(t, handler, "mcp-secret", "tools/call", map[string]any{"name": "nope", "arguments": map[string]any{}})
	if env.Error == nil || env.Error.Code != -32602 {
		t.Fatalf("unknown tool error = %+v, want -32602", env.Error)
	}
}

func TestWakeRegistersRuntimeMCPAndProxiesTools(t *testing.T) {
	runtimeTools := newFakeMCPUpstream(t, "runtime-token", []mcpUpstreamTool{
		{Name: "connections_search", Description: "search"},
		{Name: "connection_request", Description: "request"},
	})
	runtimeTools.handle = func(method string, params map[string]any) (any, *upstreamRPCError) {
		switch method {
		case "tools/list":
			return map[string]any{"tools": runtimeTools.tools}, nil
		case "tools/call":
			name := stringArgument(params, "name")
			args := rawArgument(params, "arguments")
			if name == "connections_search" {
				return map[string]any{
					"content":           []map[string]any{{"type": "text", "text": "search-result:" + args}},
					"structuredContent": map[string]any{"service": "supabase", "args": args},
				}, nil
			}
			return nil, &upstreamRPCError{Code: -32602, Message: "unknown runtime tool " + name}
		default:
			return nil, &upstreamRPCError{Code: -32601, Message: "method not found"}
		}
	}

	assigned := newFakeMCPUpstream(t, "assigned-token", []mcpUpstreamTool{
		{
			Name:        "mcp.supabase-abc123:list_organizations",
			Description: "Lists organizations for Supabase",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"project_id":{"type":"string"}}}`),
		},
		{
			Name:        "mcp.supabase-abc123:list_projects",
			Description: "Lists Supabase projects",
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		},
	})

	var sawPrompt string
	var sawRuntimeDuringRun bool
	runner := &fakeRunner{}
	runner.runFn = func(ctx context.Context, req a2a.RunRequest) (a2a.RunResult, error) {
		sawPrompt = req.Text
		// The runtime must be registered while the A2A turn is running.
		h := currentHandler
		sawRuntimeDuringRun = true

		listRes := testToolCall(t, h, "mcp-secret", "list_assigned_tools", map[string]any{})
		if listRes.IsError {
			t.Fatalf("list_assigned_tools failed: %+v", listRes)
		}
		var listing assignedToolsResult
		if err := json.Unmarshal(listRes.StructuredContent, &listing); err != nil {
			t.Fatalf("decode assignment listing: %v (%s)", err, string(listRes.StructuredContent))
		}
		if listing.RunID != "run-mcp-1" || listing.Total != 2 || len(listing.Tools) != 2 {
			t.Fatalf("unexpected listing: %+v", listing)
		}
		if listing.Tools[0].Name != "mcp.supabase-abc123:list_organizations" || listing.Tools[0].Server != "paperclip-assigned" {
			t.Fatalf("unexpected first tool: %+v", listing.Tools[0])
		}
		if len(listing.Servers) != 1 || listing.Servers[0].Name != "paperclip-assigned" || listing.Servers[0].ToolCount != 2 {
			t.Fatalf("unexpected servers status: %+v", listing.Servers)
		}

		filtered := testToolCall(t, h, "mcp-secret", "list_assigned_tools", map[string]any{"query": "PROJECTS"})
		var filteredListing assignedToolsResult
		if err := json.Unmarshal(filtered.StructuredContent, &filteredListing); err != nil {
			t.Fatalf("decode filtered listing: %v", err)
		}
		if filteredListing.Total != 1 || filteredListing.Tools[0].Name != "mcp.supabase-abc123:list_projects" {
			t.Fatalf("unexpected filtered listing: %+v", filteredListing)
		}

		page := testToolCall(t, h, "mcp-secret", "list_assigned_tools", map[string]any{"limit": 1, "offset": 1})
		var pageListing assignedToolsResult
		if err := json.Unmarshal(page.StructuredContent, &pageListing); err != nil {
			t.Fatalf("decode paged listing: %v", err)
		}
		if len(pageListing.Tools) != 1 || pageListing.Tools[0].Name != "mcp.supabase-abc123:list_projects" || pageListing.HasMore || pageListing.Total != 2 {
			t.Fatalf("unexpected paged listing: %+v", pageListing)
		}

		callRes := testToolCall(t, h, "mcp-secret", "call_assigned_tool", map[string]any{
			"name":      "mcp.supabase-abc123:list_organizations",
			"arguments": map[string]any{"project_id": "proj-1"},
		})
		if callRes.IsError || !strings.Contains(toolResultText(callRes), "upstream:assigned-token:mcp.supabase-abc123:list_organizations:") {
			t.Fatalf("unexpected call_assigned_tool result: %+v text=%q", callRes, toolResultText(callRes))
		}
		if !strings.Contains(toolResultText(callRes), `"project_id":"proj-1"`) {
			t.Fatalf("call_assigned_tool did not pass arguments: %q", toolResultText(callRes))
		}

		searchRes := testToolCall(t, h, "mcp-secret", "connections_search", map[string]any{"query": "supabase"})
		if searchRes.IsError || !strings.Contains(toolResultText(searchRes), "search-result:") {
			t.Fatalf("unexpected connections_search result: %+v", searchRes)
		}
		if !strings.Contains(toolResultText(searchRes), `"query":"supabase"`) {
			t.Fatalf("connections_search did not pass arguments: %q", toolResultText(searchRes))
		}

		unknown := testToolCall(t, h, "mcp-secret", "call_assigned_tool", map[string]any{"name": "does_not_exist"})
		if !unknown.IsError || !strings.Contains(toolResultText(unknown), "was not found") {
			t.Fatalf("unknown assigned tool result = %+v", unknown)
		}

		return a2a.RunResult{TaskID: "task-mcp", State: a2a.StateCompleted, Text: "done"}, nil
	}

	cfg := testConfig()
	cfg.MCPToken = "mcp-secret"
	s := newTestServer(t, cfg, runner)
	currentHandler = s.Handler()
	defer func() { currentHandler = nil }()

	body := map[string]any{
		"agentId": "agent-1",
		"runId":   "run-mcp-1",
		"context": map[string]any{
			"issueId": "issue-mcp-1",
			"paperclipWake": map[string]any{
				"issue": map[string]any{"id": "issue-mcp-1", "title": "Use Supabase tools"},
			},
			"paperclipRuntimeTools": map[string]any{
				"mcpEndpoint": runtimeTools.server.URL + "/mcp/runtime-tools",
				"bearerToken": "runtime-token",
				"tools":       []string{"connections_search", "connection_request"},
			},
			"paperclipRuntimeMcpServers": []any{
				map[string]any{"name": "paperclip-assigned", "url": assigned.server.URL, "token": "assigned-token", "connectionId": "assignment:test"},
			},
			"paperclipManagedMcp": map[string]any{"secret": "managed-secret"},
		},
		"paperclipRuntimeTools": map[string]any{
			"version":     1,
			"guidance":    "Connection tools",
			"mcpEndpoint": runtimeTools.server.URL + "/mcp/runtime-tools",
			"bearerToken": "runtime-token",
			"tools":       []string{"connections_search", "connection_request"},
		},
		"paperclipRuntimeMcpServers": []any{
			map[string]any{"name": "paperclip-assigned", "url": assigned.server.URL, "token": "assigned-token", "connectionId": "assignment:test"},
		},
	}
	data, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/wake", bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer bridge-secret")
	req.Header.Set("X-Paperclip-Api-Key", "pc-key")
	req.Header.Set("X-Paperclip-Run-Id", "run-mcp-1")
	rec := httptest.NewRecorder()
	currentHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("wake HTTP %d: %s", rec.Code, rec.Body.String())
	}
	if !sawRuntimeDuringRun {
		t.Fatal("runner did not execute")
	}

	// Prompt gets the runtime MCP usage note but never the tokens/endpoints.
	for _, want := range []string{"Paperclip runtime MCP tools", "list_assigned_tools", "call_assigned_tool", "connections_search"} {
		if !strings.Contains(sawPrompt, want) {
			t.Errorf("prompt missing runtime MCP note %q", want)
		}
	}
	for _, secret := range []string{"runtime-token", "assigned-token", "managed-secret", "mcp/runtime-tools", "paperclipRuntimeTools", "paperclipRuntimeMcpServers"} {
		if strings.Contains(sawPrompt, secret) {
			t.Errorf("prompt leaked runtime credential/field %q", secret)
		}
	}

	// Upstream assertions: correct tokens and arguments forwarded.
	runtimeTools.mu.Lock()
	rtCalls := append([]fakeMCPCall(nil), runtimeTools.calls...)
	runtimeTools.mu.Unlock()
	foundSearch := false
	for _, call := range rtCalls {
		if call.Method == "tools/call" && call.Name == "connections_search" {
			foundSearch = true
			if call.Auth != "Bearer runtime-token" {
				t.Errorf("runtime upstream auth = %q", call.Auth)
			}
			if !strings.Contains(call.Args, `"query":"supabase"`) {
				t.Errorf("runtime upstream args = %q", call.Args)
			}
		}
	}
	if !foundSearch {
		t.Fatalf("runtime upstream did not receive connections_search call: %+v", rtCalls)
	}

	assigned.mu.Lock()
	assignedCalls := append([]fakeMCPCall(nil), assigned.calls...)
	assigned.mu.Unlock()
	foundListCall := false
	foundOrgCall := false
	for _, call := range assignedCalls {
		if call.Auth != "Bearer assigned-token" {
			t.Errorf("assigned upstream auth = %q", call.Auth)
		}
		if call.Method == "tools/list" {
			foundListCall = true
		}
		if call.Method == "tools/call" && call.Name == "mcp.supabase-abc123:list_organizations" {
			foundOrgCall = true
			if !strings.Contains(call.Args, `"project_id":"proj-1"`) {
				t.Errorf("assigned upstream args = %q", call.Args)
			}
		}
	}
	if !foundListCall || !foundOrgCall {
		t.Fatalf("assigned upstream calls missing list/call: %+v", assignedCalls)
	}

	// After the wake finishes the runtime is unregistered.
	after := testToolCall(t, currentHandler, "mcp-secret", "list_assigned_tools", map[string]any{})
	if !after.IsError || !strings.Contains(toolResultText(after), "No active Paperclip run") {
		t.Fatalf("runtime still active after wake: %+v", after)
	}
}

// currentHandler lets the fake runner issue MCP requests against the same test
// server while /wake is executing. Tests run sequentially.
var currentHandler http.Handler

func TestMCPAssignedToolDisambiguationAndErrors(t *testing.T) {
	serverA := newFakeMCPUpstream(t, "token-a", []mcpUpstreamTool{
		{Name: "shared_tool", Description: "shared A", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "only_a", Description: "only on A", InputSchema: json.RawMessage(`{"type":"object"}`)},
	})
	serverB := newFakeMCPUpstream(t, "token-b", []mcpUpstreamTool{
		{Name: "shared_tool", Description: "shared B", InputSchema: json.RawMessage(`{"type":"object"}`)},
	})
	broken := newFakeMCPUpstream(t, "token-broken", nil)
	broken.fail = true

	runner := &fakeRunner{}
	runner.runFn = func(ctx context.Context, req a2a.RunRequest) (a2a.RunResult, error) {
		h := currentHandler
		list := testToolCall(t, h, "mcp-secret", "list_assigned_tools", map[string]any{})
		var listing assignedToolsResult
		if err := json.Unmarshal(list.StructuredContent, &listing); err != nil {
			t.Fatalf("decode listing: %v", err)
		}
		if listing.Total != 3 {
			t.Fatalf("listing total = %d, want 3 (one broken server should not block the others): %+v", listing.Total, listing)
		}
		if len(listing.Servers) != 3 {
			t.Fatalf("server statuses = %+v, want 3", listing.Servers)
		}
		for _, st := range listing.Servers {
			if st.Name == "broken" && st.Error == "" {
				t.Fatalf("broken server status missing error: %+v", st)
			}
		}

		ambiguous := testToolCall(t, h, "mcp-secret", "call_assigned_tool", map[string]any{"name": "shared_tool"})
		if !ambiguous.IsError || !strings.Contains(toolResultText(ambiguous), "multiple Paperclip runtime MCP servers") {
			t.Fatalf("ambiguous call = %+v text=%q", ambiguous, toolResultText(ambiguous))
		}
		chosen := testToolCall(t, h, "mcp-secret", "call_assigned_tool", map[string]any{
			"name":      "shared_tool",
			"server":    "server-b",
			"arguments": map[string]any{"x": 1},
		})
		if chosen.IsError || !strings.Contains(toolResultText(chosen), "upstream:token-b:shared_tool:") {
			t.Fatalf("server-scoped call = %+v text=%q", chosen, toolResultText(chosen))
		}
		unknownServer := testToolCall(t, h, "mcp-secret", "call_assigned_tool", map[string]any{"name": "only_a", "server": "nope"})
		if !unknownServer.IsError || !strings.Contains(toolResultText(unknownServer), "is not assigned to this run") {
			t.Fatalf("unknown server call = %+v", unknownServer)
		}

		// No runtimeTools descriptor in this wake: direct runtime tools explain
		// the missing descriptor as a tool error.
		rtErr := testToolCall(t, h, "mcp-secret", "connections_search", map[string]any{"query": "x"})
		if !rtErr.IsError || !strings.Contains(toolResultText(rtErr), "did not provide runtime connection tools") {
			t.Fatalf("direct runtime tool without runtimeTools = %+v", rtErr)
		}
		return a2a.RunResult{TaskID: "t2", State: a2a.StateCompleted, Text: "ok"}, nil
	}

	cfg := testConfig()
	cfg.MCPToken = "mcp-secret"
	s := newTestServer(t, cfg, runner)
	currentHandler = s.Handler()
	defer func() { currentHandler = nil }()

	body := map[string]any{
		"agentId": "agent-1",
		"runId":   "run-mcp-2",
		"context": map[string]any{"issueId": "issue-mcp-2"},
		"paperclipRuntimeMcpServers": []any{
			map[string]any{"name": "server-a", "url": serverA.server.URL, "token": "token-a"},
			map[string]any{"name": "server-b", "url": serverB.server.URL, "token": "token-b"},
			map[string]any{"name": "broken", "url": broken.server.URL, "token": "token-broken"},
		},
	}
	data, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/wake", bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer bridge-secret")
	req.Header.Set("X-Paperclip-Api-Key", "pc-key")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("wake HTTP %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMCPRegistryLatestRunAndScopedRemoval(t *testing.T) {
	r := newRuntimeMCPRegistry()
	run1 := &RuntimeMCPInfo{RunID: "run-1", Tools: &RuntimeToolsAccess{MCPEndpoint: "http://example.test/mcp", BearerToken: "t1"}}
	run2 := &RuntimeMCPInfo{RunID: "run-2", Servers: []RuntimeMCPServer{{Name: "s", URL: "http://example.test/mcp", Token: "t2"}}}
	unregister1 := r.Register(run1)
	unregister2 := r.Register(run2)
	if got, ok := r.Resolve(""); !ok || got.RunID != "run-2" {
		t.Fatalf("Resolve latest = %+v ok=%v, want run-2", got, ok)
	}
	if got, ok := r.Resolve("run-1"); !ok || got.RunID != "run-1" {
		t.Fatalf("Resolve named = %+v ok=%v, want run-1", got, ok)
	}
	unregister2()
	if got, ok := r.Resolve(""); !ok || got.RunID != "run-1" {
		t.Fatalf("Resolve after unregister = %+v ok=%v, want run-1", got, ok)
	}
	// Re-registering the same id and then calling the old remover must not
	// remove the new context.
	unregister1b := r.Register(run1)
	unregister1()
	if got, ok := r.Resolve("run-1"); !ok || got.RunID != "run-1" {
		t.Fatalf("old unregister removed new registration")
	}
	unregister1b()
	if _, ok := r.Resolve(""); ok {
		t.Fatalf("registry not empty after all removals")
	}
	if r.Len() != 0 {
		t.Fatalf("Len = %d", r.Len())
	}
}

func TestRewriteLoopbackPaperclipURLForBridge(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		apiBase string
		want    string
	}{
		{
			name:    "localhost same port rewrites to reachable Paperclip API base",
			raw:     "http://localhost:3100/mcp/gateways/gw_1",
			apiBase: "http://192.168.1.50:3100",
			want:    "http://192.168.1.50:3100/mcp/gateways/gw_1",
		},
		{
			name:    "127.0.0.1 same port with query rewrites",
			raw:     "http://127.0.0.1:3100/mcp/runtime-tools?x=1",
			apiBase: "http://paperclip:3100",
			want:    "http://paperclip:3100/mcp/runtime-tools?x=1",
		},
		{
			name:    "different port is left untouched",
			raw:     "http://localhost:4000/mcp",
			apiBase: "http://192.168.1.50:3100",
			want:    "http://localhost:4000/mcp",
		},
		{
			name:    "non-loopback is left untouched",
			raw:     "https://mcp.example.test/gw",
			apiBase: "http://192.168.1.50:3100",
			want:    "https://mcp.example.test/gw",
		},
		{
			name:    "loopback api base is already reachable and left untouched",
			raw:     "http://localhost:3100/mcp",
			apiBase: "http://127.0.0.1:3100",
			want:    "http://localhost:3100/mcp",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := rewriteLoopbackPaperclipURL(tc.raw, tc.apiBase); got != tc.want {
				t.Fatalf("rewriteLoopbackPaperclipURL(%q, %q) = %q, want %q", tc.raw, tc.apiBase, got, tc.want)
			}
		})
	}

	info := &RuntimeMCPInfo{
		Tools: &RuntimeToolsAccess{
			MCPEndpoint: "http://localhost:3100/mcp/runtime-tools",
			Rest:        RuntimeToolsREST{ConnectionsSearch: "http://localhost:3100/runtime-tools/connections/search"},
		},
		Servers: []RuntimeMCPServer{{Name: "paperclip-assigned", URL: "http://localhost:3100/mcp/gateways/gw_1"}},
	}
	rewriteRuntimeMCPForBridge(info, "http://192.168.1.50:3100")
	if info.Tools.MCPEndpoint != "http://192.168.1.50:3100/mcp/runtime-tools" ||
		info.Tools.Rest.ConnectionsSearch != "http://192.168.1.50:3100/runtime-tools/connections/search" ||
		info.Servers[0].URL != "http://192.168.1.50:3100/mcp/gateways/gw_1" {
		t.Fatalf("rewriteRuntimeMCPForBridge did not rewrite all URLs: %+v %+v", info.Tools, info.Servers)
	}
}
