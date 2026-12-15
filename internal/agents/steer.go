package agents

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/coord"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/dispatch/live"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/verb"
)

const agentsSteerUsage = "claude-code agents steer [--interrupt] [--no-steer] [--dir D] [--format text|json] <dispatch-id> [<prompt>]"

// LiveDir returns the default directory holding active live-dispatch Unix sockets.
func LiveDir() string { return filepath.Join(paths.StateDir(), "live") }

type liveHold struct {
	holder dispatchexec.HolderFunc
	close  func() error
	wait   func(ctx context.Context, session string)
}

func liveHolderFor(run DispatchRun) (*liveHold, error) {
	if !run.Live {
		return nil, nil
	}
	dir := cmp.Or(strings.TrimSpace(run.LiveDir), LiveDir())
	coordDir := filepath.Join(paths.StateDir(), "coord")
	reg, err := live.New(dir, live.Options{
		OnBusy: func(id ids.DispatchID, prompt string) error {
			store := coord.NewStore(coordDir)
			return store.Send(subagents.Message{
				From: "steer", To: string(id), Type: subagents.MessageNote, Text: prompt,
			})
		},
	})
	if err != nil {
		return nil, err
	}
	var held *live.Session
	return &liveHold{
		holder: func(trace subagents.Trace, h subagents.SessionHandle) (bool, error) {
			res, err := reg.Hold(trace, h)
			if res.Session != nil {
				held = res.Session
				return true, err
			}
			return false, err
		},
		close: reg.Close,
		wait: func(ctx context.Context, session string) {
			if held == nil {
				fmt.Fprintf(os.Stderr, "claude-code agents dispatch: --live held nothing: only agent claude on runner cli keeps "+
					"a session open after its turn; continue this one with --session %s\n", session)
				_ = reg.Close()
				return
			}
			select {
			case <-held.Done():
			case <-ctx.Done():
				_ = held.Close()
			}
			_ = reg.Close()
		},
	}, nil
}

// SendLiveRequest connects to a held dispatch's Unix socket, sends req, and reads streamed envelopes until done.
func SendLiveRequest(sockPath string, req live.Request) ([]event.StreamEnvelope, error) {
	if req.Schema == 0 {
		req.Schema = event.StreamSchema
	}
	conn, err := net.DialTimeout("unix", sockPath, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("connect live socket %s: %w", sockPath, err)
	}
	defer func() { _ = conn.Close() }()
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(append(raw, '\n')); err != nil {
		return nil, err
	}
	var out []event.StreamEnvelope
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var env event.StreamEnvelope
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			return out, err
		}
		out = append(out, env)
		if env.Kind == subagents.StreamDone {
			break
		}
	}
	return out, sc.Err()
}

func runAgentsSteer(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents steer", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	interrupt := fs.Bool("interrupt", false, "interrupt the active turn on the held dispatch")
	noSteer := fs.Bool("no-steer", false, "queue via OnBusy instead of steering when a turn is active")
	dir := fs.String("dir", LiveDir(), "live socket directory")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(agentsSteerUsage))
	if code != -1 {
		return code
	}
	if len(pos) == 0 || (*format != "text" && *format != "json") || (!*interrupt && len(pos) < 2) {
		verb.PaintUsage(streams.Err, verb.UsageLine(agentsSteerUsage))
		return verb.ExitUsage
	}
	id := ids.DispatchID(strings.TrimSpace(pos[0]))
	if !id.IsValid() {
		return verb.FailRuntime(streams, "agents steer", errors.New("invalid dispatch id"))
	}
	req := live.Request{
		Schema:    event.StreamSchema,
		Prompt:    strings.TrimSpace(strings.Join(pos[1:], " ")),
		Steer:     !*noSteer,
		Interrupt: *interrupt,
	}
	lines, err := SendLiveRequest(filepath.Join(*dir, string(id)+".sock"), req)
	if err != nil {
		if ok, code := trySteerPooled(ctx, id, req, err, *format, streams); ok {
			return code
		}
		return verb.FailRuntime(streams, "agents steer", errors.Join(err, endedHint(id)))
	}
	return writeSteerOutput(streams, *format, lines)
}

// endedHint says how to go on with a dispatch that is over, since there is nothing left to steer.
func endedHint(id ids.DispatchID) error {
	rec, err := readDispatchFile(DispatchDir(), id)
	if err != nil || rec.Status == status.DispatchRunning || rec.SessionID == "" {
		return nil
	}
	return fmt.Errorf("the dispatch already ended (%s); continue it with: claude-code agents dispatch --agent %s --runner %s "+
		"--session %s -- <prompt>", rec.Status, rec.Route.Agent, rec.Route.Runner, rec.SessionID)
}

func trySteerPooled(
	ctx context.Context, id ids.DispatchID, req live.Request, liveErr error, format string, streams verb.IO,
) (bool, int) {
	if !errors.Is(liveErr, os.ErrNotExist) || req.Interrupt || !req.Steer || req.Prompt == "" {
		return false, 0
	}
	steerFn := gateway.DaemonPiPoolSteer(ctx)
	if steerFn == nil {
		return false, 0
	}
	if err := steerFn(ctx, string(id), req.Prompt); err != nil {
		return false, 0
	}
	ev := event.StreamEnvelope{Schema: event.StreamSchema, Kind: subagents.StreamStatus, Text: "steered pooled pi dispatch"}
	return true, writeSteerOutput(streams, format, []event.StreamEnvelope{ev})
}

func writeSteerOutput(streams verb.IO, format string, lines []event.StreamEnvelope) int {
	if format == "json" {
		return verb.WriteJSONExit(streams, verb.NonNilSlice(lines))
	}
	for _, l := range lines {
		if l.Result != nil && l.Result.Answer != "" {
			fmt.Fprintln(streams.Out, l.Result.Answer)
			return verb.ExitOK
		}
		if l.Kind != subagents.StreamDone && l.Text != "" {
			fmt.Fprintf(streams.Out, "%s: %s\n", l.Kind, l.Text)
		} else if l.Kind != subagents.StreamDone && l.Kind != "" {
			fmt.Fprintln(streams.Out, l.Kind)
		}
	}
	return verb.ExitOK
}
