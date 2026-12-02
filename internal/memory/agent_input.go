package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/dev/transcript"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// Agent sources whose sessions have no Claude-shaped transcript of their own.
const (
	SourceOpencode = "opencode"
	SourceCopilot  = "copilot"
	SourceCodex    = "codex"
)

const exportTimeout = 15 * time.Second

// exportMaxBytes caps `opencode export` output; a var so tests shrink it without writing 65 MiB.
var exportMaxBytes int64 = 64 << 20

// opencodeExport runs `opencode export <id>` in cwd; a seam so tests feed recorded bytes.
var opencodeExport = func(sessionID, cwd string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), exportTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "opencode", "export", sessionID)
	cmd.Dir = cwd
	proc.OwnGroup(cmd) // the timeout kills the export's whole group, so a grandchild cannot hold the pipe open
	cmd.WaitDelay = proc.ExecWaitDelay
	_ = os.MkdirAll(agentTranscriptDir(), 0o700)                    // pruneSeen ages out a file a killed hook leaves here
	out, err := os.CreateTemp(agentTranscriptDir(), "export-*.tmp") // a file: opencode exits before a pipe drains
	if err != nil {
		return nil, err
	}
	defer func() { _ = out.Close(); _ = os.Remove(out.Name()) }()
	cmd.Stdout = out
	defer func() { // a child the exporter left behind holds the file open: end its group with the export
		if cmd.Process != nil {
			_ = proc.SignalGroup(cmd.Process.Pid, syscall.SIGKILL)
		}
	}()
	maxBytes := exportMaxBytes
	watchDone := make(chan struct{})
	go func() { // the size cap a pipe's reader used to enforce: stop the export once the file passes it
		defer close(watchDone)
		t := time.NewTicker(50 * time.Millisecond)
		defer t.Stop()
		for {
			if info, err := out.Stat(); err == nil && info.Size() > maxBytes {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	defer func() { cancel(); <-watchDone }()
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	if info, err := out.Stat(); err != nil || info.Size() > maxBytes {
		return nil, os.ErrInvalid
	}
	return os.ReadFile(out.Name())
}

type exportKey struct{ sessionID, cwd string }

// exportMemos holds the live MemoizeExport scopes; each lives for one finished run, never across runs.
var exportMemos sync.Map

type exportMemo struct {
	mu   sync.Mutex
	data []byte
}

// MemoizeExport shares one successful opencode export per (session, cwd) until release; a failed one is retried.
func MemoizeExport(sessionID, cwd string) (release func()) {
	k, m := exportKey{sessionID, cwd}, &exportMemo{}
	exportMemos.Store(k, m)
	return func() { exportMemos.CompareAndDelete(k, m) } // an overlapping run's newer scope stays
}

func exportFor(sessionID, cwd string) ([]byte, error) {
	v, ok := exportMemos.Load(exportKey{sessionID, cwd})
	if !ok {
		return opencodeExport(sessionID, cwd)
	}
	m := v.(*exportMemo)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data != nil {
		return m.data, nil
	}
	data, err := opencodeExport(sessionID, cwd)
	if err == nil {
		m.data = data
	}
	return data, err
}

// SynthAgentTranscript writes a Claude-shaped transcript for an opencode, copilot or codex session; !ok fails open.
func SynthAgentTranscript(source, sessionID, cwd, transcriptPath string) (path string, ok bool) {
	var at agentTranscript
	var err error
	switch {
	case sessionID == "":
		return "", false
	case source == SourceOpencode:
		var data []byte
		if data, err = exportFor(sessionID, cwd); err == nil {
			at, err = loadOpencodeExport(data)
		}
	case source == SourceCopilot:
		// copilotEventsFrom turns an open error into no events; check the open here so it fails open instead.
		if err = canOpen(transcriptPath); err == nil {
			at = loadCopilotEvents(copilotEventsFrom(transcriptPath, cwd))
		}
	case source == SourceCodex:
		at, err = loadCodexRollout(transcriptPath, cwd)
	default:
		return "", false
	}
	if err != nil {
		return "", false
	}
	path, err = writeSynthTranscript(sessionID, at)
	if err != nil {
		return "", false
	}
	return path, true
}

// canOpen reports whether path opens for reading.
func canOpen(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return f.Close()
}

// writeSynthTranscript writes one Claude-shaped Edit line per edit plus the final text; the path is stable per session.
func writeSynthTranscript(sessionID string, at agentTranscript) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for i := 0; i < at.Edits; i++ {
		p := ""
		if len(at.EditedPaths) > 0 {
			p = at.EditedPaths[i%len(at.EditedPaths)]
		}
		_ = enc.Encode(synthLine("tool_use", map[string]any{"name": "Edit", "input": map[string]any{"file_path": p}}))
	}
	if at.FinalText != "" {
		_ = enc.Encode(synthLine("text", map[string]any{"text": at.FinalText}))
	}
	dest := filepath.Join(agentTranscriptDir(), filepath.Base(sessionID)+".jsonl")
	_, err := paths.WriteIfChanged(dest, buf.Bytes(), 0o600)
	return dest, err
}

// agentTranscriptDir holds synthesized transcripts; pruneSeen ages them out.
func agentTranscriptDir() string { return filepath.Join(paths.MemoryStateDir(), "agent-transcripts") }

func synthLine(kind string, block map[string]any) map[string]any {
	block["type"] = kind
	return map[string]any{"type": "assistant", "message": map[string]any{"content": []any{block}}}
}

// codexRec is the part of one codex rollout line the loader reads (observed on codex-cli 0.166.0).
type codexRec struct {
	Type    string `json:"type"`
	Payload struct {
		Type      string          `json:"type"`
		Role      string          `json:"role"`
		CallID    string          `json:"call_id"`
		Input     string          `json:"input"`
		Arguments string          `json:"arguments"`
		Output    json.RawMessage `json:"output"`
		Content   []codexPart     `json:"content"`
	} `json:"payload"`
}

// codexPart is one content part of a codex message.
type codexPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// loadCodexRollout counts a rollout's patch-header edits (not "Script failed" calls) and keeps the last assistant text.
func loadCodexRollout(path, cwd string) (agentTranscript, error) {
	f, err := os.Open(path)
	if err != nil {
		return agentTranscript{}, err
	}
	defer f.Close()
	var order []string
	edits, failed := map[string][]string{}, map[string]bool{}
	b := &pathBuilder{seen: map[string]bool{}}
	err = transcript.EachLine(f, func(line []byte) {
		var rec codexRec
		if json.Unmarshal(line, &rec) != nil || rec.Type != "response_item" {
			return
		}
		p := rec.Payload
		switch p.Type {
		case "custom_tool_call", "function_call":
			order = append(order, p.CallID)
			edits[p.CallID] = append(edits[p.CallID], patchPaths(strings.ReplaceAll(p.Input+p.Arguments, `\n`, "\n"), cwd)...)
		case "custom_tool_call_output", "function_call_output":
			failed[p.CallID] = codexCallFailed(p.Output)
		case "message":
			if t := lastAssistantText(p.Role, p.Content); t != "" {
				b.out.FinalText = t
			}
		}
	})
	countCodexEdits(b, order, edits, failed)
	return b.done(), err
}

// lastAssistantText is the last non-empty output_text part of an assistant message, "" for any other role.
func lastAssistantText(role string, parts []codexPart) string {
	text := ""
	for _, c := range parts {
		if role == "assistant" && c.Type == "output_text" && c.Text != "" {
			text = c.Text
		}
	}
	return text
}

// countCodexEdits counts each call's patch paths in call order, skipping failed calls; a repeated call id counts once.
func countCodexEdits(b *pathBuilder, order []string, edits map[string][]string, failed map[string]bool) {
	for _, id := range order {
		for _, e := range edits[id] {
			if !failed[id] {
				b.edit(e)
			}
		}
		delete(edits, id)
	}
}

// codexCallFailed reports a tool output whose first text part starts "Script failed" (string or part-list output).
func codexCallFailed(raw json.RawMessage) bool {
	var parts []struct {
		Text string `json:"text"`
	}
	var text string
	if json.Unmarshal(raw, &parts) == nil && len(parts) > 0 {
		text = parts[0].Text
	} else {
		_ = json.Unmarshal(raw, &text) // a non-string output leaves text empty: not a failure
	}
	return strings.HasPrefix(text, "Script failed")
}

// patchPaths are the files an apply_patch body names, made absolute against cwd.
func patchPaths(text, cwd string) []string {
	var out []string
	for _, e := range textutil.PatchEdits(text) {
		if e.Kind == textutil.PatchMove {
			continue
		}
		p := e.Path
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		out = append(out, p)
	}
	return out
}

// copilotRec is the part of one events.jsonl line the loader reads.
type copilotRec struct {
	Type string `json:"type"`
	Data struct {
		ToolCallID string          `json:"toolCallId"`
		ToolName   string          `json:"toolName"`
		Arguments  json.RawMessage `json:"arguments"`
		Content    string          `json:"content"`
		Success    bool            `json:"success"`
		FileEdits  []struct {
			Path string `json:"path"`
		} `json:"fileEdits"`
	} `json:"data"`
}

// copilotStart is one tool.execution_start with its call id, so a failed completion can drop it.
type copilotStart struct {
	id  string
	evs []copilotEvent
}

// copilotEventsFrom reads events.jsonl: completed fileEdits, else the starts whose completion did not fail.
func copilotEventsFrom(path, cwd string) []copilotEvent {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	sc := &copilotScan{cwd: cwd, failed: map[string]bool{}}
	_ = transcript.EachLine(f, func(line []byte) {
		var rec copilotRec
		if json.Unmarshal(line, &rec) == nil {
			sc.add(rec)
		}
	})
	return sc.events()
}

// copilotScan accumulates an events.jsonl's messages, tool starts, completed file edits and failed call ids.
type copilotScan struct {
	cwd          string
	texts, done  []copilotEvent
	starts       []copilotStart
	failed       map[string]bool
	sawFileEdits bool
}

func (sc *copilotScan) add(rec copilotRec) {
	switch rec.Type {
	case "assistant.message":
		sc.texts = append(sc.texts, copilotEvent{typ: rec.Type, content: rec.Data.Content})
	case "tool.execution_start":
		sc.starts = append(sc.starts, copilotStart{id: rec.Data.ToolCallID, evs: copilotToolEvents(rec.Data.ToolName, rec.Data.Arguments, sc.cwd)})
	case "tool.execution_complete":
		if !rec.Data.Success {
			if rec.Data.ToolCallID != "" {
				sc.failed[rec.Data.ToolCallID] = true
			}
			return
		}
		sc.sawFileEdits = sc.sawFileEdits || len(rec.Data.FileEdits) > 0
		for _, fe := range rec.Data.FileEdits {
			sc.done = append(sc.done, copilotEvent{typ: "tool.execution_start", toolName: "edit", arguments: map[string]any{"path": fe.Path}})
		}
	}
}

// events is the messages plus the completed file edits when any exist, else the starts of calls that did not fail.
func (sc *copilotScan) events() []copilotEvent {
	if sc.sawFileEdits {
		return append(sc.texts, sc.done...)
	}
	for _, s := range sc.starts {
		if !sc.failed[s.id] {
			sc.texts = append(sc.texts, s.evs...)
		}
	}
	return sc.texts
}

func copilotToolEvents(tool string, raw json.RawMessage, cwd string) []copilotEvent {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		var args map[string]any
		_ = json.Unmarshal(raw, &args)
		return []copilotEvent{{typ: "tool.execution_start", toolName: tool, arguments: args}}
	}
	var out []copilotEvent
	for _, p := range patchPaths(text, cwd) {
		out = append(out, copilotEvent{typ: "tool.execution_start", toolName: tool, arguments: map[string]any{"path": p}})
	}
	return out
}

