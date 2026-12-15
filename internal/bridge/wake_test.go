package bridge

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/afjcjsbx/paperclip-picoclaw-bridge/internal/config"
)

func TestParseWakeRequestFromHTTPAdapterBody(t *testing.T) {
	body, _ := json.Marshal(map[string]any{
		"agentId": "agent-1",
		"runId":   "run-2",
		"context": map[string]any{
			"issueId":    "issue-3",
			"companyId":  "company-4",
			"wakeReason": "issue_comment_mentioned",
			"commentId":  "comment-5",
			"approvalId": "approval-6",
			"issueIds":   []any{"issue-9", "issue-10"},
			"paperclipWake": map[string]any{
				"issue": map[string]any{"title": "Hello"},
			},
		},
		"paperclipRuntimeTools": map[string]any{"bearerToken": "secret"},
	})
	req, err := parseWakeRequest(body, "")
	if err != nil {
		t.Fatalf("parseWakeRequest: %v", err)
	}
	if req.RunID != "run-2" || req.AgentID != "agent-1" || req.IssueID != "issue-3" || req.CompanyID != "company-4" {
		t.Fatalf("unexpected wake ids: %+v", req)
	}
	if req.WakeReason != "issue_comment_mentioned" || req.WakeCommentID != "comment-5" || req.ApprovalID != "approval-6" {
		t.Fatalf("unexpected wake fields: %+v", req)
	}
	if len(req.IssueIDs) != 2 || req.IssueIDs[0] != "issue-9" {
		t.Fatalf("issueIds = %v", req.IssueIDs)
	}
	ctxJSON := FormatContextJSON(req.Context)
	if strings.Contains(ctxJSON, "secret") || strings.Contains(ctxJSON, "paperclipRuntimeTools") {
		t.Fatalf("runtime tool credentials leaked into prompt context: %s", ctxJSON)
	}
	if !strings.Contains(ctxJSON, "issue_comment_mentioned") {
		t.Fatalf("context JSON missing fields: %s", ctxJSON)
	}
}

func TestParseWakeRequestFallsBackToNestedWakeAndHeader(t *testing.T) {
	body := []byte(`{"agentId":"agent-1","context":{"paperclipWake":{"issueId":"issue-9","wakeReason":"timer"}}}`)
	req, err := parseWakeRequest(body, "run-7")
	if err != nil {
		t.Fatalf("parseWakeRequest: %v", err)
	}
	if req.RunID != "run-7" {
		t.Fatalf("RunID = %q", req.RunID)
	}
	if req.AgentID != "agent-1" {
		t.Fatalf("AgentID = %q", req.AgentID)
	}
	if req.IssueID != "issue-9" || req.WakeReason != "timer" {
		t.Fatalf("unexpected nested wake fields: %+v", req)
	}
}

