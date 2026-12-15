// Package bridge wires Paperclip's HTTP agent adapter to PicoClaw's A2A channel.
package bridge

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/afjcjsbx/paperclip-picoclaw-bridge/internal/a2a"
	"github.com/afjcjsbx/paperclip-picoclaw-bridge/internal/config"
)

const (
	maxWakeBodyBytes = 4 << 20
	maxWaitDefault   = 15 * time.Minute
)

// TaskRunner is the PicoClaw task execution surface the bridge needs.
type TaskRunner interface {
	Run(ctx context.Context, req a2a.RunRequest) (a2a.RunResult, error)
	Check(ctx context.Context) error
}

// AgentInfoFetcher resolves agent identity from Paperclip. Overridable in tests.
type AgentInfoFetcher func(ctx context.Context, apiURL, apiKey string, client *http.Client) (*AgentInfo, error)

// Server is the bridge HTTP server.
type Server struct {
	cfg            config.Config
	runner         TaskRunner
	logger         *slog.Logger
	httpClient     *http.Client
	fetchAgentInfo AgentInfoFetcher
	mcpRuntime     *runtimeMCPRegistry
}

// NewServer creates a bridge server. When logger is nil, slog.Default() is used.
func NewServer(cfg config.Config, runner TaskRunner, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		cfg:            cfg,
		runner:         runner,
		logger:         logger,
		httpClient:     &http.Client{},
		fetchAgentInfo: FetchAgentInfo,
		mcpRuntime:     newRuntimeMCPRegistry(),
	}
}

// Handler returns the HTTP handler serving the bridge endpoints.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /health", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	mux.HandleFunc("POST /wake", s.requireAuth(s.handleWake))
	mux.HandleFunc("POST /v1/wake", s.requireAuth(s.handleWake))
	// Paperclip's http adapter environment probe sends HEAD to the configured
	// endpoint and expects 2xx (or 405/501) to consider the agent healthy.
	mux.HandleFunc("HEAD /wake", s.handleProbe)
	mux.HandleFunc("HEAD /v1/wake", s.handleProbe)
	// Stable MCP endpoint configured once in PicoClaw (for example as the
	// "paperclip" server). It exposes Paperclip's run-scoped runtime tools
	// while a /wake request is executing.
	mux.HandleFunc("POST /mcp/paperclip", s.requireMCPAuth(s.handleMCPPost))
	mux.HandleFunc("GET /mcp/paperclip", s.requireMCPAuth(s.handleMCPNotAllowed))
	mux.HandleFunc("DELETE /mcp/paperclip", s.requireMCPAuth(s.handleMCPNotAllowed))
	mux.HandleFunc("GET /", s.handleInfo)
	return mux
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.AuthToken == "" {
			next(w, r)
			return
		}
		token := bearerToken(r.Header.Get("Authorization"))
		if token == "" {
			token = strings.TrimSpace(r.Header.Get("X-Bridge-Token"))
		}
		if !constantTimeTokenMatch(token, s.cfg.AuthToken) {
			s.logger.Warn("rejected unauthorized bridge request", "remote", r.RemoteAddr, "path", r.URL.Path)
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"ok":    false,
				"error": "unauthorized",
			})
			return
		}
		next(w, r)
	}
}

// requireMCPAuth protects the PicoClaw-facing MCP endpoint with the static
// BRIDGE_MCP_TOKEN (falling back to BRIDGE_AUTH_TOKEN when it is not set).
func (s *Server) requireMCPAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		expected := s.cfg.MCPToken
		if expected == "" {
			expected = s.cfg.AuthToken
		}
		if expected == "" {
			next(w, r)
			return
		}
		token := bearerToken(r.Header.Get("Authorization"))
		if !constantTimeTokenMatch(token, expected) {
			s.logger.Warn("rejected unauthorized MCP request", "remote", r.RemoteAddr, "path", r.URL.Path)
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"ok":    false,
				"error": "unauthorized",
			})
			return
		}
		next(w, r)
	}
}

func constantTimeTokenMatch(got, want string) bool {
	if want == "" || len(got) != len(want) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func bearerToken(header string) string {
	trimmed := strings.TrimSpace(header)
	if len(trimmed) < 7 || !strings.EqualFold(trimmed[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(trimmed[7:])
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *Server) handleProbe(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if err := s.runner.Check(ctx); err != nil {
		s.logger.Warn("readiness check failed", "error", err.Error())
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status": "unavailable",
			"error":  "picoclaw A2A endpoint is not reachable: " + err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "ok",
		"picoclaw_a2a":       "reachable",
		"session_strategy":   string(s.cfg.SessionStrategy),
		"paperclip_api_base": s.cfg.PaperclipAPIURL,
		"runtime_mcp_active": s.mcpRuntime.Len(),
	})
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": "paperclip-picoclaw-bridge",
		"endpoints": map[string]string{
			"wake":   "POST /wake",
			"mcp":    "POST /mcp/paperclip",
			"health": "GET /healthz",
			"ready":  "GET /readyz",
		},
	})
}

