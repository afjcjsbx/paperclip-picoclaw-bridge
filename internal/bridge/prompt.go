package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// AgentInfo is the subset of GET /api/agents/me the bridge uses in the prompt.
type AgentInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Role      string `json:"role"`
	Title     string `json:"title"`
	CompanyID string `json:"companyId"`
}

// FetchAgentInfo calls Paperclip's GET /api/agents/me with the agent API key.
// It is best-effort: callers may continue with the wake payload alone.
func FetchAgentInfo(ctx context.Context, apiURL, apiKey string, client *http.Client) (*AgentInfo, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("missing Paperclip API key")
	}
	if client == nil {
		client = http.DefaultClient
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(apiURL, "/")+"/api/agents/me", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("GET /api/agents/me returned HTTP %d: %s", resp.StatusCode, truncate(strings.TrimSpace(string(body)), 200))
	}
	var info AgentInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, fmt.Errorf("decode agent info: %w", err)
	}
	return &info, nil
}

// PromptInput holds everything needed to render the PicoClaw prompt.
type PromptInput struct {
	Wake          WakeRequest
	Agent         *AgentInfo
	APIURL        string
	APIKey        string
	ContextPretty string
	// RuntimeMCP is true when Paperclip supplied run-scoped runtime MCP access
	// for this wake (forwarded through the bridge MCP proxy).
	RuntimeMCP bool
}

