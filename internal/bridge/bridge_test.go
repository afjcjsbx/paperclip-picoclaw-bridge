package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/afjcjsbx/paperclip-picoclaw-bridge/internal/a2a"
	"github.com/afjcjsbx/paperclip-picoclaw-bridge/internal/config"
)

type fakeRunner struct {
	mu       sync.Mutex
	calls    []a2a.RunRequest
	result   a2a.RunResult
	err      error
	checkErr error
	runFn    func(ctx context.Context, req a2a.RunRequest) (a2a.RunResult, error)
}

func (f *fakeRunner) Run(ctx context.Context, req a2a.RunRequest) (a2a.RunResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	fn := f.runFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return f.result, f.err
}

func (f *fakeRunner) Check(context.Context) error { return f.checkErr }

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testConfig() config.Config {
	return config.Config{
		Addr:            ":0",
		AuthToken:       "bridge-secret",
		PaperclipAPIURL: "http://paperclip:3100",
		PaperclipAPIKey: "",
		PicoclawA2AURL:  "http://picoclaw:9900",
		SessionStrategy: config.SessionIssue,
		SessionKey:      "paperclip",
	}
}

func paperclipBody(runID, agentID, issueID string) []byte {
	body := map[string]any{
		"agentId": agentID,
		"runId":   runID,
		"context": map[string]any{
			"issueId":    issueID,
			"wakeReason": "issue_assigned",
			"paperclipWake": map[string]any{
				"issue": map[string]any{"id": issueID, "title": "Fix the bridge"},
			},
		},
		"connectionInstructions": nil,
	}
	data, _ := json.Marshal(body)
	return data
}

func newTestServer(t *testing.T, cfg config.Config, runner TaskRunner) *Server {
	t.Helper()
	s := NewServer(cfg, runner, quietLogger())
	s.fetchAgentInfo = func(ctx context.Context, apiURL, apiKey string, client *http.Client) (*AgentInfo, error) {
		return &AgentInfo{ID: "agent-1", Name: "Pico Employee", Role: "engineer", CompanyID: "company-1"}, nil
	}
	return s
}

func TestWakeForwardsPromptAndAuth(t *testing.T) {
	runner := &fakeRunner{result: a2a.RunResult{TaskID: "task-1", State: a2a.StateCompleted, Text: "all done"}}
	cfg := testConfig()
	s := newTestServer(t, cfg, runner)
	req := httptest.NewRequest(http.MethodPost, "/wake", bytes.NewReader(paperclipBody("run-42", "agent-1", "issue-7")))
	req.Header.Set("Authorization", "Bearer bridge-secret")
	req.Header.Set("X-Paperclip-Api-Key", "pc-agent-key")
	req.Header.Set("X-Paperclip-Run-Id", "run-42")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp wakeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.OK || resp.RunID != "run-42" || resp.TaskID != "task-1" || resp.Output != "all done" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.ContextID != "pc-agent-1-issue-issue-7" {
		t.Fatalf("contextId = %q", resp.ContextID)
	}

	runner.mu.Lock()
	defer runner.mu.Unlock()
	if len(runner.calls) != 1 {
		t.Fatalf("runner calls = %d", len(runner.calls))
	}
	call := runner.calls[0]
	if call.ContextID != "pc-agent-1-issue-issue-7" || call.MessageID != "run-42" {
		t.Fatalf("unexpected run request ids: %+v", call)
	}
	for _, want := range []string{
		"PAPERCLIP_API_URL=http://paperclip:3100",
		"PAPERCLIP_API_KEY=pc-agent-key",
		"PAPERCLIP_AGENT_ID=agent-1",
		"PAPERCLIP_COMPANY_ID=company-1",
		"PAPERCLIP_RUN_ID=run-42",
		"PAPERCLIP_TASK_ID=issue-7",
		"Fix the bridge",
		"Pico Employee",
		"POST /api/issues/{issueId}/checkout",
	} {
		if !strings.Contains(call.Text, want) {
			t.Errorf("prompt missing %q\n---\n%s", want, call.Text)
		}
	}
	if strings.Contains(call.Text, "paperclipRuntimeTools") {
		t.Errorf("prompt must not include runtime tool credentials")
	}
}