type wakeResponse struct {
	OK         bool   `json:"ok"`
	RunID      string `json:"runId"`
	AgentID    string `json:"agentId"`
	ContextID  string `json:"contextId"`
	TaskID     string `json:"taskId,omitempty"`
	State      string `json:"state,omitempty"`
	Output     string `json:"output,omitempty"`
	DurationMS int64  `json:"durationMs"`
}

type errorResponse struct {
	OK         bool   `json:"ok"`
	Error      string `json:"error"`
	Code       string `json:"code,omitempty"`
	RunID      string `json:"runId,omitempty"`
	ContextID  string `json:"contextId,omitempty"`
	TaskID     string `json:"taskId,omitempty"`
	State      string `json:"state,omitempty"`
	DurationMS int64  `json:"durationMs,omitempty"`
}

func (s *Server) handleWake(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWakeBodyBytes))
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, errorResponse{OK: false, Error: "request body too large or unreadable", Code: "body_too_large"})
		return
	}

	wake, err := parseWakeRequest(body, r.Header.Get("X-Paperclip-Run-Id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{OK: false, Error: err.Error(), Code: "invalid_request"})
		return
	}

	apiKey := strings.TrimSpace(r.Header.Get("X-Paperclip-Api-Key"))
	if apiKey == "" {
		apiKey = s.cfg.PaperclipAPIKey
	}
	if apiKey == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{
			OK:    false,
			Error: "no Paperclip agent API key available: set PAPERCLIP_API_KEY on the bridge or send X-Paperclip-Api-Key from the agent adapter headers",
			Code:  "missing_paperclip_api_key",
			RunID: wake.RunID,
		})
		return
	}

	apiURL := strings.TrimRight(strings.TrimSpace(r.Header.Get("X-Paperclip-Api-Url")), "/")
	if apiURL == "" {
		apiURL = s.cfg.PaperclipAPIURL
	}

	var agent *AgentInfo
	if s.fetchAgentInfo != nil {
		infoCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		agent, err = s.fetchAgentInfo(infoCtx, apiURL, apiKey, s.httpClient)
		cancel()
		if err != nil {
			s.logger.Warn("could not resolve Paperclip agent info; continuing with wake payload",
				"runId", wake.RunID, "agentId", wake.AgentID, "error", err.Error())
			agent = nil
		} else if wake.CompanyID == "" && agent != nil {
			wake.CompanyID = agent.CompanyID
		}
	}

	contextID := SessionContextID(s.cfg.SessionStrategy, s.cfg.SessionKey, wake)
	runtimeMCP := wake.runtimeMCPInfo()
	if runtimeMCP != nil {
		// Paperclip's runtime MCP URLs use PAPERCLIP_PUBLIC_URL (often
		// localhost:3100), while the bridge may run in another container. Point
		// loopback URLs at the Paperclip API base reachable from the bridge.
		rewriteRuntimeMCPForBridge(runtimeMCP, apiURL)
		// Publish the run-scoped Paperclip runtime MCP credentials for the
		// duration of this wake so PicoClaw's static MCP server can resolve them.
		unregister := s.mcpRuntime.Register(runtimeMCP)
		defer unregister()
	}
	prompt := BuildPrompt(PromptInput{
		Wake:          wake,
		Agent:         agent,
		APIURL:        apiURL,
		APIKey:        apiKey,
		ContextPretty: FormatContextJSON(wake.Context),
		RuntimeMCP:    runtimeMCP != nil && (runtimeMCP.hasRuntimeTools() || runtimeMCP.hasServers()),
	})

	logger := s.logger.With(
		"runId", wake.RunID,
		"agentId", wake.AgentID,
		"issueId", wake.IssueID,
		"contextId", contextID,
	)
	logger.Info("wake received",
		"wakeReason", wake.WakeReason,
		"promptBytes", len(prompt),
		"sessionStrategy", string(s.cfg.SessionStrategy),
		"runtimeTools", wake.RuntimeTools != nil,
		"runtimeMcpServers", len(wake.RuntimeMCPServers),
	)

	ctx := r.Context()
	var cancel context.CancelFunc
	if s.cfg.MaxWait > 0 {
		ctx, cancel = context.WithTimeout(ctx, s.cfg.MaxWait)
		defer cancel()
	}

	onState := func(state string) {
		logger.Debug("picoclaw task state", "state", state)
	}
	result, runErr := s.runner.Run(ctx, a2a.RunRequest{
		ContextID: contextID,
		MessageID: wake.RunID,
		Text:      prompt,
		OnState:   onState,
	})
	duration := time.Since(start)
	if runErr != nil {
		s.writeRunError(w, r, logger, wake, contextID, result, runErr, duration)
		return
	}

	if wake.ConversationMode && strings.TrimSpace(result.Text) != "" && wake.IssueID != "" {
		commentCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		commentErr := s.postIssueComment(commentCtx, apiURL, apiKey, wake.IssueID, wake.RunID, result.Text)
		cancel()
		if commentErr != nil {
			logger.Error("could not post PicoClaw reply to the Paperclip conversation",
				"durationMs", duration.Milliseconds(),
				"error", commentErr.Error(),
			)
			writeJSON(w, http.StatusBadGateway, errorResponse{
				OK:         false,
				Error:      "could not post reply to Paperclip conversation: " + commentErr.Error(),
				Code:       "paperclip_comment_failed",
				RunID:      wake.RunID,
				ContextID:  contextID,
				TaskID:     result.TaskID,
				State:      result.State,
				DurationMS: duration.Milliseconds(),
			})
			return
		}
		logger.Info("posted PicoClaw reply to Paperclip conversation", "issueId", wake.IssueID, "chars", len(result.Text))
	}

	logger.Info("wake completed",
		"taskId", result.TaskID,
		"state", result.State,
		"durationMs", duration.Milliseconds(),
		"outputBytes", len(result.Text),
	)
	writeJSON(w, http.StatusOK, wakeResponse{
		OK:         true,
		RunID:      wake.RunID,
		AgentID:    wake.AgentID,
		ContextID:  contextID,
		TaskID:     result.TaskID,
		State:      result.State,
		Output:     result.Text,
		DurationMS: duration.Milliseconds(),
	})
}