// BuildPrompt renders the Paperclip heartbeat prompt handed to PicoClaw.
func BuildPrompt(in PromptInput) string {
	wake := in.Wake
	apiURL := strings.TrimRight(in.APIURL, "/")
	agentID := wake.AgentID
	companyID := wake.CompanyID
	agentName := ""
	agentRole := ""
	if in.Agent != nil {
		if in.Agent.ID != "" {
			agentID = in.Agent.ID
		}
		if in.Agent.Name != "" {
			agentName = in.Agent.Name
		}
		if companyID == "" {
			companyID = in.Agent.CompanyID
		}
		agentRole = strings.TrimSpace(strings.Join(nonEmpty(in.Agent.Title, in.Agent.Role), " / "))
	}

	if wake.ConversationMode {
		return buildConversationPrompt(wake, agentName, agentID, companyID, agentRole, in.RuntimeMCP)
	}

	issueID := wake.IssueID
	issueIDDisplay := issueID
	if issueIDDisplay == "" {
		issueIDDisplay = "(none)"
	}
	companyDisplay := companyID
	if companyDisplay == "" {
		companyDisplay = "(resolve via GET /api/agents/me -> companyId)"
	}

	var b strings.Builder
	b.WriteString("# Paperclip wake event\n\n")
	b.WriteString("You are PicoClaw acting as a Paperclip agent employee. A Paperclip heartbeat woke you. ")
	b.WriteString("Execute the heartbeat workflow below now, using your tools. Your `exec` tool can run `curl` against the Paperclip API.\n\n")

	b.WriteString("## Agent\n")
	if agentName != "" {
		fmt.Fprintf(&b, "- name: %s\n", agentName)
	}
	fmt.Fprintf(&b, "- agent id: %s\n", agentID)
	if companyID != "" {
		fmt.Fprintf(&b, "- companyId: %s\n", companyID)
	}
	if agentRole != "" {
		fmt.Fprintf(&b, "- role/title: %s\n", agentRole)
	}
	b.WriteString("\n")

	if issue := extractIssueSummary(wake.Context); issue.HasContent() {
		b.WriteString("## Current issue\n")
		if issue.Identifier != "" {
			fmt.Fprintf(&b, "- identifier: %s\n", issue.Identifier)
		}
		if issue.ID != "" {
			fmt.Fprintf(&b, "- issue id: %s\n", issue.ID)
		}
		if issue.Title != "" {
			fmt.Fprintf(&b, "- title: %s\n", issue.Title)
		}
		if issue.Status != "" {
			fmt.Fprintf(&b, "- status: %s\n", issue.Status)
		}
		if issue.Priority != "" {
			fmt.Fprintf(&b, "- priority: %s\n", issue.Priority)
		}
		if issue.Description != "" {
			b.WriteString("- description:\n\n")
			b.WriteString(truncate(issue.Description, 8000))
			b.WriteString("\n\n")
		} else {
			b.WriteString("\n")
		}
	}

	b.WriteString("## Run context\n")
	fmt.Fprintf(&b, "PAPERCLIP_API_URL=%s\n", apiURL)
	fmt.Fprintf(&b, "PAPERCLIP_API_KEY=%s\n", in.APIKey)
	fmt.Fprintf(&b, "PAPERCLIP_AGENT_ID=%s\n", agentID)
	fmt.Fprintf(&b, "PAPERCLIP_COMPANY_ID=%s\n", companyDisplay)
	fmt.Fprintf(&b, "PAPERCLIP_RUN_ID=%s\n", wake.RunID)
	if issueID != "" {
		fmt.Fprintf(&b, "PAPERCLIP_TASK_ID=%s\n", issueID)
	}
	if wake.WakeReason != "" {
		fmt.Fprintf(&b, "PAPERCLIP_WAKE_REASON=%s\n", wake.WakeReason)
	}
	if wake.WakeCommentID != "" {
		fmt.Fprintf(&b, "PAPERCLIP_WAKE_COMMENT_ID=%s\n", wake.WakeCommentID)
	}
	if wake.ApprovalID != "" {
		fmt.Fprintf(&b, "PAPERCLIP_APPROVAL_ID=%s\n", wake.ApprovalID)
	}
	if wake.ApprovalStatus != "" {
		fmt.Fprintf(&b, "PAPERCLIP_APPROVAL_STATUS=%s\n", wake.ApprovalStatus)
	}
	if len(wake.IssueIDs) > 0 {
		fmt.Fprintf(&b, "PAPERCLIP_LINKED_ISSUE_IDS=%s\n", strings.Join(wake.IssueIDs, ","))
	}
	b.WriteString("\n")

	b.WriteString("## HTTP rules\n")
	b.WriteString("- Use the header `Authorization: Bearer <PAPERCLIP_API_KEY>` on every Paperclip API call.\n")
	b.WriteString("- Use the header `X-Paperclip-Run-Id: <PAPERCLIP_RUN_ID>` on every mutating call (POST, PATCH, DELETE).\n")
	b.WriteString("- Every `exec` call starts a fresh shell whose environment is sanitized, so put literal values from the Run context into each command.\n")
	b.WriteString("- Example (replace the placeholders with the literal values above):\n")
	fmt.Fprintf(&b, "  curl -sS -H \"Authorization: Bearer <PAPERCLIP_API_KEY>\" -H \"X-Paperclip-Run-Id: <PAPERCLIP_RUN_ID>\" %s/api/agents/me\n", apiURL)
	b.WriteString("- Use only documented `/api` endpoints listed below. Do NOT call guessed endpoints such as /api/cloud-adapter/*, /api/cloud-adapters/*, /api/adapters/cloud/*, or /api/heartbeat.\n")
	b.WriteString("- Never print PAPERCLIP_API_KEY in comments or in your final reply.\n")
	b.WriteString("\n")

	if in.RuntimeMCP {
		b.WriteString("## Paperclip runtime MCP tools\n")
		b.WriteString("- This run is connected to Paperclip's runtime MCP proxy through your MCP tools: `connections_search`, `connection_request`, `list_assigned_tools`, and `call_assigned_tool` (when the MCP server is named `paperclip`, PicoClaw registers them as `mcp_paperclip_connections_search`, `mcp_paperclip_connection_request`, `mcp_paperclip_list_assigned_tools`, and `mcp_paperclip_call_assigned_tool`).\n")
		b.WriteString("- Use `connections_search` / `connection_request` for connection discovery and access requests. Use `list_assigned_tools` to discover the integration tools assigned to this run (for example Supabase), then `call_assigned_tool` with the exact returned tool name and its arguments to call them. These tools are scoped to this active run and only work while it is running.\n")
		b.WriteString("\n")
	}

	b.WriteString("## Workflow\n")
	b.WriteString("1. Call `GET /api/agents/me` to confirm your identity (and get companyId if it was not known).\n")
	b.WriteString("2. If PAPERCLIP_APPROVAL_ID is set, handle the approval first: `GET /api/approvals/{approvalId}` and `GET /api/approvals/{approvalId}/issues`; close linked issues if resolved, otherwise comment why they remain open.\n")
	if issueIDDisplay != "(none)" {
		fmt.Fprintf(&b, "3. An issue is attached to this wake: issueId=`%s`.\n", issueIDDisplay)
		b.WriteString("   - Checkout it before working: `POST /api/issues/{issueId}/checkout` with body `{\"agentId\":\"<PAPERCLIP_AGENT_ID>\",\"expectedStatuses\":[\"todo\",\"backlog\",\"blocked\",\"in_review\"]}`. If you get 409 Conflict, stop and pick another task; never retry a 409.\n")
		b.WriteString("   - Read it: `GET /api/issues/{issueId}` and `GET /api/issues/{issueId}/comments`.\n")
		b.WriteString("4. Otherwise (no issue attached, or you need more work): `GET /api/companies/{companyId}/issues?assigneeAgentId=<PAPERCLIP_AGENT_ID>&status=todo,in_progress,in_review,blocked`. Pick in_progress first, then in_review when woken by a comment, then todo, then blocked; then checkout it as in step 3.\n")
	} else {
		b.WriteString("3. No issue is attached to this wake. Find your inbox: `GET /api/companies/{companyId}/issues?assigneeAgentId=<PAPERCLIP_AGENT_ID>&status=todo,in_progress,in_review,blocked`. Pick in_progress first, then in_review when woken by a comment, then todo, then blocked. Checkout the chosen issue with `POST /api/issues/{issueId}/checkout` body `{\"agentId\":\"<PAPERCLIP_AGENT_ID>\",\"expectedStatuses\":[\"todo\",\"backlog\",\"blocked\",\"in_review\"]}` (never retry a 409), then `GET /api/issues/{issueId}` and `GET /api/issues/{issueId}/comments`.\n")
	}
	b.WriteString("5. Do the work the issue asks for. If it is actionable, take concrete action in this run; do not stop at a plan unless planning was requested. Leave durable progress in comments, documents, or work products, and state the next action.\n")
	b.WriteString("   - When a user must choose, answer structured questions, or confirm a proposal, create an issue-thread interaction with `POST /api/issues/{issueId}/interactions`. For plan approval update the `plan` document first, then create a `request_confirmation` bound to the latest revision and wait for acceptance before implementing.\n")
	b.WriteString("   - If blocked, `PATCH /api/issues/{issueId}` with `{\"status\":\"blocked\",\"comment\":\"what is blocked, who owns the unblock, and the next action\"}`.\n")
	b.WriteString("   - If instructions require a comment, `POST /api/issues/{issueId}/comments` with `{\"body\":\"...\"}`.\n")
	b.WriteString("   - If you need more work after finishing, you may create issues with `POST /api/companies/{companyId}/issues` (always set parentId and goalId on subtasks when applicable).\n")
	b.WriteString("6. When the issue is complete, `PATCH /api/issues/{issueId}` with `{\"status\":\"done\",\"comment\":\"what changed and why\"}`.\n")
	b.WriteString("7. Reply here with a concise summary of what you did, what changed, and any blocker or next action.\n")
	b.WriteString("\n")

	if strings.TrimSpace(in.ContextPretty) != "" {
		b.WriteString("## Paperclip wake context (JSON)\n")
		b.WriteString("```json\n")
		b.WriteString(strings.TrimSpace(in.ContextPretty))
		b.WriteString("\n```\n")
	}
	return b.String()
}

