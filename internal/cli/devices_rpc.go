package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/ops/remote/devices/server"
)

// devicesMethods is the RPC surface a host serves; drive methods need the drive scope and a request id.
func devicesMethods() map[string]server.Method {
	return map[string]server.Method{
		"agents.tree":      {Call: rpcAgentsTree},
		"agents.status":    {Call: rpcAgentsStatus},
		"dispatches.get":   {Call: rpcDispatchesGet},
		"messages.read":    {Call: rpcMessagesRead},
		"messages.send":    {Drive: true, Call: rpcMessagesSend},
		"dispatches.start": {Drive: true, Call: rpcDispatchesStart},
	}
}

// peerRecord drops streamed output from a record copy: peers see status and route, not what the agent wrote.
func peerRecord(d *subagents.Dispatch) *subagents.Dispatch {
	if d == nil {
		return nil
	}
	c := *d
	c.PartialOutput = ""
	return &c
}

func peerRecords(read tree.ReadResult) tree.ReadResult {
	for i := range read.Records {
		read.Records[i].Dispatch = peerRecord(read.Records[i].Dispatch)
		read.Records[i].File = filepath.Base(read.Records[i].File)
	}
	return read
}

func rpcAgentsTree(context.Context, []byte) (any, error) {
	return tree.Build(peerRecords(tree.NewReader(dispatchDir()).Read())), nil
}

func rpcAgentsStatus(context.Context, []byte) (any, error) {
	read := peerRecords(tree.NewReader(dispatchDir()).Read())
	return agentsStatusReport{Records: nonNilSlice(read.Records), Issues: read.Issues}, nil
}

type dispatchesGetParams struct {
	IDs []string `json:"ids"`
}

func rpcDispatchesGet(_ context.Context, raw []byte) (any, error) {
	var p dispatchesGetParams
	if err := json.Unmarshal(raw, &p); err != nil || len(p.IDs) == 0 || len(p.IDs) > 64 {
		return nil, errors.New("params: ids must hold 1 to 64 dispatch ids")
	}
	rows := lookupDispatches(tree.NewReader(dispatchDir()).Read(), p.IDs)
	for i := range rows {
		rows[i].Dispatch = peerRecord(rows[i].Dispatch)
	}
	return rows, nil
}

type messagesReadParams struct {
	Target string `json:"target,omitempty"` // @agent or #room history
	Reader string `json:"reader,omitempty"` // unread for this agent handle
	Limit  int    `json:"limit,omitempty"`
}

func rpcMessagesRead(_ context.Context, raw []byte) (any, error) {
	var p messagesReadParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, errors.New("params: invalid messages.read params")
	}
	store := openCoordStore()
	var msgs []subagents.Message
	var err error
	switch {
	case p.Target != "":
		msgs, err = store.History(p.Target, min(max(p.Limit, 1), 200))
	case p.Reader != "":
		msgs, err = store.Unread(p.Reader)
	default:
		return nil, errors.New("params: need target or reader")
	}
	return map[string]any{"schema": coordMsgSchema, "messages": nonNilSlice(msgs)}, err
}

type messagesSendParams struct {
	From string `json:"from"`
	To   string `json:"to"`
	Type string `json:"type,omitempty"`
	Text string `json:"text"`
}

// rpcMessagesSend stores the message; a live session reads it at its next prompt, so the result says stored.
func rpcMessagesSend(_ context.Context, raw []byte) (any, error) {
	var p messagesSendParams
	if err := json.Unmarshal(raw, &p); err != nil || strings.TrimSpace(p.From) == "" || strings.TrimSpace(p.Text) == "" {
		return nil, errors.New("params: from and text are required")
	}
	kind := subagents.MessageType(firstNonEmpty(p.Type, "note"))
	if !kind.IsValid() {
		return nil, fmt.Errorf("params: invalid type %q", p.Type)
	}
	sent, err := openCoordStore().SendMessage(subagents.Message{From: p.From, To: p.To, Type: kind, Text: p.Text})
	return map[string]any{"delivery": "stored", "message": sent}, err
}