// postIssueComment posts the agent reply as a comment on the Paperclip issue.
// Paperclip's Agent Chat settlement requires a comment authored by the agent
// and attributed to the current run (createdByRunId = X-Paperclip-Run-Id).
func (s *Server) postIssueComment(ctx context.Context, apiURL, apiKey, issueID, runID, body string) error {
	endpoint := strings.TrimRight(apiURL, "/") + "/api/issues/" + url.PathEscape(issueID) + "/comments"
	payload, err := json.Marshal(map[string]any{"body": body})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("X-Paperclip-Run-Id", runID)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode/100 != 2 {
		return errors.New("HTTP " + http.StatusText(resp.StatusCode) + ": " + truncate(strings.TrimSpace(string(respBody)), 300))
	}
	return nil
}

func (s *Server) writeRunError(
	w http.ResponseWriter,
	r *http.Request,
	logger *slog.Logger,
	wake WakeRequest,
	contextID string,
	result a2a.RunResult,
	err error,
	duration time.Duration,
) {
	status := http.StatusBadGateway
	code := "picoclaw_error"
	errMsg := err.Error()

	var stateErr *a2a.TaskStateError
	var rpcErr *a2a.RPCError
	switch {
	case errors.Is(err, context.Canceled) && r.Context().Err() != nil:
		status = 499
		code = "client_closed"
		errMsg = "request canceled by client"
		logger.Info("wake canceled: Paperclip closed the request", "durationMs", duration.Milliseconds())
	case errors.Is(err, context.DeadlineExceeded):
		status = http.StatusGatewayTimeout
		code = "timeout"
		errMsg = "timed out waiting for PicoClaw"
		logger.Warn("wake timed out", "durationMs", duration.Milliseconds(), "error", err.Error())
	case errors.As(err, &stateErr):
		status = http.StatusBadGateway
		code = "picoclaw_task_failed"
		logger.Warn("picoclaw task failed",
			"taskId", stateErr.TaskID,
			"state", stateErr.State,
			"durationMs", duration.Milliseconds(),
			"error", err.Error(),
		)
	case errors.As(err, &rpcErr) && rpcErr.Code == a2a.CodeContextBusy:
		status = http.StatusConflict
		code = "context_busy"
		logger.Warn("picoclaw context busy", "durationMs", duration.Milliseconds(), "error", err.Error())
	default:
		logger.Warn("wake failed", "durationMs", duration.Milliseconds(), "error", err.Error())
	}

	writeJSON(w, status, errorResponse{
		OK:         false,
		Error:      errMsg,
		Code:       code,
		RunID:      wake.RunID,
		ContextID:  contextID,
		TaskID:     result.TaskID,
		State:      result.State,
		DurationMS: duration.Milliseconds(),
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
