package pi

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/proc"
)

func (e piEngine) NewLive() agent.LiveBackend { return &piLive{eng: e} }

// piLive holds one standalone `pi --mode rpc` child open across turns, supporting mid-run steering.
type piLive struct {
	eng          piEngine
	cmd          *exec.Cmd
	ctx          context.Context
	env          []string
	model        string
	guardPending bool
	cleanup      func()
	seq          int
}

func (b *piLive) Build(ctx context.Context, req agent.RunOptions) (*exec.Cmd, *retry.TailBuffer, string, error) {
	if err := agent.CheckCapabilities("pi", req); err != nil {
		return nil, nil, "", err
	}
	if err := refuseRequest(req); err != nil {
		return nil, nil, "", retry.Fatal("pi", err)
	}
	req.Prompt = cmp.Or(req.Prompt, "live session")
	p, err := agent.PrepareCLI(ctx, "pi", req)
	if err != nil {
		return nil, nil, "", err
	}
	if err := b.prepareRPC(req, p); err != nil {
		p.Cleanup()
		return nil, nil, "", err
	}
	bin, err := b.eng.Bin()
	if err != nil {
		p.Cleanup()
		return nil, nil, "", err
	}
	if req.WorkDir, err = resumeDir(sessionDir(), req.SessionID, req.WorkDir); err != nil {
		p.Cleanup()
		return nil, nil, "", retry.Fatal("pi", err)
	}
	cmd, tail := agent.ChildCmd(ctx, bin, rpcArgv(p.Argv), p.Env, req.WorkDir, "", req.KeepEnv, true)
	cmd.Env = withoutHookControl(cmd.Env)
	proc.TreeCancel(cmd, stopGrace)
	b.cmd, b.ctx, b.env, b.model, b.guardPending, b.cleanup = cmd, ctx, p.Env, p.Result.Model, req.Tools, p.Cleanup
	return cmd, tail, p.Result.Provider, nil
}

func (b *piLive) prepareRPC(req agent.RunOptions, p agent.CLIPrep) error {
	if _, err := toolsArgv(req, p.Env); err != nil {
		return retry.Fatal("pi", err)
	}
	if err := checkCodemode(req); err != nil {
		return retry.Fatal("pi", err)
	}
	if err := writeCodemodeSettings(p.Env, req.Codemode); err != nil {
		return retry.Fatal("pi", err)
	}
	return nil
}

// rpcArgv switches `--mode json` to `--mode rpc` and drops the trailing `-- ...` prompt args.
func rpcArgv(argv []string) []string {
	out := slices.Clone(argv)
	if i := slices.Index(out, "--"); i >= 0 {
		out = out[:i]
	}
	for i := 0; i+1 < len(out); i++ {
		if out[i] == "--mode" && out[i+1] == "json" {
			out[i+1] = "rpc"
			break
		}
	}
	return out
}

func (b *piLive) WriteTurn(w io.Writer, prompt string) error {
	b.seq++
	return json.NewEncoder(w).Encode(map[string]any{
		"id":      fmt.Sprintf("turn-%d", b.seq),
		"type":    "prompt",
		"message": prompt,
	})
}

// WriteAbort asks Pi to abort the running turn; the response arrives as an event the parser ignores.
func (b *piLive) WriteAbort(w io.Writer) error {
	return json.NewEncoder(w).Encode(map[string]any{"type": "abort"})
}

func (b *piLive) WriteSteer(w io.Writer, prompt string) error {
	return json.NewEncoder(w).Encode(map[string]any{
		"type":    "steer",
		"message": prompt,
	})
}

func (b *piLive) Parse(dec *bufio.Reader, sink wire.Sink, lg func(kind, text string)) (wire.Result, error) {
	var cancel func()
	if b.cmd != nil {
		cancel = func() { _ = b.cmd.Cancel() }
	}
	idle := agent.NewIdleTimeout("pi", agent.IdleLimitFor("pi"), cancel)
	if b.ctx != nil {
		idle.Follow(b.ctx)
	}
	defer idle.Stop()
	ti := newToolIdle(idle)
	defer ti.stop()
	w := newGuardWatch("pi", b.guardPending, b.env, b.cmd)
	onEvent := func(ev piEvent) error {
		ti.beat(ev)
		return w.check()
	}
	res, err := parseEventsMode(dec, sink, idle.Spoke, onEvent, true, wire.StreamLog(lg))
	res.Model = cmp.Or(res.Model, res.Reported, b.model)
	if w.cause() != nil {
		return res, w.cause()
	}
	b.guardPending = false
	if serr := idle.Err(); serr != nil {
		return res, serr
	}
	return res, err
}

func (b *piLive) Close() error {
	if b.cleanup != nil {
		b.cleanup()
		b.cleanup = nil
	}
	return nil
}

var (
	_ agent.LiveCapable = piEngine{}
	_ agent.LiveBackend = (*piLive)(nil)
	_ agent.LiveSteerer = (*piLive)(nil)
)

// abortGrace is how long Pi gets to exit after abort and stdin EOF before the process-tree kill.
const abortGrace = 3 * time.Second

// abortWriteLimit bounds the abort write: a Pi that stops reading stdin must not hold off the stdin close and kill.
const abortWriteLimit = time.Second

// rpcRun drives a one-shot leaf over `pi --mode rpc`: one prompt turn in, stdin EOF once the run settles or fails.
type rpcRun struct {
	in     io.WriteCloser
	prompt string
	turn   piLive
}

// newRPCRun takes cmd's stdin and makes a cancel send abort (bounded by abortWriteLimit), close stdin, wait
// abortGrace, then run the tree kill; the close wakes a write blocked on a full pipe.
func newRPCRun(cmd *exec.Cmd, prompt string) (*rpcRun, error) {
	cmd.Stdin = nil // childCmd pipes an oversize prompt here; RPC carries it in the prompt command
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	r := &rpcRun{in: in, prompt: prompt}
	kill := cmd.Cancel
	cmd.Cancel = func() error {
		wrote := make(chan struct{})
		go func() { _ = r.turn.WriteAbort(in); close(wrote) }()
		select {
		case <-wrote:
		case <-time.After(abortWriteLimit):
		}
		r.finish()
		for end := time.Now().Add(abortGrace); time.Now().Before(end) && proc.Alive(cmd.Process.Pid); {
			time.Sleep(10 * time.Millisecond)
		}
		return kill()
	}
	return r, nil
}

// send writes the prompt turn off the parser's goroutine: Pi reads stdin while the parser reads its stdout.
func (r *rpcRun) send() { go func() { _ = r.turn.WriteTurn(r.in, r.prompt) }() }

// finish closes stdin, Pi's request for an orderly shutdown; a second close is harmless.
func (r *rpcRun) finish() { _ = r.in.Close() }