// buildConversationPrompt renders a compact prompt for Paperclip Agent Chat
// turns. The bridge posts PicoClaw's final reply as an agent comment on the
// conversation issue, so the agent only needs to answer the user's message.
func buildConversationPrompt(wake WakeRequest, agentName, agentID, companyID, agentRole string, runtimeMCP bool) string {
	var b strings.Builder
	b.WriteString("# Paperclip Agent Chat turn\n\n")
	b.WriteString("You are PicoClaw, replying in an ongoing Paperclip Agent Chat conversation. ")
	b.WriteString("Answer the user's latest message directly and concisely as your final reply text. ")
	b.WriteString("Do not call the Paperclip API, do not checkout the conversation, and do not change any issue or conversation status: ")
	b.WriteString("the bridge will post your final reply into the conversation as your agent comment.\n\n")

	b.WriteString("## Agent\n")
	if agentName != "" {
		fmt.Fprintf(&b, "- name: %s\n", agentName)
	}
	fmt.Fprintf(&b, "- agent id: %s\n", agentID)
	if companyID != "" {
		fmt.Fprintf(&b, "- companyId: %s\n", companyID)
	}
	if agentRole != "" {
		fmt.Fprintf(&b, "- role/title: %s\n", agentRole)
	}
	b.WriteString("\n")

	messages := extractConversationMessages(wake.Context)
	if len(messages) > 0 {
		b.WriteString("## New messages in this turn\n")
		for _, m := range messages {
			author := m.Author
			if author == "" {
				author = "user"
			}
			fmt.Fprintf(&b, "\n[%s]\n%s\n", author, strings.TrimSpace(m.Body))
		}
		b.WriteString("\n")
	} else if latest := extractLatestUserMessage(wake.Context); latest != "" {
		b.WriteString("## Latest user message\n")
		b.WriteString(strings.TrimSpace(latest))
		b.WriteString("\n\n")
	}

	if runtimeMCP {
		b.WriteString("If the user's message needs an integration tool assigned to this run (for example Supabase), ")
		b.WriteString("you may use your Paperclip runtime MCP tools (`connections_search`, `connection_request`, ")
		b.WriteString("`list_assigned_tools`, `call_assigned_tool`; PicoClaw prefixes them with `mcp_<server>_`) to look up and call it. ")
		b.WriteString("They are scoped to this active run.\n")
	}
	b.WriteString("Reply in the same language the user used. Keep it natural, helpful, and self-contained; ")
	b.WriteString("never include API keys or internal IDs unless the user explicitly asks for them.\n")
	return b.String()
}

