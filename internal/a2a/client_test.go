package a2a

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type fakeA2A struct {
	t *testing.T

	mu       sync.Mutex
	methods  []string
	headers  []http.Header
	params   []json.RawMessage
	handlers map[string]func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage)
}

func newFakeA2A(t *testing.T) (*fakeA2A, *httptest.Server) {
	t.Helper()
	f := &fakeA2A{t: t, handlers: map[string]func(http.ResponseWriter, *http.Request, json.RawMessage, json.RawMessage){}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeA2A) on(method string, fn func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[method] = fn
}

func (f *fakeA2A) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == WellKnownPath {
		writeTestJSON(w, map[string]any{
			"name": "PicoClaw", "version": "test",
			"supportedInterfaces": []map[string]any{{
				"url":             "http://" + r.Host + RPCPath,
				"protocolBinding": "JSONRPC",
				"protocolVersion": Version,
			}},
		})
		return
	}
	if r.URL.Path != RPCPath {
		http.NotFound(w, r)
		return
	}
	var req rpcRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.methods = append(f.methods, req.Method)
	f.headers = append(f.headers, r.Header.Clone())
	f.params = append(f.params, req.Params)
	fn := f.handlers[req.Method]
	f.mu.Unlock()
	if fn == nil {
		writeTestRPCError(w, req.ID, CodeMethodNotFound, "method not found")
		return
	}
	fn(w, r, req.ID, req.Params)
}

func writeTestJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeTestRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeTestJSON(w, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func writeTestRPCError(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	writeTestJSON(w, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
}

func writeSSE(w http.ResponseWriter, frames ...any) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	for _, frame := range frames {
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": frame})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func textTask(id, state, text string) *Task {
	t := &Task{ID: id, Status: TaskStatus{State: state}}
	if text != "" {
		t.Artifacts = []Artifact{{ArtifactID: "artifact-" + id, Parts: []Part{TextPart(text)}}}
	}
	return t
}

func TestCardAndHeaders(t *testing.T) {
	f, srv := newFakeA2A(t)
	client := NewClient(srv.URL, "secret-token", srv.Client())

	card, err := client.Card(context.Background())
	if err != nil {
		t.Fatalf("Card: %v", err)
	}
	if card.Name != "PicoClaw" {
		t.Fatalf("card name = %q", card.Name)
	}
	if err := client.Check(context.Background()); err != nil {
		t.Fatalf("Check: %v", err)
	}

	f.on("ListTasks", func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage) {
		writeTestRPCResult(w, id, map[string]any{"tasks": []any{}})
	})
	if err := client.Call(context.Background(), "ListTasks", map[string]any{}, nil); err != nil {
		t.Fatalf("Call: %v", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	found := false
	for i, method := range f.methods {
		if method != "ListTasks" {
			continue
		}
		found = true
		h := f.headers[i]
		if got := h.Get(VersionHeader); got != Version {
			t.Fatalf("A2A-Version = %q, want %q", got, Version)
		}
		if got := h.Get("Authorization"); got != "Bearer secret-token" {
			t.Fatalf("Authorization = %q", got)
		}
	}
	if !found {
		t.Fatalf("ListTasks request not recorded: %v", f.methods)
	}
}

func TestRunStreamsToCompletion(t *testing.T) {
	f, srv := newFakeA2A(t)
	client := NewClient(srv.URL, "tok", srv.Client())

	f.on("SendMessage", func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage) {
		var p SendParams
		_ = json.Unmarshal(params, &p)
		if !p.Configuration.ReturnImmediately {
			t.Errorf("SendMessage did not request returnImmediately")
		}
		if p.Message.MessageID != "run-1" || p.Message.ContextID != "ctx-1" {
			t.Errorf("unexpected message ids: %+v", p.Message)
		}
		if p.Message.Text() != "hello picoclaw" {
			t.Errorf("unexpected text: %q", p.Message.Text())
		}
		writeTestRPCResult(w, id, map[string]any{"task": textTask("task-1", StateSubmitted, "")})
	})
	f.on("SubscribeToTask", func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage) {
		var p struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(params, &p)
		if p.ID != "task-1" {
			t.Errorf("subscribe id = %q", p.ID)
		}
		writeSSE(w,
			map[string]any{"statusUpdate": map[string]any{
				"taskId": "task-1", "contextId": "ctx-1",
				"status": map[string]any{"state": StateWorking},
			}},
			map[string]any{"artifactUpdate": map[string]any{
				"taskId": "task-1", "contextId": "ctx-1", "append": false,
				"artifact": map[string]any{"artifactId": "a1", "parts": []any{map[string]any{"text": "hel"}}},
			}},
			map[string]any{"artifactUpdate": map[string]any{
				"taskId": "task-1", "contextId": "ctx-1", "append": true, "lastChunk": true,
				"artifact": map[string]any{"artifactId": "a1", "parts": []any{map[string]any{"text": "lo!"}}},
			}},
			map[string]any{"task": textTask("task-1", StateCompleted, "hello!")},
		)
	})

	var states []string
	res, err := client.Run(context.Background(), RunRequest{
		ContextID: "ctx-1",
		MessageID: "run-1",
		Text:      "hello picoclaw",
		OnState:   func(s string) { states = append(states, s) },
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.TaskID != "task-1" || res.State != StateCompleted || res.Text != "hello!" {
		t.Fatalf("unexpected result: %+v", res)
	}
	want := []string{StateSubmitted, StateWorking, StateCompleted}
	if len(states) != len(want) {
		t.Fatalf("states = %v, want %v", states, want)
	}
	for i := range want {
		if states[i] != want[i] {
			t.Fatalf("states = %v, want %v", states, want)
		}
	}
}

func TestRunImmediateCompletionSkipsSubscribe(t *testing.T) {
	f, srv := newFakeA2A(t)
	client := NewClient(srv.URL, "", srv.Client())
	f.on("SendMessage", func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage) {
		writeTestRPCResult(w, id, map[string]any{"task": textTask("task-1", StateCompleted, "done already")})
	})

	res, err := client.Run(context.Background(), RunRequest{ContextID: "c", MessageID: "m", Text: "x"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Text != "done already" {
		t.Fatalf("text = %q", res.Text)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.methods {
		if m == "SubscribeToTask" {
			t.Fatalf("SubscribeToTask should not be called for terminal task")
		}
	}
}

func TestRunSubscribeTerminalFallbackToGetTask(t *testing.T) {
	f, srv := newFakeA2A(t)
	client := NewClient(srv.URL, "", srv.Client())
	f.on("SendMessage", func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage) {
		writeTestRPCResult(w, id, map[string]any{"task": textTask("task-1", StateWorking, "")})
	})
	f.on("SubscribeToTask", func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage) {
		writeTestRPCError(w, id, CodeUnsupportedOp, "task is already in a terminal state")
	})
	f.on("GetTask", func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage) {
		writeTestRPCResult(w, id, textTask("task-1", StateCompleted, "final"))
	})

	res, err := client.Run(context.Background(), RunRequest{ContextID: "c", MessageID: "m", Text: "x"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Text != "final" || res.State != StateCompleted {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestRunSubscribeMethodNotFoundPolls(t *testing.T) {
	f, srv := newFakeA2A(t)
	client := NewClient(srv.URL, "", srv.Client())
	f.on("SendMessage", func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage) {
		writeTestRPCResult(w, id, map[string]any{"task": textTask("task-1", StateWorking, "")})
	})
	f.on("SubscribeToTask", func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage) {
		writeTestRPCError(w, id, CodeMethodNotFound, "method not found")
	})
	var calls int
	f.on("GetTask", func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage) {
		f.mu.Lock()
		calls++
		n := calls
		f.mu.Unlock()
		if n < 2 {
			writeTestRPCResult(w, id, textTask("task-1", StateWorking, ""))
			return
		}
		writeTestRPCResult(w, id, textTask("task-1", StateCompleted, "polled"))
	})

	res, err := client.Run(context.Background(), RunRequest{ContextID: "c", MessageID: "m", Text: "x"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Text != "polled" {
		t.Fatalf("text = %q", res.Text)
	}
}

func TestRunFailedTaskReturnsTaskStateError(t *testing.T) {
	f, srv := newFakeA2A(t)
	client := NewClient(srv.URL, "", srv.Client())
	f.on("SendMessage", func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage) {
		failed := textTask("task-1", StateFailed, "")
		failed.Status.Message = &Message{MessageID: "x", Role: RoleAgent, Parts: []Part{TextPart("model unavailable")}}
		writeTestRPCResult(w, id, map[string]any{"task": failed})
	})

	_, err := client.Run(context.Background(), RunRequest{ContextID: "c", MessageID: "m", Text: "x"})
	var stateErr *TaskStateError
	if !errors.As(err, &stateErr) {
		t.Fatalf("err = %v, want TaskStateError", err)
	}
	if stateErr.State != StateFailed || !strings.Contains(stateErr.Error(), "model unavailable") {
		t.Fatalf("unexpected state error: %+v", stateErr)
	}
}

func TestRunCancellationCancelsRemoteTask(t *testing.T) {
	f, srv := newFakeA2A(t)
	client := NewClient(srv.URL, "", srv.Client())
	subscribed := make(chan struct{})
	f.on("SendMessage", func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage) {
		writeTestRPCResult(w, id, map[string]any{"task": textTask("task-1", StateWorking, "")})
	})
	f.on("SubscribeToTask", func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"statusUpdate": map[string]any{
			"taskId": "task-1", "contextId": "c", "status": map[string]any{"state": StateWorking},
		}}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		close(subscribed)
		<-r.Context().Done()
	})
	canceledCh := make(chan string, 1)
	f.on("CancelTask", func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage) {
		var p struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(params, &p)
		canceledCh <- p.ID
		writeTestRPCResult(w, id, textTask("task-1", StateCanceled, ""))
	})

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-subscribed
		cancel()
	}()
	_, err := client.Run(ctx, RunRequest{ContextID: "c", MessageID: "m", Text: "x"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	select {
	case id := <-canceledCh:
		if id != "task-1" {
			t.Fatalf("canceled task id = %q", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("CancelTask was not called")
	}
}

func TestContextBusyErrorIsRPCError(t *testing.T) {
	f, srv := newFakeA2A(t)
	client := NewClient(srv.URL, "", srv.Client())
	f.on("SendMessage", func(w http.ResponseWriter, r *http.Request, id json.RawMessage, params json.RawMessage) {
		writeTestRPCError(w, id, CodeContextBusy, "a task is already running in this context")
	})
	_, err := client.Run(context.Background(), RunRequest{ContextID: "c", MessageID: "m", Text: "x"})
	if !IsRPCCode(err, CodeContextBusy) {
		t.Fatalf("err = %v, want context busy RPC error", err)
	}
}

func TestParseSSEHandlesKeepaliveAndMultilineData(t *testing.T) {
	input := strings.Join([]string{
		": keepalive",
		"",
		"data: {\"jsonrpc\":\"2.0\",\"id\":1,",
		"data: \"result\":{\"task\":{\"id\":\"t1\",\"status\":{\"state\":\"TASK_STATE_COMPLETED\"}}}}",
		"",
		"",
	}, "\n")
	var frames []*StreamResult
	err := parseSSE(strings.NewReader(input), func(r *StreamResult) bool {
		frames = append(frames, r)
		return true
	})
	if err != nil {
		t.Fatalf("parseSSE: %v", err)
	}
	if len(frames) != 1 || frames[0].Task == nil || frames[0].Task.ID != "t1" {
		t.Fatalf("unexpected frames: %+v", frames)
	}
}
