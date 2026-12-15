package bridge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/afjcjsbx/paperclip-picoclaw-bridge/internal/config"
)

// WakeRequest is the normalized view of a Paperclip HTTP adapter invocation.
type WakeRequest struct {
	RunID          string
	AgentID        string
	CompanyID      string
	IssueID        string
	WakeReason     string
	WakeCommentID  string
	ApprovalID     string
	ApprovalStatus string
	IssueIDs       []string
	// ConversationMode is true for Paperclip Agent Chat turns, where the agent's
	// reply must be posted back to the conversation issue as a comment.
	ConversationMode bool
	// Context is the raw Paperclip invocation context (kept for prompt rendering).
	Context map[string]any
	// RuntimeTools holds Paperclip's run-scoped runtime connection tool
	// descriptor (paperclipRuntimeTools), when the adapter supplied one.
	RuntimeTools *RuntimeToolsAccess
	// RuntimeMCPServers holds the run-scoped MCP servers assigned to the run
	// (paperclipRuntimeMcpServers, for example the assigned app gateway).
	RuntimeMCPServers []RuntimeMCPServer
}

func (w WakeRequest) runtimeMCPInfo() *RuntimeMCPInfo {
	if w.RuntimeTools == nil && len(w.RuntimeMCPServers) == 0 {
		return nil
	}
	return &RuntimeMCPInfo{
		RunID:   w.RunID,
		Tools:   w.RuntimeTools,
		Servers: append([]RuntimeMCPServer(nil), w.RuntimeMCPServers...),
		Started: time.Now(),
	}
}

// parseWakeRequest extracts the fields the bridge cares about from the HTTP
// adapter payload and the X-Paperclip-Run-Id header. Paperclip's http adapter
// sends the raw invocation context; fields are looked up in the common places
// so the bridge keeps working as Paperclip evolves.
func parseWakeRequest(body []byte, runIDHeader string) (WakeRequest, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return WakeRequest{}, fmt.Errorf("invalid JSON body: %w", err)
	}
	if raw == nil {
		return WakeRequest{}, errors.New("JSON body must be an object")
	}

	req := WakeRequest{
		RunID:     firstNonEmpty(stringField(raw, "runId"), strings.TrimSpace(runIDHeader)),
		AgentID:   firstNonEmpty(stringField(raw, "agentId"), stringField(raw, "agent_id")),
		CompanyID: stringField(raw, "companyId"),
	}
	if ctx, ok := raw["context"].(map[string]any); ok {
		req.Context = ctx
	} else {
		req.Context = map[string]any{}
	}

	// Some deployments put the wake fields at the top level via payloadTemplate.
	if req.RunID == "" {
		req.RunID = stringField(raw, "run_id")
	}
	if req.AgentID == "" {
		req.AgentID = stringField(raw, "agent_id")
	}

	wake := nestedMap(req.Context, "paperclipWake")
	continuation := nestedMap(req.Context, "executionContinuation")
	wakeContinuation := nestedMap(wake, "executionContinuation")

	req.CompanyID = firstNonEmpty(
		req.CompanyID,
		stringField(req.Context, "companyId"),
		stringField(wake, "companyId"),
		stringField(continuation, "companyId"),
		stringField(wakeContinuation, "companyId"),
	)
	req.IssueID = firstNonEmpty(
		stringField(req.Context, "issueId"),
		stringField(req.Context, "taskId"),
		stringField(wake, "issueId"),
		stringField(wake, "taskId"),
		stringField(continuation, "issueId"),
		stringField(wakeContinuation, "issueId"),
		stringField(raw, "issueId"),
		stringField(raw, "taskId"),
	)
	req.WakeReason = firstNonEmpty(
		stringField(req.Context, "wakeReason"),
		stringField(req.Context, "reason"),
		stringField(wake, "wakeReason"),
	)
	req.WakeCommentID = firstNonEmpty(
		stringField(req.Context, "wakeCommentId"),
		stringField(req.Context, "commentId"),
		stringField(wake, "wakeCommentId"),
		stringField(wake, "commentId"),
	)
	req.ApprovalID = firstNonEmpty(stringField(req.Context, "approvalId"), stringField(wake, "approvalId"))
	req.ApprovalStatus = firstNonEmpty(stringField(req.Context, "approvalStatus"), stringField(wake, "approvalStatus"))
	req.IssueIDs = stringSliceField(req.Context, "issueIds")
	if len(req.IssueIDs) == 0 {
		req.IssueIDs = stringSliceField(wake, "issueIds")
	}
	if v, ok := req.Context["conversationMode"].(bool); ok {
		req.ConversationMode = v
	}
	req.RuntimeTools, req.RuntimeMCPServers = parseRuntimeAccess(raw)

	if req.RunID == "" {
		return WakeRequest{}, errors.New("missing runId (body.runId or X-Paperclip-Run-Id header)")
	}
	if req.AgentID == "" {
		return WakeRequest{}, errors.New("missing agentId in body")
	}
	return req, nil
}

// SessionContextID derives the A2A contextId (PicoClaw conversation) for a wake.
// IDs are restricted to 1-128 chars of [A-Za-z0-9._-]; the result is always valid.
func SessionContextID(strategy config.SessionStrategy, configuredKey string, req WakeRequest) string {
	var raw string
	switch strategy {
	case config.SessionRun:
		raw = fmt.Sprintf("pc-%s-run-%s", req.AgentID, req.RunID)
	case config.SessionFixed:
		if strings.TrimSpace(configuredKey) == "" {
			configuredKey = config.DefaultSessionKey
		}
		raw = fmt.Sprintf("pc-%s-%s", req.AgentID, configuredKey)
	case config.SessionIssue:
		if req.IssueID != "" {
			raw = fmt.Sprintf("pc-%s-issue-%s", req.AgentID, req.IssueID)
		} else {
			if strings.TrimSpace(configuredKey) == "" {
				configuredKey = config.DefaultSessionKey
			}
			raw = fmt.Sprintf("pc-%s-%s", req.AgentID, configuredKey)
		}
	default:
		raw = fmt.Sprintf("pc-%s-%s", req.AgentID, req.RunID)
	}
	return sanitizeContextID(raw)
}

func sanitizeContextID(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "paperclip"
	}
	if len(out) > 128 {
		sum := sha256.Sum256([]byte(raw))
		suffix := hex.EncodeToString(sum[:4])
		out = strings.TrimRight(out[:128-1-len(suffix)], "-") + "-" + suffix
	}
	return out
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	switch v := m[key].(type) {
	case string:
		return strings.TrimSpace(v)
	default:
		return ""
	}
}

func nestedMap(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	nested, _ := m[key].(map[string]any)
	return nested
}

func stringSliceField(m map[string]any, key string) []string {
	if m == nil {
		return nil
	}
	raw, ok := m[key].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		if s, ok := entry.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
