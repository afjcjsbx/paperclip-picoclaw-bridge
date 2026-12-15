package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	maxMCPRequestBody     = 4 << 20
	mcpMaxResponseBytes   = 8 << 20
	mcpUpstreamTimeout    = 2 * time.Minute
	defaultAssignedLimit  = 10
	maxAssignedLimit      = 200
	mcpLegacyProtocolName = "2025-11-25"
)

const mcpServerInstructions = "Paperclip runtime MCP proxy for PicoClaw. " +
	"Use connections_search and connection_request for Paperclip connection setup. " +
	"Use list_assigned_tools to discover the integration tools assigned to the active Paperclip run " +
	"(for example Supabase tools), then call_assigned_tool with the exact returned tool name and arguments. " +
	"The proxy tools are scoped to the active Paperclip run."

const connectionsSearchDescription = "Search connections across tool, channel/email, and AI purposes with a service name or natural-language description (up to 4000 characters). Storing a company or personal credential in Paperclip Secrets is a separate operation: use search_api for secret metadata and secure human-entry guidance, not external provider discovery. Choose the relevant method and inspect its management capabilities. For user-requested configuration, discover and call the existing REST operation with search_api/call_api; reuse saved drafts and hand off only required human authentication or consent. Use connection_request for missing access or required user input. Also discovers verified external aggregator apps. Use first when asked to connect a service or usable access is uncertain; respect the returned instruction, recorded declines, and exact providerQuestion. Do not use for arbitrary MCP URLs. Search is read-only."

const connectionRequestDescription = "Request the service identifier returned by connections_search. For an existing connection with missing agent access, pass connectionId and the exact required toolNames to create an embedded Grant access card; only the human can approve it. Follow the search instruction; aggregator routes require the saved provider-selection interaction ID. Only this tool creates the real setup card. If user action is needed, finish independent work, then yield without retrying or asking for credentials in comments."

// mcpToolDefinition is a tool in the stable proxy tool list PicoClaw discovers
// when it connects to the bridge. The dynamic, run-scoped Paperclip tools are
// reached through list_assigned_tools / call_assigned_tool while a wake runs.
type mcpToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

var stableMCPTools = []mcpToolDefinition{
	{
		Name:        "connections_search",
		Description: connectionsSearchDescription,
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"query":{"type":"string","maxLength":4000},
				"retryProviderChoice":{"type":"boolean","description":"Only when the user explicitly asks to reconsider a previous provider choice or decline"}
			},
			"additionalProperties":false
		}`),
	},
	{
		Name:        "connection_request",
		Description: connectionRequestDescription,
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"service":{"type":"string"},
				"connectionId":{"type":"string","description":"Reuse this saved connection"},
				"toolNames":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":20,"uniqueItems":true,"description":"Exact indexed tools needed by this agent"},
				"targetService":{"type":"string","description":"App slug returned by search only when the user explicitly named this external provider"},
				"selectionInteractionId":{"type":"string","description":"Saved answered provider-choice interaction ID for aggregator routes"}
			},
			"required":["service"],
			"additionalProperties":false
		}`),
	},
	{
		Name: "list_assigned_tools",
		Description: "List the Paperclip-assigned integration tools available to the currently active Paperclip run " +
			"(for example Supabase tools). Call this before using an assigned integration, then call the exact returned " +
			"tool name with call_assigned_tool. Tools are scoped to the active run and its assigned connections. Use query " +
			"to filter by name, server, or description, and offset/limit to page through large catalogs. Each result " +
			"contains the exact name, server, description, and inputSchema JSON Schema.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"query":{"type":"string","description":"Optional words matched case-insensitively against tool name, server, or description."},
				"server":{"type":"string","description":"Optional exact server name filter."},
				"offset":{"type":"integer","minimum":0,"default":0},
				"limit":{"type":"integer","minimum":1,"maximum":200,"default":10},
				"run_id":{"type":"string","description":"Optional Paperclip run id (defaults to the most recently active run)."}
			},
			"additionalProperties":false
		}`),
	},
	{
		Name: "call_assigned_tool",
		Description: "Call a Paperclip-assigned integration tool discovered with list_assigned_tools. Pass the exact tool " +
			"name and arguments matching its inputSchema. The call is forwarded to Paperclip with the active run's " +
			"ephemeral MCP token, so Paperclip permissions, approvals, and audit rules apply exactly as usual.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"name":{"type":"string","description":"Exact tool name returned by list_assigned_tools."},
				"arguments":{"type":"object","additionalProperties":true,"description":"Arguments matching the tool's inputSchema. Omit or pass {} if none are required."},
				"server":{"type":"string","description":"Optional exact server name when multiple servers expose the same tool name."},
				"run_id":{"type":"string","description":"Optional Paperclip run id (defaults to the most recently active run)."}
			},
			"required":["name"],
			"additionalProperties":false
		}`),
	},
}

type mcpRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *mcpRPCError) Error() string {
	if e == nil {
		return "mcp rpc error"
	}
	return fmt.Sprintf("mcp rpc error %d: %s", e.Code, e.Message)
}

type mcpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

func (s *Server) handleMCPNotAllowed(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Allow", "POST")
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
}

func (s *Server) handleMCPPost(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxMCPRequestBody))
	if err != nil {
		writeJSONRPCError(w, http.StatusRequestEntityTooLarge, nil, -32600, "request body too large or unreadable")
		return
	}
	var req mcpRPCRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONRPCError(w, http.StatusBadRequest, nil, -32700, "parse error")
		return
	}
	if req.JSONRPC != "" && req.JSONRPC != "2.0" {
		writeJSONRPCError(w, http.StatusBadRequest, nil, -32600, "invalid jsonrpc version")
		return
	}
	if strings.TrimSpace(req.Method) == "" {
		writeJSONRPCError(w, http.StatusBadRequest, nil, -32600, "missing method")
		return
	}
	id := bytes.TrimSpace(req.ID)
	if len(id) == 0 || string(id) == "null" {
		// JSON-RPC notification (for example notifications/initialized).
		w.WriteHeader(http.StatusAccepted)
		return
	}

	result, rpcErr := s.dispatchMCP(r.Context(), &req)
	if rpcErr != nil {
		writeJSONRPCError(w, http.StatusOK, id, rpcErr.Code, rpcErr.Message)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(mcpRPCResponse{JSONRPC: "2.0", ID: id, Result: result})
}

func writeJSONRPCError(w http.ResponseWriter, status int, id json.RawMessage, code int, message string) {
	if len(bytes.TrimSpace(id)) == 0 {
		id = json.RawMessage("null")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(mcpRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &mcpRPCError{Code: code, Message: message},
	})
}

func (s *Server) dispatchMCP(ctx context.Context, req *mcpRPCRequest) (any, *mcpRPCError) {
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &params)
		version := negotiateMCPProtocolVersion(params.ProtocolVersion)
		return map[string]any{
			"protocolVersion": version,
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{
				"name":    "paperclip-picoclaw-bridge",
				"version": "1.0.0",
			},
			"instructions": mcpServerInstructions,
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": stableMCPTools}, nil
	case "tools/call":
		return s.handleMCPToolCall(ctx, req.Params)
	case "server/discover":
		// Not a SEP-2575 server; newer MCP clients fall back to the legacy
		// initialize handshake when discover reports Method not found.
		return nil, &mcpRPCError{Code: -32601, Message: "Method not found: server/discover"}
	default:
		return nil, &mcpRPCError{Code: -32601, Message: "Method not found: " + req.Method}
	}
}

func negotiateMCPProtocolVersion(requested string) string {
	switch strings.TrimSpace(requested) {
	case "2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05":
		return strings.TrimSpace(requested)
	default:
		return mcpLegacyProtocolName
	}
}

func (s *Server) handleMCPToolCall(ctx context.Context, rawParams json.RawMessage) (any, *mcpRPCError) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if len(bytes.TrimSpace(rawParams)) == 0 || json.Unmarshal(rawParams, &params) != nil || strings.TrimSpace(params.Name) == "" {
		return nil, &mcpRPCError{Code: -32602, Message: "invalid tools/call params: name is required"}
	}
	name := strings.TrimSpace(params.Name)
	args, err := normalizeToolArguments(params.Arguments)
	if err != nil {
		return errorToolResultJSON(err.Error()), nil
	}

	switch name {
	case "connections_search", "connection_request":
		return s.proxyRuntimeConnectionTool(ctx, name, args), nil
	case "list_assigned_tools":
		return s.handleListAssignedTools(ctx, args), nil
	case "call_assigned_tool":
		return s.handleCallAssignedTool(ctx, args), nil
	default:
		return nil, &mcpRPCError{Code: -32602, Message: "Unknown tool: " + name}
	}
}

