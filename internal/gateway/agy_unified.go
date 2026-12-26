package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/verb"
)

// unifiedHostProvider is the hostProviderEnv value that serves the own login and Databricks as one agent.
const unifiedHostProvider = "unified"

// unifiedModelPrefix marks a Databricks model in the merged list, as the other unified hosts name them.
const unifiedModelPrefix = "databricks-"

// unifiedCallID starts the id of each request the bridge itself sends to a side.
const unifiedCallID = "harness-"

// agyOwnProcess gives each session its own worker, so a resumed one reads the store and not an earlier copy in memory.
const agyOwnProcess = "--process-per-session"

const (
	agyRoutedWait = 10 * time.Second
	agyCallWait   = 45 * time.Second
	agyExitWait   = 3 * time.Second
)

// acpMessage is one JSON-RPC line of the Agent Client Protocol; a field the bridge does not read stays raw.
type acpMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

// agySide is one `agy acp` process: the own login, or the Databricks route.
type agySide struct {
	name   string
	cmd    *exec.Cmd
	mu     sync.Mutex
	in     io.WriteCloser
	ended  chan struct{}
	models agyModels
}

// agyModels is a side's model choices as it last listed them; ids maps a merged id back to the side's own.
type agyModels struct {
	options []any
	list    []any
	ids     map[string]string
}

// agySession is one conversation: both sides read it from the same store, and one of them holds it open.
type agySession struct {
	side   *agySide
	params map[string]any
	mode   string
}

// agyAsk is a request a side sent the client, kept so the answer reaches that side under its own id.
type agyAsk struct {
	side *agySide
	id   json.RawMessage
}

// agyBridge serves one ACP client from two agy processes, moving a session to the side that serves its model.
type agyBridge struct {
	out      io.Writer
	outMu    sync.Mutex
	own      *agySide
	routed   *agySide
	ready    chan struct{}
	mu       sync.Mutex
	sessions map[string]*agySession
	opening  map[string]map[string]any
	calls    map[string]chan acpMessage
	asked    map[string]agyAsk
	waiting  map[string]*agySide
	next     int
}

// runUnifiedAgyHost runs agy's ACP server on its own login with the Databricks models in the same list.
func runUnifiedAgyHost(ctx context.Context, native string, rest []string, streams verb.IO) int {
	v := vendorLaunchers["agy"]
	i := subcommandAt(v, rest)
	if isHostProbe(v, rest) || i < 0 || rest[i] != launch.HostServerArg(route.AgentGemini) {
		return execNative(v.bin, native, rest, streams)
	}
	bin, err := vendorBinPath(route.AgentGemini, native)
	if err != nil {
		return verb.FailRuntime(streams, "agy", fmt.Errorf("vendor binary %q not found", bin))
	}
	if !slices.Contains(rest, agyOwnProcess) {
		rest = slices.Insert(slices.Clone(rest), i+1, agyOwnProcess)
	}
	own, ownOut, err := startAgySide("Google", bin, rest, streams.Err)
	if err != nil {
		return verb.FailRuntime(streams, "agy", err)
	}
	b := &agyBridge{out: streams.Out, own: own, ready: make(chan struct{}), sessions: map[string]*agySession{},
		opening: map[string]map[string]any{}, calls: map[string]chan acpMessage{}, asked: map[string]agyAsk{},
		waiting: map[string]*agySide{}}
	args := append([]string{"agy", "--launcher", bin, "--provider", string(route.ProviderDatabricks), "--"}, rest...)
	if routed, routedOut, err := startAgySide("Databricks", selfClaudeCodeBin(), args, streams.Err); err == nil {
		b.routed = routed
		go b.pump(routed, routedOut)
	}
	return b.serve(ctx, ownOut)
}

func startAgySide(name, bin string, args []string, stderr io.Writer) (*agySide, io.Reader, error) {
	cmd := exec.Command(bin, args...)
	cmd.Stderr = stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	return &agySide{name: name, cmd: cmd, in: in, ended: make(chan struct{})}, out, cmd.Start()
}

// serve relays until the own login's process ends, which it does when the client leaves; its exit code is returned.
func (b *agyBridge) serve(ctx context.Context, ownOut io.Reader) int {
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	go forwardSignals(sigs, b.own.cmd.Process)
	go b.readClient(ctx, os.Stdin)
	b.pump(b.own, ownOut)
	err := b.own.cmd.Wait()
	if b.routed != nil {
		_ = b.routed.in.Close()
		timer := time.AfterFunc(agyExitWait, func() { _ = b.routed.cmd.Process.Kill() })
		<-b.routed.ended
		_ = b.routed.cmd.Wait()
		timer.Stop()
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode()
	}
	return verb.ExitOK
}

func eachLine(src io.Reader, handle func([]byte)) {
	r := bufio.NewReaderSize(src, 256*1024)
	for {
		line, err := r.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			handle(line)
		}
		if err != nil {
			return
		}
	}
}

func (s *agySide) send(m acpMessage) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.in.Write(append(raw, '\n'))
	return err
}

func (b *agyBridge) reply(m acpMessage) {
	raw, err := json.Marshal(m)
	if err != nil {
		return
	}
	b.outMu.Lock()
	defer b.outMu.Unlock()
	_, _ = b.out.Write(append(raw, '\n'))
}

func (b *agyBridge) fail(id json.RawMessage, text string) {
	raw, _ := json.Marshal(map[string]any{"code": -32603, "message": text})
	b.reply(acpMessage{JSONRPC: "2.0", ID: id, Error: raw})
}

// call sends a request of the bridge's own and waits for its answer.
func (b *agyBridge) call(ctx context.Context, s *agySide, method string, params any) (json.RawMessage, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	answer := make(chan acpMessage, 1)
	b.mu.Lock()
	b.next++
	id := strconv.Quote(unifiedCallID + strconv.Itoa(b.next))
	b.calls[id] = answer
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.calls, id)
		b.mu.Unlock()
	}()
	if err := s.send(acpMessage{JSONRPC: "2.0", ID: json.RawMessage(id), Method: method, Params: raw}); err != nil {
		return nil, fmt.Errorf("%s side: %w", s.name, err)
	}
	ctx, cancel := context.WithTimeout(ctx, agyCallWait)
	defer cancel()
	select {
	case m := <-answer:
		if len(m.Error) > 0 {
			return nil, fmt.Errorf("%s side: %s: %s", s.name, method, m.Error)
		}
		return m.Result, nil
	case <-s.ended:
		return nil, fmt.Errorf("%s side ended", s.name)
	case <-ctx.Done():
		return nil, fmt.Errorf("%s side: %s: %w", s.name, method, ctx.Err())
	}
}