// agentTranscript is what memory-update/memory-end/format-stop need from a non-Claude session.
type agentTranscript struct {
	Edits       int
	EditedPaths []string // unique, sorted
	FinalText   string
}

var opencodeEditTools = map[string]bool{"write": true, "edit": true, "patch": true, "multiedit": true}

// copilotEditTools are Copilot CLI editor tool names; create and edit verified live (1.0.105), the rest are guesses.
var copilotEditTools = map[string]bool{"edit": true, "create": true, "write": true, "str_replace_editor": true, "apply_patch": true}

// pathBuilder dedups edited paths while counting every edit call.
type pathBuilder struct {
	seen map[string]bool
	out  agentTranscript
}

func (b *pathBuilder) edit(path string) {
	b.out.Edits++
	if path != "" && !b.seen[path] {
		b.seen[path] = true
		b.out.EditedPaths = append(b.out.EditedPaths, path)
	}
}

func (b *pathBuilder) done() agentTranscript {
	sort.Strings(b.out.EditedPaths)
	return b.out
}

// loadOpencodeExport parses `opencode export <id>` JSON; final text is the last assistant text part.
func loadOpencodeExport(data []byte) (agentTranscript, error) {
	var doc struct {
		Messages []struct {
			Info struct {
				Role string `json:"role"`
			} `json:"info"`
			Parts []struct {
				Type  string `json:"type"`
				Tool  string `json:"tool"`
				Text  string `json:"text"`
				State struct {
					Status string `json:"status"`
					Input  struct {
						FilePath string `json:"filePath"`
					} `json:"input"`
				} `json:"state"`
			} `json:"parts"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return agentTranscript{}, fmt.Errorf("opencode export: %w", err)
	}
	b := &pathBuilder{seen: map[string]bool{}}
	for _, m := range doc.Messages {
		if m.Info.Role != "assistant" {
			continue
		}
		for _, p := range m.Parts {
			switch {
			case p.Type == "tool" && opencodeEditTools[strings.ToLower(p.Tool)] && p.State.Status == "completed":
				b.edit(p.State.Input.FilePath)
			case p.Type == "text" && p.Text != "":
				b.out.FinalText = p.Text
			}
		}
	}
	return b.done(), nil
}

// copilotEvent is the normalized event read from a Copilot events.jsonl.
type copilotEvent struct {
	typ       string // "tool.execution_start" or "assistant.message"
	toolName  string
	arguments map[string]any
	content   string
}

// loadCopilotEvents folds normalized Copilot events into transcript data.
func loadCopilotEvents(events []copilotEvent) agentTranscript {
	b := &pathBuilder{seen: map[string]bool{}}
	for _, e := range events {
		switch {
		case e.typ == "tool.execution_start" && copilotEditTools[strings.ToLower(e.toolName)]:
			b.edit(copilotArgPath(e.arguments))
		case e.typ == "assistant.message" && e.content != "":
			b.out.FinalText = e.content
		}
	}
	return b.done()
}

func copilotArgPath(args map[string]any) string {
	for _, k := range []string{"path", "filePath", "file_path"} {
		if s, ok := args[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}
