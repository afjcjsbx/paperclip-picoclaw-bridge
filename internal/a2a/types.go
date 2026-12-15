// Package a2a implements the small subset of the A2A 1.0 JSON-RPC protocol
// used to drive a PicoClaw A2A channel.
package a2a

import (
	"strconv"
	"strings"
)

const (
	// Version is the A2A protocol version negotiated via the A2A-Version header.
	Version = "1.0"
	// VersionHeader is the raw header name used by the A2A spec.
	VersionHeader = "A2A-Version"
	// WellKnownPath serves the public Agent Card.
	WellKnownPath = "/.well-known/agent-card.json"
	// RPCPath is the JSON-RPC endpoint used by PicoClaw's A2A channel.
	RPCPath = "/a2a"
)

// Task states (ProtoJSON enum names used by A2A 1.0).
const (
	StateSubmitted     = "TASK_STATE_SUBMITTED"
	StateWorking       = "TASK_STATE_WORKING"
	StateCompleted     = "TASK_STATE_COMPLETED"
	StateFailed        = "TASK_STATE_FAILED"
	StateCanceled      = "TASK_STATE_CANCELED"
	StateInputRequired = "TASK_STATE_INPUT_REQUIRED"
	StateRejected      = "TASK_STATE_REJECTED"
	StateAuthRequired  = "TASK_STATE_AUTH_REQUIRED"
)

// Message roles.
const (
	RoleUser  = "ROLE_USER"
	RoleAgent = "ROLE_AGENT"
)

// JSON-RPC / A2A error codes.
const (
	CodeParse             = -32700
	CodeInvalidRequest    = -32600
	CodeMethodNotFound    = -32601
	CodeInvalidParams     = -32602
	CodeInternal          = -32603
	CodeTaskNotFound      = -32001
	CodeTaskNotCancelable = -32002
	CodeUnsupportedOp     = -32004
	CodeContentType       = -32005
	CodeVersion           = -32009
	CodeContextBusy       = -32010
)

// IsTerminal reports whether no further transition can happen.
func IsTerminal(state string) bool {
	switch state {
	case StateCompleted, StateFailed, StateCanceled, StateRejected:
		return true
	default:
		return false
	}
}

// Part is a text part. Only text is used by PicoClaw's A2A channel.
type Part struct {
	Text *string `json:"text,omitempty"`
}

// TextPart builds an inline text part.
func TextPart(s string) Part { return Part{Text: &s} }

// Message is an A2A message.
type Message struct {
	MessageID string `json:"messageId"`
	ContextID string `json:"contextId,omitempty"`
	TaskID    string `json:"taskId,omitempty"`
	Role      string `json:"role"`
	Parts     []Part `json:"parts"`
}

