package a2a

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	maxResponseBytes = 4 << 20 // matches PicoClaw's stream folding budget with headroom
	maxErrorSnippet  = 512
)

// HTTPError is a non-2xx response from the A2A endpoint.
type HTTPError struct {
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("a2a: http %d", e.StatusCode)
	}
	return fmt.Sprintf("a2a: http %d: %s", e.StatusCode, e.Body)
}

// Client talks A2A 1.0 JSON-RPC to one PicoClaw A2A channel. Safe for concurrent use.
type Client struct {
	BaseURL string // e.g. http://picoclaw:9900 or http://picoclaw:9900/a2a
	Token   string // optional bearer token
	HTTP    *http.Client

	endpointOnce sync.Once
	endpoint     string
	nextID       atomic.Int64
}

// NewClient creates an A2A client. When httpClient is nil, http.DefaultClient is used.
func NewClient(baseURL, token string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   token,
		HTTP:    httpClient,
	}
}

// rpcURL resolves the JSON-RPC endpoint once. A URL that already has a path is
// used as-is; otherwise the client checks the Agent Card for a same-origin
// JSON-RPC interface URL and falls back to <base>/a2a.
func (c *Client) rpcURL(ctx context.Context) string {
	c.endpointOnce.Do(func() {
		c.endpoint = c.BaseURL + RPCPath
		parsedBase, err := url.Parse(c.BaseURL)
		if err != nil {
			return
		}
		if parsedBase.Path != "" && parsedBase.Path != "/" {
			c.endpoint = strings.TrimRight(c.BaseURL, "/")
			return
		}
		card, err := c.Card(ctx)
		if err != nil {
			return
		}
		for _, iface := range card.SupportedInterfaces {
			u, err := url.Parse(iface.URL)
			if err != nil || iface.ProtocolBinding != "JSONRPC" {
				continue
			}
			if u.Scheme == parsedBase.Scheme && u.Host == parsedBase.Host {
				c.endpoint = u.String()
				break
			}
		}
	})
	return c.endpoint
}

// Card fetches the public Agent Card.
func (c *Client) Card(ctx context.Context) (*AgentCard, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+WellKnownPath, nil)
	if err != nil {
		return nil, err
	}
	var card AgentCard
	if err := c.doJSON(req, &card); err != nil {
		return nil, err
	}
	return &card, nil
}

// Check verifies that PicoClaw's A2A channel is reachable and serves a valid Agent Card.
func (c *Client) Check(ctx context.Context) error {
	card, err := c.Card(ctx)
	if err != nil {
		return err
	}
	if len(card.SupportedInterfaces) == 0 {
		return errors.New("a2a: agent card advertises no interfaces")
	}
	return nil
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *RPCError       `json:"error"`
}

// Call performs one JSON-RPC request and decodes result into out (may be nil).
func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      c.nextID.Add(1),
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.rpcURL(ctx), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	return c.doSingle(req, method, out)
}

// Stream calls a streaming method (SubscribeToTask / SendStreamingMessage) and
// hands each frame to fn until fn returns false, the stream ends, or ctx is done.
func (c *Client) Stream(ctx context.Context, method string, params any, fn func(*StreamResult) bool) error {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      c.nextID.Add(1),
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.rpcURL(ctx), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	c.applyHeaders(req)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode/100 != 2 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		return &HTTPError{StatusCode: resp.StatusCode, Body: snippet(data)}
	}
	if !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		// A JSON-RPC error may arrive as a normal JSON response.
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		if err != nil {
			return err
		}
		var env rpcEnvelope
		if json.Unmarshal(data, &env) == nil && env.Error != nil {
			return env.Error
		}
		return errors.New("a2a: peer did not return an event stream")
	}
	return parseSSE(resp.Body, fn)
}

// GetTask fetches the current task snapshot.
func (c *Client) GetTask(ctx context.Context, id string) (*Task, error) {
	var task Task
	if err := c.Call(ctx, "GetTask", map[string]any{"id": id}, &task); err != nil {
		return nil, err
	}
	return &task, nil
}

// CancelTask asks PicoClaw to cancel a running task.
func (c *Client) CancelTask(ctx context.Context, id string) (*Task, error) {
	var task Task
	if err := c.Call(ctx, "CancelTask", map[string]any{"id": id}, &task); err != nil {
		return nil, err
	}
	return &task, nil
}

func (c *Client) applyHeaders(req *http.Request) {
	req.Header.Set(VersionHeader, Version)
	req.Header.Set("Accept", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
}

func (c *Client) doJSON(req *http.Request, out any) error {
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		return &HTTPError{StatusCode: resp.StatusCode, Body: snippet(data)}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func (c *Client) do(req *http.Request) (*http.Response, error) {
	c.applyHeaders(req)
	return c.HTTP.Do(req)
}

func (c *Client) doSingle(req *http.Request, method string, out any) error {
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		return &HTTPError{StatusCode: resp.StatusCode, Body: snippet(data)}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return err
	}
	var env rpcEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return fmt.Errorf("a2a: decode %s response: %w", method, err)
	}
	if env.Error != nil {
		return env.Error
	}
	if out == nil || len(env.Result) == 0 || string(env.Result) == "null" {
		return nil
	}
	if err := json.Unmarshal(env.Result, out); err != nil {
		return fmt.Errorf("a2a: decode %s result: %w", method, err)
	}
	return nil
}

func parseSSE(r io.Reader, fn func(*StreamResult) bool) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 8*1024), maxResponseBytes)
	var data []byte
	dispatch := func() (bool, error) {
		if len(data) == 0 {
			return true, nil
		}
		payload := data
		data = nil
		var env rpcEnvelope
		if err := json.Unmarshal(payload, &env); err != nil {
			// An unparsable event must not wedge the stream; surface it.
			return false, fmt.Errorf("a2a: decode stream frame: %w", err)
		}
		if env.Error != nil {
			return false, env.Error
		}
		if len(env.Result) == 0 || string(env.Result) == "null" {
			return true, nil
		}
		var frame StreamResult
		if err := json.Unmarshal(env.Result, &frame); err != nil {
			return false, fmt.Errorf("a2a: decode stream result: %w", err)
		}
		return fn(&frame), nil
	}

	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			cont, err := dispatch()
			if err != nil {
				return err
			}
			if !cont {
				return nil
			}
			continue
		}
		if bytes.HasPrefix(line, []byte(":")) {
			continue // comment / keepalive
		}
		value, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue // event:, id:, retry: are unused by PicoClaw
		}
		value = bytes.TrimPrefix(value, []byte(" "))
		if len(data)+len(value)+1 > maxResponseBytes {
			return errors.New("a2a: stream frame too large")
		}
		if len(data) > 0 {
			data = append(data, '\n')
		}
		data = append(data, value...)
	}
	if err := sc.Err(); err != nil {
		return err
	}
	cont, err := dispatch()
	if err != nil {
		return err
	}
	if !cont {
		return nil
	}
	return nil
}

func snippet(data []byte) string {
	s := strings.TrimSpace(string(data))
	if len(s) > maxErrorSnippet {
		return s[:maxErrorSnippet] + "..."
	}
	return s
}

// IsRPCCode reports whether err is an *RPCError with the given code.
func IsRPCCode(err error, code int) bool {
	var rpcErr *RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == code
}
