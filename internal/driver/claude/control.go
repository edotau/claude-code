package claude

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// InterruptTimeout bounds how long Interrupt waits for Claude to emit a result before callers fall back to kill.
var InterruptTimeout = 30 * time.Second

type turnState int

const (
	turnIdle turnState = iota
	turnActive
	turnInterrupting
)

type queuedPrompt struct {
	prompt string
	done   chan error
}

// controller drives Claude Code's stream-json stdin pipe with FIFO queued steering and graceful interrupts.
type controller struct {
	mu       sync.Mutex
	state    turnState
	w        io.WriteCloser
	turnDone chan struct{}
	queue    []*queuedPrompt
	closed   bool
	closeErr error
}

func newController(stdin io.WriteCloser) *controller {
	return &controller{w: stdin, state: turnIdle, turnDone: make(chan struct{})}
}

// Steerable reports that the controller accepts follow-up and queued user messages.
func (c *controller) Steerable() bool { return true }

// SendMessage writes prompt immediately when idle, or enqueues it FIFO to deliver as soon as the active turn settles.
func (c *controller) SendMessage(ctx context.Context, prompt string) error {
	c.mu.Lock()
	if c.closed {
		err := c.closedError()
		c.mu.Unlock()
		return err
	}
	if c.state == turnIdle {
		err := c.writeUserMessageLocked(prompt)
		if err == nil {
			c.state = turnActive
			c.turnDone = make(chan struct{})
		}
		c.mu.Unlock()
		return err
	}
	item := &queuedPrompt{prompt: prompt, done: make(chan error, 1)}
	c.queue = append(c.queue, item)
	c.mu.Unlock()

	select {
	case err := <-item.done:
		return err
	case <-ctx.Done():
		c.dropQueued(item)
		return ctx.Err()
	}
}

func (c *controller) dropQueued(target *queuedPrompt) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, item := range c.queue {
		if item == target {
			c.queue = append(c.queue[:i], c.queue[i+1:]...)
			return
		}
	}
}

// Interrupt sends a stream-json control_request interrupt and waits for the active turn to finish or timeout.
func (c *controller) Interrupt(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		err := c.closedError()
		c.mu.Unlock()
		return err
	}
	if c.state == turnIdle {
		c.mu.Unlock()
		return nil
	}
	done := c.turnDone
	if c.state == turnActive {
		c.state = turnInterrupting
		if err := c.writeInterruptLocked(); err != nil {
			c.state = turnActive
			c.mu.Unlock()
			return fmt.Errorf("write interrupt: %w", err)
		}
	}
	c.mu.Unlock()

	timer := time.NewTimer(InterruptTimeout)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return fmt.Errorf("interrupt timed out after %s", InterruptTimeout)
	}
}

// NotifyEvent advances the turn state machine from stream-json stdout lines without reading stdout itself.
func (c *controller) NotifyEvent(eventType, subtype string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	switch {
	case eventType == "init" || (eventType == "system" && subtype == "init"):
		if c.state == turnIdle {
			c.state = turnActive
			c.turnDone = make(chan struct{})
		}
	case eventType == "result":
		if c.state == turnActive || c.state == turnInterrupting {
			c.state = turnIdle
			close(c.turnDone)
			c.drainNextLocked()
		}
	}
}

// Close closes the stdin pipe and wakes any blocked SendMessage or Interrupt callers so exit never deadlocks.
func (c *controller) Close(cause error) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.closeErr = cause
	if c.state == turnActive || c.state == turnInterrupting {
		c.state = turnIdle
		close(c.turnDone)
	}
	err := c.closedError()
	for _, item := range c.queue {
		item.done <- err
	}
	c.queue = nil
	w := c.w
	c.mu.Unlock()
	if w != nil {
		return w.Close()
	}
	return nil
}

func (c *controller) closedError() error {
	if c.closeErr != nil {
		return fmt.Errorf("claude controller closed: %w", c.closeErr)
	}
	return errors.New("claude controller closed")
}

func (c *controller) drainNextLocked() {
	for len(c.queue) > 0 {
		item := c.queue[0]
		c.queue = c.queue[1:]
		err := c.writeUserMessageLocked(item.prompt)
		item.done <- err
		if err == nil {
			c.state = turnActive
			c.turnDone = make(chan struct{})
			return
		}
	}
}

func (c *controller) writeUserMessageLocked(prompt string) error {
	return c.writeLineLocked(streamJSONUserMessage{
		Type:    "user",
		Message: streamJSONMessageContent{Role: "user", Content: prompt},
	}, "user message")
}

func (c *controller) writeInterruptLocked() error {
	return c.writeLineLocked(streamJSONControlRequest{
		Type:      "control_request",
		RequestID: randomRequestID(),
		Request:   streamJSONInterruptRequest{Subtype: "interrupt"},
	}, "interrupt")
}

func (c *controller) writeLineLocked(v any, label string) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode %s: %w", label, err)
	}
	if _, err := c.w.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("write %s: %w", label, err)
	}
	return nil
}

type streamJSONUserMessage struct {
	Type    string                   `json:"type"`
	Message streamJSONMessageContent `json:"message"`
}

type streamJSONMessageContent struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type streamJSONControlRequest struct {
	Type      string                     `json:"type"`
	RequestID string                     `json:"request_id"`
	Request   streamJSONInterruptRequest `json:"request"`
}

type streamJSONInterruptRequest struct {
	Subtype string `json:"subtype"`
}

func randomRequestID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x", b)
}