// Text joins the message text parts with newlines.
func (m *Message) Text() string {
	if m == nil {
		return ""
	}
	var b strings.Builder
	for _, p := range m.Parts {
		if p.Text == nil {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(*p.Text)
	}
	return b.String()
}

// TaskStatus is the status block of a task.
type TaskStatus struct {
	State     string   `json:"state"`
	Message   *Message `json:"message,omitempty"`
	Timestamp string   `json:"timestamp,omitempty"`
}

// Artifact is an output artifact of a task.
type Artifact struct {
	ArtifactID string `json:"artifactId"`
	Name       string `json:"name,omitempty"`
	Parts      []Part `json:"parts"`
}

// Task is an A2A task.
type Task struct {
	ID        string     `json:"id"`
	ContextID string     `json:"contextId,omitempty"`
	Status    TaskStatus `json:"status"`
	Artifacts []Artifact `json:"artifacts,omitempty"`
	History   []Message  `json:"history,omitempty"`
}

// Text returns the artifact text, falling back to the status message.
func (t *Task) Text() string {
	if t == nil {
		return ""
	}
	var b strings.Builder
	for i := range t.Artifacts {
		var parts []string
		for _, p := range t.Artifacts[i].Parts {
			if p.Text != nil {
				parts = append(parts, *p.Text)
			}
		}
		chunk := strings.Join(parts, "\n")
		if chunk == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(chunk)
	}
	if b.Len() > 0 {
		return b.String()
	}
	return t.Status.Message.Text()
}

// StatusUpdate is one SSE status frame payload.
type StatusUpdate struct {
	TaskID    string     `json:"taskId"`
	ContextID string     `json:"contextId"`
	Status    TaskStatus `json:"status"`
}

// ArtifactUpdate is one SSE artifact frame payload.
type ArtifactUpdate struct {
	TaskID    string   `json:"taskId"`
	ContextID string   `json:"contextId"`
	Artifact  Artifact `json:"artifact"`
	Append    bool     `json:"append,omitempty"`
	LastChunk bool     `json:"lastChunk,omitempty"`
}

// SendResult is the SendMessage result (oneof task | message).
type SendResult struct {
	Task    *Task    `json:"task,omitempty"`
	Message *Message `json:"message,omitempty"`
}

// StreamResult is one SSE frame payload (oneof).
type StreamResult struct {
	Task           *Task           `json:"task,omitempty"`
	Message        *Message        `json:"message,omitempty"`
	StatusUpdate   *StatusUpdate   `json:"statusUpdate,omitempty"`
	ArtifactUpdate *ArtifactUpdate `json:"artifactUpdate,omitempty"`
}

// State reports the task state carried by this frame (empty for artifact-only frames).
func (r *StreamResult) State() string {
	switch {
	case r == nil:
		return ""
	case r.Task != nil:
		return r.Task.Status.State
	case r.Message != nil:
		return StateCompleted
	case r.StatusUpdate != nil:
		return r.StatusUpdate.Status.State
	default:
		return ""
	}
}

// Apply folds one stream frame into t. Artifact chunks are merged by id.
func (t *Task) Apply(r *StreamResult) {
	if t == nil || r == nil {
		return
	}
	switch {
	case r.Task != nil:
		*t = *r.Task
	case r.Message != nil:
		t.Status = TaskStatus{State: StateCompleted, Message: r.Message}
	case r.StatusUpdate != nil:
		t.Status = r.StatusUpdate.Status
	case r.ArtifactUpdate != nil:
		u := r.ArtifactUpdate
		i := 0
		for i < len(t.Artifacts) && t.Artifacts[i].ArtifactID != u.Artifact.ArtifactID {
			i++
		}
		if i == len(t.Artifacts) {
			t.Artifacts = append(t.Artifacts, Artifact{ArtifactID: u.Artifact.ArtifactID, Name: u.Artifact.Name})
		}
		a := &t.Artifacts[i]
		if !u.Append {
			a.Parts = nil
		}
		for _, p := range u.Artifact.Parts {
			n := len(a.Parts)
			if p.Text != nil && n > 0 && a.Parts[n-1].Text != nil {
				joined := *a.Parts[n-1].Text + *p.Text
				a.Parts[n-1].Text = &joined
				continue
			}
			a.Parts = append(a.Parts, p)
		}
	}
}

// SendConfig is the optional configuration for SendMessage.
type SendConfig struct {
	AcceptedOutputModes []string `json:"acceptedOutputModes,omitempty"`
	ReturnImmediately   bool     `json:"returnImmediately,omitempty"`
}

// SendParams is the SendMessage params object.
type SendParams struct {
	Message       Message     `json:"message"`
	Configuration *SendConfig `json:"configuration,omitempty"`
}

// Interface describes one transport advertised by an Agent Card.
type Interface struct {
	URL             string `json:"url"`
	ProtocolBinding string `json:"protocolBinding"`
	ProtocolVersion string `json:"protocolVersion"`
}

// AgentCard is the subset of the Agent Card the bridge inspects.
type AgentCard struct {
	Name                string      `json:"name"`
	Description         string      `json:"description"`
	Version             string      `json:"version"`
	SupportedInterfaces []Interface `json:"supportedInterfaces"`
}

// RPCError is a JSON-RPC error object and implements error.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return "a2a: rpc error"
	}
	return "a2a rpc error " + strconv.Itoa(e.Code) + ": " + e.Message
}
