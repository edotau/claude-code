package exec

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/subagents"
)

const defaultTailPoll = 100 * time.Millisecond

// TailOptions configures incremental reading of a dispatch's .events.jsonl stream.
type TailOptions struct {
	Follow       bool
	PollInterval time.Duration
	TextOnly     bool
	ToolsOnly    bool
	Last         int
}

// EventStream delivers typed StreamEnvelope entries from a dispatch log with cancellation and io.Reader access.
type EventStream struct {
	ch     <-chan event.StreamEnvelope
	done   <-chan struct{}
	cancel context.CancelFunc
	err    error
}

// Chunks returns the live channel of decoded StreamEnvelope events; it closes when tailing stops.
func (s *EventStream) Chunks() <-chan event.StreamEnvelope { return s.ch }

// Wait blocks until the stream finishes and returns any I/O error.
func (s *EventStream) Wait() error {
	<-s.done
	return s.err
}

// Cancel terminates an active tail.
func (s *EventStream) Cancel() { s.cancel() }

// AsReader adapts text chunks from the stream into an io.Reader for io.Copy callers.
func (s *EventStream) AsReader() io.Reader {
	pr, pw := io.Pipe()
	go func() {
		var writeErr error
		for env := range s.ch {
			if env.Kind == subagents.StreamText && env.Text != "" {
				if _, err := io.WriteString(pw, env.Text); err != nil {
					writeErr = err
					s.Cancel()
					break
				}
			}
		}
		_ = pw.CloseWithError(errors.Join(writeErr, s.Wait()))
	}()
	return pr
}

// TailEvents reads complete StreamEnvelope lines from path, optionally polling until StreamDone or ctx cancel.
func TailEvents(ctx context.Context, path string, opts TailOptions) *EventStream {
	poll := opts.PollInterval
	if poll <= 0 {
		poll = defaultTailPoll
	}
	runCtx, cancel := context.WithCancel(ctx)
	ch := make(chan event.StreamEnvelope, 64)
	done := make(chan struct{})
	s := &EventStream{ch: ch, done: done, cancel: cancel}
	go func() {
		defer close(done)
		defer close(ch)
		defer cancel()
		s.err = runTail(runCtx, path, opts, poll, ch)
	}()
	return s
}

func runTail(
	ctx context.Context, path string, opts TailOptions, poll time.Duration, out chan<- event.StreamEnvelope,
) error {
	var offset int64
	initial := true
	for {
		envs, nextOffset, err := readEventsFrom(path, offset)
		if errors.Is(err, os.ErrNotExist) {
			if !opts.Follow {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(poll):
				continue
			}
		}
		if err != nil {
			return err
		}
		offset = nextOffset
		envs = filterEnvelopes(envs, opts)
		if initial && opts.Last > 0 && len(envs) > opts.Last {
			envs = envs[len(envs)-opts.Last:]
		}
		initial = false
		if done, canceled := emitEnvelopes(ctx, out, envs); done || canceled {
			return ctx.Err()
		}
		if !opts.Follow {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

func readEventsFrom(path string, offset int64) ([]event.StreamEnvelope, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, offset, err
	}
	defer func() { _ = f.Close() }()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return nil, offset, err
		}
	}
	var out []event.StreamEnvelope
	reader := bufio.NewReader(f)
	consumed := offset
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 && line[len(line)-1] == '\n' {
			consumed += int64(len(line))
			var env event.StreamEnvelope
			if json.Unmarshal(line, &env) == nil {
				out = append(out, env)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return out, consumed, nil
			}
			return out, consumed, err
		}
	}
}

func filterEnvelopes(envs []event.StreamEnvelope, opts TailOptions) []event.StreamEnvelope {
	if !opts.TextOnly && !opts.ToolsOnly {
		return envs
	}
	out := make([]event.StreamEnvelope, 0, len(envs))
	for _, env := range envs {
		if env.Kind == subagents.StreamDone || env.Kind == subagents.StreamError {
			out = append(out, env)
			continue
		}
		if opts.TextOnly && env.Kind == subagents.StreamText {
			out = append(out, env)
		} else if opts.ToolsOnly && (env.Kind == subagents.StreamToolUse || env.Kind == subagents.StreamToolResult) {
			out = append(out, env)
		}
	}
	return out
}

func emitEnvelopes(ctx context.Context, out chan<- event.StreamEnvelope, envs []event.StreamEnvelope) (bool, bool) {
	for _, env := range envs {
		select {
		case out <- env:
		case <-ctx.Done():
			return false, true
		}
		if env.Kind == subagents.StreamDone {
			return true, false
		}
	}
	return false, false
}
