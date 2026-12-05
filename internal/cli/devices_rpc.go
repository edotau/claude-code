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
	Task     string `json:"task"`
	Agent    string `json:"agent,omitempty"`
	Provider string `json:"provider,omitempty"`
	Profile  string `json:"profile,omitempty"`
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
	Workdir  string `json:"workdir,omitempty"` // absolute host directory; default is the serve process's directory
}

// rpcDispatchesStart runs this binary's own background dispatch, so a peer start is a local start in every respect.
func rpcDispatchesStart(ctx context.Context, raw []byte) (any, error) {
	var p dispatchesStartParams
	if err := json.Unmarshal(raw, &p); err != nil || strings.TrimSpace(p.Task) == "" {
		return nil, errors.New("params: task is required")
	}
	if p.Workdir != "" {
		if info, err := os.Stat(p.Workdir); err != nil || !info.IsDir() || !filepath.IsAbs(p.Workdir) {
			return nil, errors.New("params: workdir must be an existing absolute directory on the host")
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	args := []string{"agents", "dispatch", "--background", "--format", "json"}
	for _, f := range [][2]string{{"--agent", p.Agent}, {"--provider", p.Provider}, {"--profile", p.Profile},
		{"--model", p.Model}, {"--effort", p.Effort}, {"--workdir", p.Workdir}} {
		if f[1] != "" {
			args = append(args, f[0], f[1])
		}
	}
	cmd := exec.CommandContext(ctx, exe, append(args, "--", "-")...)
	var out, errOut bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(p.Task), &out, &errOut
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("dispatch: %s", firstNonEmpty(strings.TrimSpace(errOut.String()), err.Error()))
	}
	var report bgDispatchReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		return nil, fmt.Errorf("dispatch: unreadable report: %w", err)
	}
	return report, nil
}