func TestParseWakeRequestConversationMode(t *testing.T) {
	body := []byte(`{
		"agentId":"agent-1",
		"runId":"run-1",
		"context":{
			"issueId":"chat-issue-1",
			"conversationMode":true,
			"wakeReason":"issue_commented",
			"paperclipWakeComment":{"body":"ciao pico!","authorType":"user"},
			"paperclipWake":{"comments":[{"body":"ciao pico!","authorType":"user"}]}
		}
	}`)
	req, err := parseWakeRequest(body, "")
	if err != nil {
		t.Fatalf("parseWakeRequest: %v", err)
	}
	if !req.ConversationMode {
		t.Fatalf("ConversationMode = false, want true")
	}
	if req.IssueID != "chat-issue-1" {
		t.Fatalf("IssueID = %q", req.IssueID)
	}
	prompt := BuildPrompt(PromptInput{
		Wake:   req,
		APIURL: "http://paperclip:3100",
		APIKey: "secret",
	})
	for _, want := range []string{
		"Paperclip Agent Chat turn",
		"ciao pico!",
		"the bridge will post your final reply",
		"Do not call the Paperclip API",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("conversation prompt missing %q\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "POST /api/issues/{issueId}/checkout") {
		t.Errorf("conversation prompt must not include the issue task workflow:\n%s", prompt)
	}
	if strings.Contains(prompt, "PAPERCLIP_API_KEY=secret") {
		t.Errorf("conversation prompt should not expose the API key")
	}
}

func TestParseWakeRequestErrors(t *testing.T) {
	if _, err := parseWakeRequest([]byte(`not json`), "run"); err == nil {
		t.Fatal("expected invalid JSON error")
	}
	if _, err := parseWakeRequest([]byte(`{"agentId":"a"}`), ""); err == nil {
		t.Fatal("expected missing runId error")
	}
	if _, err := parseWakeRequest([]byte(`{"runId":"r"}`), ""); err == nil {
		t.Fatal("expected missing agentId error")
	}
}

func TestSessionContextIDStrategies(t *testing.T) {
	req := WakeRequest{AgentID: "agent-1", RunID: "run-1", IssueID: "issue-1"}

	tests := []struct {
		name     string
		strategy config.SessionStrategy
		key      string
		wake     WakeRequest
		want     string
	}{
		{"issue", config.SessionIssue, "", req, "pc-agent-1-issue-issue-1"},
		{"issue without issue falls back to key", config.SessionIssue, "paperclip", WakeRequest{AgentID: "agent-1", RunID: "run-1"}, "pc-agent-1-paperclip"},
		{"fixed", config.SessionFixed, "team", req, "pc-agent-1-team"},
		{"fixed default key", config.SessionFixed, "", req, "pc-agent-1-paperclip"},
		{"run", config.SessionRun, "", req, "pc-agent-1-run-run-1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := SessionContextID(tc.strategy, tc.key, tc.wake); got != tc.want {
				t.Fatalf("SessionContextID = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSanitizeContextID(t *testing.T) {
	if got := sanitizeContextID("agent:1/issue 2"); got != "agent-1-issue-2" {
		t.Fatalf("sanitized = %q", got)
	}
	if got := sanitizeContextID("!!!"); got != "paperclip" {
		t.Fatalf("sanitized empty = %q", got)
	}
	long := strings.Repeat("a", 200)
	got := sanitizeContextID(long)
	if len(got) != 128 {
		t.Fatalf("length = %d, want 128", len(got))
	}
	if got == sanitizeContextID(long+"b") {
		t.Fatalf("truncated ids should stay distinct")
	}
	for _, r := range got {
		valid := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-'
		if !valid {
			t.Fatalf("invalid rune %q in sanitized id", r)
		}
	}
}

func TestBuildPromptUnknownCompanyAndTaskless(t *testing.T) {
	prompt := BuildPrompt(PromptInput{
		Wake: WakeRequest{
			RunID:      "run-1",
			AgentID:    "agent-1",
			WakeReason: "on_demand",
		},
		APIURL:        "http://paperclip:3100/",
		APIKey:        "secret-key",
		ContextPretty: `{"source":"on_demand"}`,
	})
	for _, want := range []string{
		"PAPERCLIP_API_URL=http://paperclip:3100\n",
		"PAPERCLIP_API_KEY=secret-key",
		"resolve via GET /api/agents/me",
		"No issue is attached to this wake",
		"http://paperclip:3100/api/agents/me",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q\n%s", want, prompt)
		}
	}
}

func TestParseWakeRuntimeMCPAndStripCredentials(t *testing.T) {
	body := []byte(`{
		"agentId":"agent-1",
		"runId":"run-rt-1",
		"context":{
			"issueId":"issue-rt-1",
			"paperclipRuntimeTools":{"mcpEndpoint":"http://paperclip:3100/mcp/runtime-tools","bearerToken":"runtime-secret"},
			"paperclipRuntimeMcpServers":[{"name":"paperclip-assigned","url":"http://paperclip:3100/mcp/gateways/gw_1","token":"assigned-secret","connectionId":"assignment:abc"}],
			"paperclipManagedMcp":{"gateways":[{"token":"managed-secret"}]}
		},
		"paperclipRuntimeTools":{
			"version":1,
			"guidance":"Connection tools",
			"mcpEndpoint":"http://paperclip:3100/mcp/runtime-tools",
			"bearerToken":"runtime-secret",
			"expiresAt":"2026-12-15T17:00:00.000Z",
			"tools":["connections_search","connection_request"]
		},
		"paperclipRuntimeMcpServers":[
			{"name":"paperclip-assigned","url":"http://paperclip:3100/mcp/gateways/gw_1","token":"assigned-secret","connectionId":"assignment:abc"},
			{"name":"bad-url","url":"ftp://example.test/mcp","token":"x"},
			{"name":"missing-token","url":"http://paperclip:3100/mcp/x"},
			{"name":"paperclip-assigned","url":"http://paperclip:3100/duplicate","token":"duplicate"}
		]
	}`)
	req, err := parseWakeRequest(body, "")
	if err != nil {
		t.Fatalf("parseWakeRequest: %v", err)
	}
	if req.RuntimeTools == nil || req.RuntimeTools.MCPEndpoint != "http://paperclip:3100/mcp/runtime-tools" || req.RuntimeTools.BearerToken != "runtime-secret" {
		t.Fatalf("runtime tools not parsed: %+v", req.RuntimeTools)
	}
	if len(req.RuntimeMCPServers) != 1 {
		t.Fatalf("runtime MCP servers = %+v, want one valid deduped server", req.RuntimeMCPServers)
	}
	srv := req.RuntimeMCPServers[0]
	if srv.Name != "paperclip-assigned" || srv.URL != "http://paperclip:3100/mcp/gateways/gw_1" || srv.Token != "assigned-secret" || srv.ConnectionID != "assignment:abc" {
		t.Fatalf("unexpected runtime MCP server: %+v", srv)
	}

	ctxJSON := FormatContextJSON(req.Context)
	for _, leaked := range []string{"runtime-secret", "assigned-secret", "managed-secret", "paperclipRuntimeTools", "paperclipRuntimeMcpServers", "paperclipManagedMcp"} {
		if strings.Contains(ctxJSON, leaked) {
			t.Errorf("context JSON leaked %q: %s", leaked, ctxJSON)
		}
	}

	prompt := BuildPrompt(PromptInput{
		Wake:          req,
		APIURL:        "http://paperclip:3100",
		APIKey:        "agent-key",
		RuntimeMCP:    true,
		ContextPretty: ctxJSON,
	})
	for _, want := range []string{"Paperclip runtime MCP tools", "list_assigned_tools", "call_assigned_tool", "mcp_paperclip_list_assigned_tools"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	for _, leaked := range []string{"runtime-secret", "assigned-secret", "managed-secret", "/mcp/runtime-tools", "/mcp/gateways"} {
		if strings.Contains(prompt, leaked) {
			t.Errorf("prompt leaked %q", leaked)
		}
	}

	conversation := BuildPrompt(PromptInput{
		Wake: WakeRequest{
			RunID:            "run-chat-rt",
			AgentID:          "agent-1",
			ConversationMode: true,
			Context: map[string]any{
				"paperclipWakeComment": map[string]any{"body": "elenca i progetti supabase", "authorType": "user"},
			},
		},
		APIURL:     "http://paperclip:3100",
		RuntimeMCP: true,
	})
	for _, want := range []string{"list_assigned_tools", "call_assigned_tool", "elenca i progetti supabase"} {
		if !strings.Contains(conversation, want) {
			t.Errorf("conversation prompt missing %q", want)
		}
	}
}