func TestWakeConversationPostsReplyAsComment(t *testing.T) {
	type capturedComment struct {
		path string
		auth string
		run  string
		body map[string]any
	}
	captured := make(chan capturedComment, 2)
	fakePaperclip := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/api/issues/") {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		captured <- capturedComment{
			path: r.URL.Path,
			auth: r.Header.Get("Authorization"),
			run:  r.Header.Get("X-Paperclip-Run-Id"),
			body: body,
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"comment-1"}`))
	}))
	defer fakePaperclip.Close()

	runner := &fakeRunner{result: a2a.RunResult{TaskID: "task-1", State: a2a.StateCompleted, Text: "Ciao! Sono PicoClaw."}}
	cfg := testConfig()
	cfg.PaperclipAPIURL = fakePaperclip.URL
	s := NewServer(cfg, runner, quietLogger())
	s.fetchAgentInfo = func(ctx context.Context, apiURL, apiKey string, client *http.Client) (*AgentInfo, error) {
		return &AgentInfo{ID: "agent-1", Name: "PicoClaw RPi", CompanyID: "company-1"}, nil
	}

	body := map[string]any{
		"agentId": "agent-1",
		"runId":   "run-chat-1",
		"context": map[string]any{
			"issueId":          "chat-issue-1",
			"conversationMode": true,
			"wakeReason":       "issue_commented",
			"paperclipWakeComment": map[string]any{
				"body": "ciao pico!", "authorType": "user",
			},
		},
	}
	data, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/wake", bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer bridge-secret")
	req.Header.Set("X-Paperclip-Api-Key", "pc-key")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	select {
	case c := <-captured:
		if c.path != "/api/issues/chat-issue-1/comments" {
			t.Fatalf("comment path = %q", c.path)
		}
		if c.auth != "Bearer pc-key" || c.run != "run-chat-1" {
			t.Fatalf("comment headers = auth %q run %q", c.auth, c.run)
		}
		if c.body["body"] != "Ciao! Sono PicoClaw." {
			t.Fatalf("comment body = %v", c.body["body"])
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("no comment posted to fake Paperclip")
	}

	runner.mu.Lock()
	defer runner.mu.Unlock()
	if !strings.Contains(runner.calls[0].Text, "ciao pico!") {
		t.Fatalf("conversation prompt missing user message:\n%s", runner.calls[0].Text)
	}
	if strings.Contains(runner.calls[0].Text, "POST /api/issues/{issueId}/checkout") {
		t.Fatalf("conversation prompt should not include issue workflow")
	}
}

func TestWakeTaskModeDoesNotPostComment(t *testing.T) {
	called := false
	fakePaperclip := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusCreated)
	}))
	defer fakePaperclip.Close()

	runner := &fakeRunner{result: a2a.RunResult{TaskID: "t", State: a2a.StateCompleted, Text: "task summary"}}
	cfg := testConfig()
	cfg.PaperclipAPIURL = fakePaperclip.URL
	s := newTestServer(t, cfg, runner)
	req := httptest.NewRequest(http.MethodPost, "/wake", bytes.NewReader(paperclipBody("run-1", "agent-1", "issue-1")))
	req.Header.Set("Authorization", "Bearer bridge-secret")
	req.Header.Set("X-Paperclip-Api-Key", "k")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if called {
		t.Fatalf("task-mode wake must not post the final reply as a comment")
	}
}

func TestWakeUsesDefaultAPIKeyFromConfig(t *testing.T) {
	runner := &fakeRunner{result: a2a.RunResult{TaskID: "t", State: a2a.StateCompleted}}
	cfg := testConfig()
	cfg.PaperclipAPIKey = "env-agent-key"
	s := newTestServer(t, cfg, runner)
	req := httptest.NewRequest(http.MethodPost, "/wake", bytes.NewReader(paperclipBody("run-1", "agent-1", "issue-1")))
	req.Header.Set("Authorization", "Bearer bridge-secret")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	runner.mu.Lock()
	defer runner.mu.Unlock()
	if !strings.Contains(runner.calls[0].Text, "PAPERCLIP_API_KEY=env-agent-key") {
		t.Fatalf("prompt did not use configured API key")
	}
}

func TestWakeRequiresAuthToken(t *testing.T) {
	runner := &fakeRunner{}
	s := newTestServer(t, testConfig(), runner)
	req := httptest.NewRequest(http.MethodPost, "/wake", bytes.NewReader(paperclipBody("run-1", "agent-1", "issue-1")))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("runner should not be called on unauthorized request")
	}

	// X-Bridge-Token is accepted too.
	runner.result = a2a.RunResult{State: a2a.StateCompleted}
	cfg := testConfig()
	cfg.PaperclipAPIKey = "k"
	s = NewServer(cfg, runner, quietLogger())
	s.fetchAgentInfo = nil
	req = httptest.NewRequest(http.MethodPost, "/wake", bytes.NewReader(paperclipBody("run-1", "agent-1", "issue-1")))
	req.Header.Set("X-Bridge-Token", "bridge-secret")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestWakeValidationErrors(t *testing.T) {
	cfg := testConfig()
	runner := &fakeRunner{}
	s := newTestServer(t, cfg, runner)

	cases := []struct {
		name     string
		body     string
		headers  map[string]string
		wantCode int
	}{
		{"bad json", "{", map[string]string{"Authorization": "Bearer bridge-secret", "X-Paperclip-Api-Key": "k"}, http.StatusBadRequest},
		{"missing run id", `{"agentId":"a"}`, map[string]string{"Authorization": "Bearer bridge-secret", "X-Paperclip-Api-Key": "k"}, http.StatusBadRequest},
		{"missing agent id", `{"runId":"r"}`, map[string]string{"Authorization": "Bearer bridge-secret", "X-Paperclip-Api-Key": "k"}, http.StatusBadRequest},
		{"missing api key", `{"runId":"r","agentId":"a"}`, map[string]string{"Authorization": "Bearer bridge-secret"}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/wake", strings.NewReader(tc.body))
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d, body=%s", rec.Code, tc.wantCode, rec.Body.String())
			}
		})
	}
}

func TestWakeErrorMapping(t *testing.T) {
	cfg := testConfig()
	cases := []struct {
		name       string
		runErr     error
		wantStatus int
		wantCode   string
	}{
		{"task failed", &a2a.TaskStateError{TaskID: "t1", State: a2a.StateFailed, Message: "boom"}, http.StatusBadGateway, "picoclaw_task_failed"},
		{"context busy", &a2a.RPCError{Code: a2a.CodeContextBusy, Message: "busy"}, http.StatusConflict, "context_busy"},
		{"deadline", context.DeadlineExceeded, http.StatusGatewayTimeout, "timeout"},
		{"generic", errors.New("connection refused"), http.StatusBadGateway, "picoclaw_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRunner{err: tc.runErr}
			s := newTestServer(t, cfg, runner)
			req := httptest.NewRequest(http.MethodPost, "/wake", bytes.NewReader(paperclipBody("run-1", "agent-1", "issue-1")))
			req.Header.Set("Authorization", "Bearer bridge-secret")
			req.Header.Set("X-Paperclip-Api-Key", "k")
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			var resp errorResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q", resp.Code, tc.wantCode)
			}
		})
	}
}

func TestWakeClientCancellation(t *testing.T) {
	runner := &fakeRunner{runFn: func(ctx context.Context, req a2a.RunRequest) (a2a.RunResult, error) {
		<-ctx.Done()
		return a2a.RunResult{}, ctx.Err()
	}}
	s := newTestServer(t, testConfig(), runner)
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/wake", bytes.NewReader(paperclipBody("run-1", "agent-1", "issue-1"))).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer bridge-secret")
	req.Header.Set("X-Paperclip-Api-Key", "k")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		s.Handler().ServeHTTP(rec, req)
		close(done)
	}()
	cancel()
	<-done
	if rec.Code != 499 {
		t.Fatalf("status = %d, want 499, body=%s", rec.Code, rec.Body.String())
	}
}

func TestHeadProbeAccepted(t *testing.T) {
	runner := &fakeRunner{}
	s := newTestServer(t, testConfig(), runner)
	for _, path := range []string{"/wake", "/v1/wake"} {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodHead, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("HEAD %s = %d, want 200", path, rec.Code)
		}
	}
}

func TestHealthAndReady(t *testing.T) {
	runner := &fakeRunner{}
	s := newTestServer(t, testConfig(), runner)
	mux := s.Handler()

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("readyz = %d", rec.Code)
	}

	runner.checkErr = errors.New("down")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz unavailable = %d", rec.Code)
	}
}

func TestWakeUsesPerRequestAPIURL(t *testing.T) {
	runner := &fakeRunner{result: a2a.RunResult{State: a2a.StateCompleted}}
	s := newTestServer(t, testConfig(), runner)
	req := httptest.NewRequest(http.MethodPost, "/wake", bytes.NewReader(paperclipBody("run-1", "agent-1", "issue-1")))
	req.Header.Set("Authorization", "Bearer bridge-secret")
	req.Header.Set("X-Paperclip-Api-Key", "k")
	req.Header.Set("X-Paperclip-Api-Url", "http://paperclip:3100/")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	runner.mu.Lock()
	defer runner.mu.Unlock()
	if !strings.Contains(runner.calls[0].Text, "PAPERCLIP_API_URL=http://paperclip:3100\n") {
		t.Fatalf("prompt missing overridden API URL")
	}
}