type dispatchesStartParams struct {
	Task      string   `json:"task"`
	Agent     string   `json:"agent,omitempty"`
	Provider  string   `json:"provider,omitempty"`
	Profile   string   `json:"profile,omitempty"`
	Model     string   `json:"model,omitempty"`
	Runner    string   `json:"runner,omitempty"`
	Tier      string   `json:"tier,omitempty"`
	Effort    string   `json:"effort,omitempty"`
	Pool      string   `json:"pool,omitempty"`
	Fallback  string   `json:"fallback,omitempty"`
	Role      string   `json:"role,omitempty"`
	Timeout   string   `json:"timeout,omitempty"`
	Direct    bool     `json:"direct,omitempty"`
	Tools     *bool    `json:"tools,omitempty"`
	DryRun    bool     `json:"dry_run,omitempty"`
	Abilities []string `json:"abilities,omitempty"`
	Workdir   string   `json:"workdir,omitempty"` // absolute host directory; default is the serve process's directory
}

type dispatchCmdRunner func(ctx context.Context, args []string, stdin string) (stdout, stderr []byte, err error)

func runSelfDispatch(ctx context.Context, args []string, stdin string) ([]byte, []byte, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	var out, errOut bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), &out, &errOut
	err = cmd.Run()
	return out.Bytes(), errOut.Bytes(), err
}

func buildRPCDispatchArgs(p dispatchesStartParams) []string {
	mode := "--background"
	if p.DryRun {
		mode = "--dry-run"
	}
	args := []string{"agents", "dispatch", mode, "--format", "json"}
	pairs := [][2]string{
		{"--agent", p.Agent}, {"--provider", p.Provider}, {"--profile", p.Profile},
		{"--model", p.Model}, {"--runner", p.Runner}, {"--tier", p.Tier},
		{"--effort", p.Effort}, {"--pool", p.Pool}, {"--fallback", p.Fallback},
		{"--role", p.Role}, {"--timeout", p.Timeout}, {"--workdir", p.Workdir},
	}
	for _, f := range pairs {
		if f[1] != "" {
			args = append(args, f[0], f[1])
		}
	}
	if p.Direct {
		args = append(args, "--direct")
	}
	if p.Tools != nil {
		args = append(args, fmt.Sprintf("--tools=%t", *p.Tools))
	}
	for _, a := range p.Abilities {
		if a != "" {
			args = append(args, "--ability", a)
		}
	}
	return append(args, "--", "-")
}

// rpcDispatchesStart runs this binary's own dispatch, so a peer start is a local start in every respect.
func rpcDispatchesStart(ctx context.Context, raw []byte) (any, error) {
	return rpcDispatchesStartWith(ctx, raw, runSelfDispatch)
}

func rpcDispatchesStartWith(ctx context.Context, raw []byte, run dispatchCmdRunner) (any, error) {
	var p dispatchesStartParams
	if err := json.Unmarshal(raw, &p); err != nil || strings.TrimSpace(p.Task) == "" {
		return nil, errors.New("params: task is required")
	}
	if p.Workdir != "" {
		if info, err := os.Stat(p.Workdir); err != nil || !info.IsDir() || !filepath.IsAbs(p.Workdir) {
			return nil, errors.New("params: workdir must be an existing absolute directory on the host")
		}
	}
	out, errOut, err := run(ctx, buildRPCDispatchArgs(p), p.Task)
	if p.DryRun {
		return decodeDryRunPreview(out, errOut, err)
	}
	if err != nil {
		return nil, fmt.Errorf("dispatch: %s", firstNonEmpty(strings.TrimSpace(string(errOut)), err.Error()))
	}
	var report bgDispatchReport
	if err := json.Unmarshal(out, &report); err != nil {
		return nil, fmt.Errorf("dispatch: unreadable report: %w", err)
	}
	return report, nil
}

// decodeDryRunPreview keeps a valid preview even when dry-run exits non-zero because no route matched.
func decodeDryRunPreview(out, errOut []byte, runErr error) (dispatchPreview, error) {
	var preview dispatchPreview
	if len(bytes.TrimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &preview); err == nil {
			return preview, nil
		} else if runErr == nil {
			return dispatchPreview{}, fmt.Errorf("dispatch: unreadable preview: %w", err)
		}
	}
	if runErr != nil {
		return dispatchPreview{}, fmt.Errorf("dispatch: %s", firstNonEmpty(strings.TrimSpace(string(errOut)), runErr.Error()))
	}
	return dispatchPreview{}, errors.New("dispatch: empty dry-run preview")
}