func normalizeToolArguments(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return json.RawMessage(`{}`), nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, fmt.Errorf("arguments must be a JSON object")
	}
	return trimmed, nil
}

func (s *Server) proxyRuntimeConnectionTool(ctx context.Context, name string, args json.RawMessage) json.RawMessage {
	info, ok := s.mcpRuntime.Resolve("")
	if !ok {
		return errorToolResultJSON("No active Paperclip run is available. Paperclip runtime MCP tools only work while a Paperclip heartbeat or chat run is executing.")
	}
	if !info.hasRuntimeTools() {
		return errorToolResultJSON("This Paperclip run did not provide runtime connection tools (paperclipRuntimeTools is missing or incomplete).")
	}
	raw, err := s.callUpstreamMCP(ctx, info.Tools.MCPEndpoint, info.Tools.BearerToken, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if err != nil {
		s.logger.Warn("Paperclip runtime tool call failed", "runId", info.RunID, "tool", name, "error", err.Error())
		return errorToolResultJSON("Paperclip runtime tool call failed: " + err.Error())
	}
	s.logger.Info("proxied Paperclip runtime tool", "runId", info.RunID, "tool", name)
	return ensureToolCallResult(raw)
}

type listAssignedToolsArgs struct {
	Query  string `json:"query"`
	Server string `json:"server"`
	Offset int    `json:"offset"`
	Limit  int    `json:"limit"`
	RunID  string `json:"run_id"`
}

type mcpAssignedTool struct {
	Name        string          `json:"name"`
	Server      string          `json:"server"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type assignedServerStatus struct {
	Name      string `json:"name"`
	ToolCount int    `json:"toolCount"`
	Error     string `json:"error,omitempty"`
}

type assignedToolsResult struct {
	RunID   string                 `json:"runId"`
	Query   string                 `json:"query,omitempty"`
	Tools   []mcpAssignedTool      `json:"tools"`
	Total   int                    `json:"total"`
	Offset  int                    `json:"offset"`
	Limit   int                    `json:"limit"`
	HasMore bool                   `json:"hasMore"`
	Servers []assignedServerStatus `json:"servers"`
}

func (s *Server) resolveRuntimeForTool(runID string) (*RuntimeMCPInfo, json.RawMessage) {
	info, ok := s.mcpRuntime.Resolve(strings.TrimSpace(runID))
	if !ok {
		if strings.TrimSpace(runID) != "" {
			return nil, errorToolResultJSON("No active Paperclip run with id " + strings.TrimSpace(runID) + ". Runtime MCP tools are only available while that run is executing.")
		}
		return nil, errorToolResultJSON("No active Paperclip run is available. Paperclip runtime MCP tools only work while a Paperclip heartbeat or chat run is executing.")
	}
	if !info.hasServers() {
		return nil, errorToolResultJSON("No Paperclip runtime MCP servers are assigned to this run.")
	}
	return info, nil
}

func (s *Server) handleListAssignedTools(ctx context.Context, rawArgs json.RawMessage) json.RawMessage {
	var args listAssignedToolsArgs
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return errorToolResultJSON("Invalid arguments: " + err.Error())
	}
	if args.Offset < 0 {
		args.Offset = 0
	}
	limit := args.Limit
	if limit <= 0 {
		limit = defaultAssignedLimit
	}
	if limit > maxAssignedLimit {
		limit = maxAssignedLimit
	}
	args.Query = strings.TrimSpace(args.Query)
	args.Server = strings.TrimSpace(args.Server)

	info, errResult := s.resolveRuntimeForTool(args.RunID)
	if errResult != nil {
		return errResult
	}

	tools, statuses, err := s.loadAssignedTools(ctx, info, false)
	if err != nil {
		return errorToolResultJSON("Could not list Paperclip assigned tools: " + err.Error())
	}

	filtered := make([]mcpAssignedTool, 0, len(tools))
	queryTokens := strings.Fields(strings.ToLower(args.Query))
	for _, tool := range tools {
		if args.Server != "" && tool.Server != args.Server {
			continue
		}
		if len(queryTokens) > 0 {
			haystack := strings.ToLower(tool.Name + " " + tool.Server + " " + tool.Description)
			matched := true
			for _, token := range queryTokens {
				if !strings.Contains(haystack, token) {
					matched = false
					break
				}
			}
			if !matched {
				continue
			}
		}
		filtered = append(filtered, tool)
	}

	total := len(filtered)
	start := args.Offset
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	page := filtered[start:end]
	if page == nil {
		page = []mcpAssignedTool{}
	}
	statusCopy := statuses
	if statusCopy == nil {
		statusCopy = []assignedServerStatus{}
	}
	out := assignedToolsResult{
		RunID:   info.RunID,
		Query:   args.Query,
		Tools:   page,
		Total:   total,
		Offset:  start,
		Limit:   limit,
		HasMore: end < total,
		Servers: statusCopy,
	}
	return structuredToolResult(out)
}

type callAssignedToolArgs struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Server    string          `json:"server"`
	RunID     string          `json:"run_id"`
}

func (s *Server) handleCallAssignedTool(ctx context.Context, rawArgs json.RawMessage) json.RawMessage {
	var args callAssignedToolArgs
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return errorToolResultJSON("Invalid arguments: " + err.Error())
	}
	args.Name = strings.TrimSpace(args.Name)
	args.Server = strings.TrimSpace(args.Server)
	if args.Name == "" {
		return errorToolResultJSON("Argument name is required: pass the exact tool name returned by list_assigned_tools.")
	}
	toolArgs, err := normalizeToolArguments(args.Arguments)
	if err != nil {
		return errorToolResultJSON(err.Error())
	}
	info, errResult := s.resolveRuntimeForTool(args.RunID)
	if errResult != nil {
		return errResult
	}

	var target *RuntimeMCPServer
	if args.Server != "" {
		for i := range info.Servers {
			if info.Servers[i].Name == args.Server {
				target = &info.Servers[i]
				break
			}
		}
		if target == nil {
			names := make([]string, 0, len(info.Servers))
			for _, server := range info.Servers {
				names = append(names, server.Name)
			}
			return errorToolResultJSON(fmt.Sprintf("Paperclip runtime MCP server %q is not assigned to this run. Available servers: %s", args.Server, strings.Join(names, ", ")))
		}
	} else {
		matches, err := s.findAssignedToolServers(ctx, info, args.Name)
		if err != nil {
			return errorToolResultJSON("Could not resolve Paperclip assigned tool " + args.Name + ": " + err.Error())
		}
		if len(matches) == 0 {
			return errorToolResultJSON(fmt.Sprintf("Tool %q was not found among the MCP tools assigned to this Paperclip run. Call list_assigned_tools to see the available names.", args.Name))
		}
		if len(matches) > 1 {
			names := make([]string, 0, len(matches))
			for _, server := range matches {
				names = append(names, server.Name)
			}
			return errorToolResultJSON(fmt.Sprintf("Tool %q exists on multiple Paperclip runtime MCP servers (%s). Pass the server argument to choose one.", args.Name, strings.Join(names, ", ")))
		}
		serverCopy := matches[0]
		target = &serverCopy
	}

	raw, err := s.callUpstreamMCP(ctx, target.URL, target.Token, "tools/call", map[string]any{
		"name":      args.Name,
		"arguments": toolArgs,
	})
	if err != nil {
		s.logger.Warn("Paperclip assigned tool call failed", "runId", info.RunID, "server", target.Name, "tool", args.Name, "error", err.Error())
		return errorToolResultJSON("Paperclip assigned tool call failed: " + err.Error())
	}
	s.logger.Info("proxied Paperclip assigned tool", "runId", info.RunID, "server", target.Name, "tool", args.Name)
	return ensureToolCallResult(raw)
}

func (s *Server) findAssignedToolServers(ctx context.Context, info *RuntimeMCPInfo, name string) ([]RuntimeMCPServer, error) {
	toolServers, err := s.assignedToolServerMap(ctx, info, false)
	if err != nil {
		return nil, err
	}
	if matches, ok := toolServers[name]; ok && len(matches) > 0 {
		return matches, nil
	}
	// The active gateway catalog may have changed since it was cached; refresh
	// once before reporting an unknown tool.
	toolServers, err = s.assignedToolServerMap(ctx, info, true)
	if err != nil {
		return nil, err
	}
	if matches, ok := toolServers[name]; ok && len(matches) > 0 {
		return matches, nil
	}
	return nil, nil
}

func (s *Server) assignedToolServerMap(ctx context.Context, info *RuntimeMCPInfo, refresh bool) (map[string][]RuntimeMCPServer, error) {
	tools, _, err := s.loadAssignedTools(ctx, info, refresh)
	if err != nil {
		return nil, err
	}
	byName := make(map[string][]RuntimeMCPServer)
	for _, tool := range tools {
		for _, server := range info.Servers {
			if server.Name == tool.Server {
				byName[tool.Name] = append(byName[tool.Name], server)
				break
			}
		}
	}
	return byName, nil
}

func (s *Server) loadAssignedTools(ctx context.Context, info *RuntimeMCPInfo, refresh bool) ([]mcpAssignedTool, []assignedServerStatus, error) {
	statuses := make([]assignedServerStatus, 0, len(info.Servers))
	tools := make([]mcpAssignedTool, 0)
	var failures []string

	for _, server := range info.Servers {
		if !refresh {
			if cached, ok := info.cachedTools(server.Name); ok {
				statuses = append(statuses, assignedServerStatus{Name: server.Name, ToolCount: len(cached)})
				for _, tool := range cached {
					tools = append(tools, assignedTool(server.Name, tool))
				}
				continue
			}
		}
		upstreamTools, err := s.listUpstreamTools(ctx, server.URL, server.Token)
		if err != nil {
			statuses = append(statuses, assignedServerStatus{Name: server.Name, Error: err.Error()})
			failures = append(failures, server.Name+": "+err.Error())
			continue
		}
		info.storeCachedTools(server.Name, upstreamTools)
		statuses = append(statuses, assignedServerStatus{Name: server.Name, ToolCount: len(upstreamTools)})
		for _, tool := range upstreamTools {
			tools = append(tools, assignedTool(server.Name, tool))
		}
	}

	sort.SliceStable(tools, func(i, j int) bool {
		if tools[i].Server != tools[j].Server {
			return tools[i].Server < tools[j].Server
		}
		return tools[i].Name < tools[j].Name
	})
	if len(tools) == 0 && len(failures) > 0 {
		return tools, statuses, errors.New(strings.Join(failures, "; "))
	}
	return tools, statuses, nil
}

func assignedTool(serverName string, tool mcpUpstreamTool) mcpAssignedTool {
	schema := bytes.TrimSpace(tool.InputSchema)
	if len(schema) == 0 || string(schema) == "null" {
		schema = json.RawMessage(`{"type":"object"}`)
	}
	return mcpAssignedTool{
		Name:        tool.Name,
		Server:      serverName,
		Description: tool.Description,
		InputSchema: schema,
	}
}

type mcpUpstreamTool struct {
	Name        string          `json:"name"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

func (s *Server) listUpstreamTools(ctx context.Context, endpoint, token string) ([]mcpUpstreamTool, error) {
	raw, err := s.callUpstreamMCP(ctx, endpoint, token, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var result struct {
		Tools []mcpUpstreamTool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode upstream tools/list result: %w", err)
	}
	tools := make([]mcpUpstreamTool, 0, len(result.Tools))
	for _, tool := range result.Tools {
		tool.Name = strings.TrimSpace(tool.Name)
		if tool.Name == "" {
			continue
		}
		tools = append(tools, tool)
	}
	sort.SliceStable(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	return tools, nil
}

type upstreamRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *upstreamRPCError) Error() string {
	if e == nil {
		return "upstream MCP error"
	}
	return fmt.Sprintf("upstream MCP error %d: %s", e.Code, e.Message)
}

type upstreamRPCResponse struct {
	JSONRPC string            `json:"jsonrpc"`
	ID      json.RawMessage   `json:"id"`
	Result  json.RawMessage   `json:"result,omitempty"`
	Error   *upstreamRPCError `json:"error,omitempty"`
}

func (s *Server) callUpstreamMCP(ctx context.Context, endpoint, token, method string, params any) (json.RawMessage, error) {
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, mcpUpstreamTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, mcpMaxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > mcpMaxResponseBytes {
		return nil, errors.New("upstream MCP response too large")
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("upstream MCP HTTP %d: %s", resp.StatusCode, truncate(strings.TrimSpace(string(body)), 300))
	}
	raw := bytes.TrimSpace(body)
	if len(raw) > 0 && raw[0] != '{' {
		raw = extractSSEDataJSON(raw)
	}
	var out upstreamRPCResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode upstream MCP response: %w", err)
	}
	if out.Error != nil {
		return nil, out.Error
	}
	if len(bytes.TrimSpace(out.Result)) == 0 {
		return json.RawMessage("null"), nil
	}
	return out.Result, nil
}

func extractSSEDataJSON(body []byte) []byte {
	var candidate []byte
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimRight(line, "\r")
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		candidate = []byte(data)
		if bytes.Contains(candidate, []byte(`"result"`)) || bytes.Contains(candidate, []byte(`"error"`)) {
			return candidate
		}
	}
	if len(candidate) > 0 {
		return candidate
	}
	return body
}

func structuredToolResult(payload any) json.RawMessage {
	data, err := json.Marshal(payload)
	if err != nil {
		return errorToolResultJSON("could not encode tool result: " + err.Error())
	}
	out, err := json.Marshal(struct {
		Content           []mcpToolContent `json:"content"`
		StructuredContent json.RawMessage  `json:"structuredContent,omitempty"`
	}{
		Content:           []mcpToolContent{{Type: "text", Text: string(data)}},
		StructuredContent: data,
	})
	if err != nil {
		return errorToolResultJSON("could not encode tool result: " + err.Error())
	}
	return out
}

type mcpToolContent struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

func errorToolResultJSON(msg string) json.RawMessage {
	out, _ := json.Marshal(struct {
		Content []mcpToolContent `json:"content"`
		IsError bool             `json:"isError"`
	}{
		Content: []mcpToolContent{{Type: "text", Text: msg}},
		IsError: true,
	})
	return out
}

// ensureToolCallResult passes a Paperclip CallToolResult through unchanged when
// it has content, and otherwise wraps the raw result as text content.
func ensureToolCallResult(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return errorToolResultJSON("Paperclip MCP tool returned no result.")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		if content, ok := obj["content"]; ok {
			c := bytes.TrimSpace(content)
			if len(c) > 0 && string(c) != "null" {
				return trimmed
			}
		}
		out, _ := json.Marshal(struct {
			Content           []mcpToolContent `json:"content"`
			StructuredContent json.RawMessage  `json:"structuredContent,omitempty"`
		}{
			Content:           []mcpToolContent{{Type: "text", Text: string(trimmed)}},
			StructuredContent: trimmed,
		})
		return out
	}
	out, _ := json.Marshal(struct {
		Content []mcpToolContent `json:"content"`
	}{
		Content: []mcpToolContent{{Type: "text", Text: string(trimmed)}},
	})
	return out
}

func (r *RuntimeMCPInfo) cachedTools(serverName string) ([]mcpUpstreamTool, bool) {
	if r == nil {
		return nil, false
	}
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if r.toolCache == nil {
		return nil, false
	}
	tools, ok := r.toolCache[serverName]
	if !ok {
		return nil, false
	}
	return append([]mcpUpstreamTool(nil), tools...), true
}

func (r *RuntimeMCPInfo) storeCachedTools(serverName string, tools []mcpUpstreamTool) {
	if r == nil {
		return
	}
	copied := append([]mcpUpstreamTool(nil), tools...)
	r.cacheMu.Lock()
	if r.toolCache == nil {
		r.toolCache = make(map[string][]mcpUpstreamTool)
	}
	r.toolCache[serverName] = copied
	r.cacheMu.Unlock()
}
