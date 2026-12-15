package a2a

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// RunRequest describes one task handed to PicoClaw.
type RunRequest struct {
	// ContextID maps to a PicoClaw conversation; reuse it to keep session continuity.
	ContextID string
	// MessageID makes submission idempotent on retries (Paperclip runId is ideal).
	MessageID string
	// Text is the full prompt sent to the agent.
	Text string
	// OnState is called when the observed task state changes (optional).
	OnState func(state string)
}

// RunResult is the terminal task outcome.
type RunResult struct {
	TaskID string
	State  string
	Text   string
}

// TaskStateError reports that PicoClaw finished a task in a non-success state.
type TaskStateError struct {
	TaskID  string
	State   string
	Message string
}

func (e *TaskStateError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = "no detail"
	}
	return fmt.Sprintf("picoclaw task %s ended in %s: %s", e.TaskID, e.State, msg)
}

// Run sends a message over A2A, waits for the task to reach a terminal state
// (streaming updates via SubscribeToTask), and returns the final reply text.
// Cancelling ctx cancels the remote PicoClaw task on a best-effort basis.
func (c *Client) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	if req.ContextID == "" {
		return RunResult{}, errors.New("a2a: contextID is required")
	}
	if req.MessageID == "" {
		return RunResult{}, errors.New("a2a: messageID is required")
	}
	if req.Text == "" {
		return RunResult{}, errors.New("a2a: message text is required")
	}

	params := SendParams{
		Message: Message{
			MessageID: req.MessageID,
			ContextID: req.ContextID,
			Role:      RoleUser,
			Parts:     []Part{TextPart(req.Text)},
		},
		Configuration: &SendConfig{ReturnImmediately: true},
	}

	var sent SendResult
	if err := c.Call(ctx, "SendMessage", params, &sent); err != nil {
		return RunResult{}, err
	}

	if sent.Message != nil && sent.Task == nil {
		return RunResult{State: StateCompleted, Text: sent.Message.Text()}, nil
	}
	if sent.Task == nil {
		return RunResult{}, errors.New("a2a: SendMessage returned neither task nor message")
	}

	task := *sent.Task
	report := func(state string) {
		if req.OnState != nil && state != "" {
			req.OnState(state)
		}
	}
	report(task.Status.State)
	if IsTerminal(task.Status.State) {
		return resultFromTask(&task)
	}
	if task.ID == "" {
		return RunResult{}, errors.New("a2a: SendMessage returned a task without id")
	}

	lastState := task.Status.State
	subErr := c.Stream(ctx, "SubscribeToTask", map[string]any{"id": task.ID}, func(frame *StreamResult) bool {
		task.Apply(frame)
		if state := frame.State(); state != "" && state != lastState {
			lastState = state
			report(state)
		}
		return !IsTerminal(task.Status.State)
	})

	if ctxErr := ctx.Err(); ctxErr != nil {
		c.cancelRemoteTask(task.ID)
		return RunResult{}, ctxErr
	}

	if subErr != nil {
		switch {
		case IsRPCCode(subErr, CodeUnsupportedOp):
			// Task finished between SendMessage and SubscribeToTask (or the
			// server does not support subscribing). Fetch the settled snapshot.
			fetched, err := c.GetTask(ctx, task.ID)
			if err != nil {
				return RunResult{}, fmt.Errorf("a2a: subscribe failed (%v); get task failed: %w", subErr, err)
			}
			task = *fetched
			report(task.Status.State)
			if IsTerminal(task.Status.State) {
				return resultFromTask(&task)
			}
			if errors.Is(subErr, context.Canceled) || errors.Is(subErr, context.DeadlineExceeded) {
				c.cancelRemoteTask(task.ID)
				return RunResult{}, ctx.Err()
			}
		case IsRPCCode(subErr, CodeMethodNotFound):
			fetched, err := c.pollTask(ctx, task.ID, report)
			if err != nil {
				return RunResult{}, err
			}
			return resultFromTask(fetched)
		default:
			c.cancelRemoteTask(task.ID)
			return RunResult{}, fmt.Errorf("a2a: subscribe to task %s: %w", task.ID, subErr)
		}
	}

	if err := ctx.Err(); err != nil {
		c.cancelRemoteTask(task.ID)
		return RunResult{}, err
	}
	if !IsTerminal(task.Status.State) {
		// Stream ended without a terminal frame (for example server shutdown).
		return RunResult{}, fmt.Errorf("a2a: task stream ended in state %s", task.Status.State)
	}
	return resultFromTask(&task)
}

func (c *Client) pollTask(ctx context.Context, id string, report func(string)) (*Task, error) {
	wait := 250 * time.Millisecond
	lastState := ""
	for {
		task, err := c.GetTask(ctx, id)
		if err != nil {
			return nil, err
		}
		if task.Status.State != "" && task.Status.State != lastState {
			lastState = task.Status.State
			report(lastState)
		}
		if IsTerminal(task.Status.State) {
			return task, nil
		}
		select {
		case <-ctx.Done():
			c.cancelRemoteTask(id)
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		if wait < 2*time.Second {
			wait *= 2
		}
	}
}

func (c *Client) cancelRemoteTask(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = c.CancelTask(ctx, id)
}

func resultFromTask(task *Task) (RunResult, error) {
	res := RunResult{
		TaskID: task.ID,
		State:  task.Status.State,
		Text:   task.Text(),
	}
	switch task.Status.State {
	case StateCompleted:
		return res, nil
	case StateFailed, StateCanceled, StateRejected:
		detail := ""
		if task.Status.Message != nil {
			detail = task.Status.Message.Text()
		}
		if detail == "" {
			detail = task.Text()
		}
		return res, &TaskStateError{TaskID: task.ID, State: task.Status.State, Message: detail}
	default:
		return res, fmt.Errorf("a2a: task %s not terminal (state %s)", task.ID, task.Status.State)
	}
}
