// Command mockllm is a tiny OpenAI-compatible chat completions server used by
// the end-to-end test. On the first LLM turn it asks PicoClaw's exec tool to
// PATCH the Paperclip issue to done via curl; on the next turn it replies with
// a final assistant message. Every request is recorded and exposed on
// GET /requests so the test can inspect the prompt PicoClaw received.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

type recordedRequest struct {
	Time      string          `json:"time"`
	Body      json.RawMessage `json:"body"`
	Mode      string          `json:"mode"`
	ToolCall  string          `json:"toolCall,omitempty"`
	ToolSawIt bool            `json:"toolResultSeen,omitempty"`
}

type server struct {
	mu       sync.Mutex
	requests []recordedRequest
}

func main() {
	addr := os.Getenv("MOCK_LLM_ADDR")
	if addr == "" {
		addr = ":8081"
	}
	s := &server{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	mux.HandleFunc("GET /requests", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"count": len(s.requests), "requests": s.requests})
	})
	mux.HandleFunc("POST /reset", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		s.requests = nil
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /v1/chat/completions", s.handleChat)
	mux.HandleFunc("POST /chat/completions", s.handleChat)

	log.Printf("mock-llm listening on %s", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
}

func (s *server) handleChat(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var req struct {
		Messages []map[string]any `json:"messages"`
		Stream   bool             `json:"stream"`
	}
	_ = json.Unmarshal(raw, &req)
	if len(req.Messages) == 0 {
		// Some probes may send an empty message list; answer benignly.
		writeJSON(w, http.StatusOK, completion("mock-model", "", nil, "stop"))
		return
	}

	hasTool := false
	var toolResultText string
	var userText strings.Builder
	for _, msg := range req.Messages {
		role, _ := msg["role"].(string)
		if role == "tool" {
			hasTool = true
			toolResultText += flattenContent(msg["content"]) + "\n"
		}
		if role == "user" {
			userText.WriteString(flattenContent(msg["content"]))
			userText.WriteString("\n")
		}
	}

	rec := recordedRequest{Time: time.Now().UTC().Format(time.RFC3339Nano), Body: json.RawMessage(raw)}

	if !hasTool {
		cmd, ok := buildDoneCommand(userText.String())
		if ok {
			rec.Mode = "tool_call"
			rec.ToolCall = cmd
			args, _ := json.Marshal(map[string]any{"command": cmd})
			call := map[string]any{
				"id":   "call_e2e_done",
				"type": "function",
				"function": map[string]any{
					"name":      "exec",
					"arguments": string(args),
				},
			}
			s.record(rec)
			writeJSON(w, http.StatusOK, completion("mock-model", "", []any{call}, "tool_calls"))
			return
		}
		rec.Mode = "echo_fallback"
		s.record(rec)
		writeJSON(w, http.StatusOK, completion("mock-model", "PicoClaw mock: no Paperclip task context found in prompt.", nil, "stop"))
		return
	}

	rec.Mode = "final"
	rec.ToolSawIt = strings.TrimSpace(toolResultText) != ""
	s.record(rec)
	writeJSON(w, http.StatusOK, completion("mock-model", "E2E mock LLM: task completed through PicoClaw via paperclip-picoclaw-bridge.", nil, "stop"))
}

func (s *server) record(rec recordedRequest) {
	s.mu.Lock()
	s.requests = append(s.requests, rec)
	s.mu.Unlock()
}

var (
	reAPIURL  = regexp.MustCompile(`(?m)^PAPERCLIP_API_URL=(\S+)\s*$`)
	reAPIKey  = regexp.MustCompile(`(?m)^PAPERCLIP_API_KEY=(\S+)\s*$`)
	reRunID   = regexp.MustCompile(`(?m)^PAPERCLIP_RUN_ID=(\S+)\s*$`)
	reTaskID  = regexp.MustCompile(`(?m)^PAPERCLIP_TASK_ID=(\S+)\s*$`)
	reIssueID = regexp.MustCompile(`(?m)^- issue id:\s*(\S+)\s*$`)
)

func buildDoneCommand(prompt string) (string, bool) {
	apiURL := firstGroup(reAPIURL, prompt)
	apiKey := firstGroup(reAPIKey, prompt)
	runID := firstGroup(reRunID, prompt)
	issueID := firstGroup(reTaskID, prompt)
	if issueID == "" {
		issueID = firstGroup(reIssueID, prompt)
	}
	if apiURL == "" || apiKey == "" || issueID == "" {
		return "", false
	}
	if runID == "" {
		runID = "mock-run"
	}
	apiURL = strings.TrimRight(apiURL, "/")
	comment := "E2E: completed by PicoClaw via paperclip-picoclaw-bridge"
	body := fmt.Sprintf(`{"status":"done","comment":%q}`, comment)
	cmd := fmt.Sprintf(
		`curl -sS -X PATCH -H "Authorization: Bearer %s" -H "X-Paperclip-Run-Id: %s" -H "Content-Type: application/json" "%s/api/issues/%s" -d '%s'`,
		apiKey, runID, apiURL, issueID, body,
	)
	return cmd, true
}

func firstGroup(re *regexp.Regexp, s string) string {
	m := re.FindStringSubmatch(s)
	if len(m) < 2 {
		return ""
	}
	return strings.TrimSpace(m[1])
}

func flattenContent(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var b strings.Builder
		for _, part := range v {
			if m, ok := part.(map[string]any); ok {
				if text, ok := m["text"].(string); ok {
					b.WriteString(text)
				}
			}
		}
		return b.String()
	case nil:
		return ""
	default:
		data, _ := json.Marshal(v)
		return string(data)
	}
}

func completion(model, content string, toolCalls []any, finishReason string) map[string]any {
	message := map[string]any{
		"role":    "assistant",
		"content": content,
	}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}
	return map[string]any{
		"id":      "chatcmpl-mock",
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finishReason,
		}},
		"usage": map[string]any{
			"prompt_tokens":     10,
			"completion_tokens": 5,
			"total_tokens":      15,
		},
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