type conversationMessage struct {
	Author string
	Body   string
}

func extractConversationMessages(ctx map[string]any) []conversationMessage {
	wake := nestedMap(ctx, "paperclipWake")
	if wake == nil {
		return nil
	}
	rawComments, ok := wake["comments"].([]any)
	if !ok {
		return nil
	}
	out := make([]conversationMessage, 0, len(rawComments))
	for _, entry := range rawComments {
		comment, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		body := stringField(comment, "body")
		if body == "" {
			continue
		}
		author := stringField(comment, "authorType")
		if author == "" {
			if m, ok := comment["author"].(map[string]any); ok {
				author = stringField(m, "type")
			}
		}
		out = append(out, conversationMessage{Author: author, Body: body})
	}
	return out
}

func extractLatestUserMessage(ctx map[string]any) string {
	wakeComment, _ := ctx["paperclipWakeComment"].(map[string]any)
	if body := stringField(wakeComment, "body"); body != "" {
		return body
	}
	messages := extractConversationMessages(ctx)
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Author == "user" || messages[i].Author == "" {
			return messages[i].Body
		}
	}
	return ""
}

type issueSummary struct {
	ID          string
	Identifier  string
	Title       string
	Description string
	Status      string
	Priority    string
}

func (s issueSummary) HasContent() bool {
	return s.ID != "" || s.Title != "" || s.Description != "" || s.Identifier != ""
}

// extractIssueSummary reads the issue block Paperclip embeds in paperclipWake.
func extractIssueSummary(ctx map[string]any) issueSummary {
	wake := nestedMap(ctx, "paperclipWake")
	if wake == nil {
		return issueSummary{}
	}
	issue := nestedMap(wake, "issue")
	if issue == nil {
		if raw, ok := wake["issue"]; ok {
			issue, _ = raw.(map[string]any)
		}
	}
	if issue == nil {
		return issueSummary{}
	}
	return issueSummary{
		ID:          stringField(issue, "id"),
		Identifier:  stringField(issue, "identifier"),
		Title:       stringField(issue, "title"),
		Description: stringField(issue, "description"),
		Status:      stringField(issue, "status"),
		Priority:    stringField(issue, "priority"),
	}
}

// FormatContextJSON renders the wake context for the prompt, omitting runtime
// tool credentials that PicoClaw cannot use and that should not end up in a
// conversation history.
func FormatContextJSON(ctx map[string]any) string {
	if len(ctx) == 0 {
		return "{}"
	}
	filtered := make(map[string]any, len(ctx))
	for k, v := range ctx {
		switch k {
		case "paperclipRuntimeTools", "paperclipRuntimeMcpServers", "paperclipRuntimeMcp", "paperclipManagedMcp":
			continue
		default:
			filtered[k] = v
		}
	}
	data, err := json.MarshalIndent(filtered, "", "  ")
	if err != nil {
		return "{}"
	}
	// Bound the block so a pathological context cannot blow up the prompt.
	const maxContextChars = 60_000
	if len(data) > maxContextChars {
		return string(data[:maxContextChars]) + "\n... [context truncated]"
	}
	return string(data)
}

func nonEmpty(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
