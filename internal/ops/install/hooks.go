package install

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// AgentHooks is one agent's own hook file; claude has none here because its hooks live in settings.json.
type AgentHooks struct {
	Agent route.AgentID
	Home  string // the agent's config directory; without it the machine has no such agent and the file is left out
	Path  string
}

// geminiHooksKey is the section of Antigravity's hooks.json this install owns; every other key stays.
const geminiHooksKey = "claude-code"

// hookPlaceholder is where the opencode plugin template names the hook binary.
const hookPlaceholder = "__HOOK_BINARY__"

// agentEvents are the events each agent fires that a hook module can declare, in the order the file lists them.
var agentEvents = map[route.AgentID][]event.HookEvent{
	route.AgentCodex: {
		event.SessionStart, event.UserPromptSubmit, event.PreToolUse, event.PostToolUse,
		event.SubagentStart, event.SubagentStop, event.PreCompact, event.Stop, event.SessionEnd,
	},
	route.AgentCopilot: {
		event.SessionStart, event.UserPromptSubmit, event.PreToolUse, event.PostToolUse, event.PostToolUseFailure,
		event.SubagentStart, event.SubagentStop, event.PreCompact, event.Stop, event.SessionEnd,
	},
}

// timedHook is one command entry of a codex or Antigravity hooks.json; Timeout is in seconds.
type timedHook struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

type geminiMatcherGroup struct {
	Matcher string      `json:"matcher"`
	Hooks   []timedHook `json:"hooks"`
}

type codexGroup struct {
	Hooks []timedHook `json:"hooks"`
}

// copilotHook is one entry of a file under ~/.copilot/hooks.
type copilotHook struct {
	Type       string `json:"type"`
	Bash       string `json:"bash"`
	TimeoutSec int    `json:"timeoutSec"`
}

// hookTimeout is how many seconds an agent waits for one event, above its modules' deadlines (Stop formats files).
func hookTimeout(ev event.HookEvent) int {
	switch ev {
	case event.Stop:
		return 20
	case event.PostToolUse, event.UserPromptSubmit, event.HookEvent("PreInvocation"):
		return 15
	}
	return 10
}

// SyncAgentHooks plans, and unless dryRun applies, the hook file of each agent in o.AgentHooks.
func SyncAgentHooks(ctx context.Context, o Options, dryRun bool) []Step {
	steps := planAgentHooks(ctx, o)
	if dryRun {
		return steps
	}
	return execute(ctx, o, steps)
}

// planAgentHooks returns one step per agent whose config directory exists; Unchanged means the file is current.
func planAgentHooks(ctx context.Context, o Options) []Step {
	var steps []Step
	for _, h := range o.AgentHooks {
		if info, err := os.Stat(h.Home); err != nil || !info.IsDir() {
			continue
		}
		step := Step{Kind: KindHooks, Name: string(h.Agent), Path: h.Path, Status: Install}
		if have, err := os.ReadFile(h.Path); err == nil {
			step.Status = Replace
			if want, err := agentHookFile(ctx, o, h, have); err == nil && bytes.Equal(want, have) {
				step.Status = Unchanged
			}
		}
		steps = append(steps, step)
	}
	return steps
}

// syncAgentHooks writes the agent's hook file when it differs, after a backup of the one it replaces.
func syncAgentHooks(ctx context.Context, o Options, s *Step) error {
	i := slices.IndexFunc(o.AgentHooks, func(h AgentHooks) bool { return string(h.Agent) == s.Name })
	if i < 0 {
		return fmt.Errorf("no hook file is configured for agent %q", s.Name)
	}
	have, readErr := os.ReadFile(s.Path)
	want, err := agentHookFile(ctx, o, o.AgentHooks[i], have)
	if err != nil {
		return err
	}
	s.Bytes = int64(len(want))
	if readErr == nil && bytes.Equal(have, want) {
		s.Status = Unchanged
		return nil
	}
	mode := os.FileMode(0o644)
	if readErr == nil {
		s.Status = Replace // the plan may have read the file as current before the hook binary was rebuilt
		if info, err := os.Stat(s.Path); err == nil {
			mode = info.Mode().Perm()
		}
		backup, err := backupFile(o, s.Path, s.Name+"-"+filepath.Base(s.Path))
		if err != nil {
			return err
		}
		s.Reason = "backup: " + backup
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
		return err
	}
	return fsx.WriteAtomic(s.Path, want, mode)
}

// agentHookFile is the bytes the agent's hook file should hold, given the bytes it holds now.
func agentHookFile(ctx context.Context, o Options, h AgentHooks, have []byte) ([]byte, error) {
	hook := o.installedPath("hookd")
	if h.Agent == route.AgentOpencode {
		quoted, err := json.Marshal(hook)
		if err != nil {
			return nil, err
		}
		return bytes.ReplaceAll(assets.OpencodePlugin(), []byte(`"`+hookPlaceholder+`"`), quoted), nil
	}
	home, _ := os.UserHomeDir()
	command := "CLAUDE_CODE_HOOK_AGENT=" + string(h.Agent) + " " + shellPath(hook, home)
	if len(bytes.TrimSpace(have)) > 0 && !json.Valid(have) {
		// A file that does not parse is replaced only under Force; otherwise it is left for its owner to repair.
		if !o.Force {
			return nil, fmt.Errorf("%s is not valid JSON; --force replaces it", filepath.Base(h.Path))
		}
		have = nil
	}
	switch h.Agent {
	case route.AgentCodex:
		return codexHooks(have, command, filepath.Base(hook), declaredEvents(ctx, o, h.Agent))
	case route.AgentCopilot:
		return copilotHooks(command, declaredEvents(ctx, o, h.Agent))
	case route.AgentGemini:
		return geminiHooks(have, command)
	}
	return nil, fmt.Errorf("agent %q has no hook file layout", h.Agent)
}

// declaredEvents narrows the agent's events to those the installed hook binary declares; without it, all of them.
func declaredEvents(ctx context.Context, o Options, agent route.AgentID) []event.HookEvent {
	cat, ok := hookCatalog(ctx, o)
	if !ok {
		return agentEvents[agent]
	}
	var out []event.HookEvent
	for _, ev := range agentEvents[agent] {
		if slices.ContainsFunc(cat.Events, func(c event.CatalogEvent) bool { return c.Event == ev }) {
			out = append(out, ev)
		}
	}
	return out
}

// geminiHooks is have with this install's section set; SessionStart and Stop take no matcher in Antigravity.
func geminiHooks(have []byte, command string) ([]byte, error) {
	doc := map[string]any{}
	if len(bytes.TrimSpace(have)) > 0 {
		if err := json.Unmarshal(have, &doc); err != nil {
			return nil, err
		}
	}
	entry := func(ev event.HookEvent) timedHook {
		return timedHook{Type: "command", Command: command + " " + string(ev), Timeout: hookTimeout(ev)}
	}
	tools := func(ev event.HookEvent) []geminiMatcherGroup {
		matcher := "run_command|write_file|edit_file"
		if ev == event.PreToolUse {
			matcher += "|read_file|view_file|read_url"
		}
		return []geminiMatcherGroup{{Matcher: matcher, Hooks: []timedHook{entry(ev)}}}
	}
	doc[geminiHooksKey] = map[string]any{
		string(event.SessionStart): []timedHook{entry(event.SessionStart)},
		"PreInvocation":            []timedHook{entry(event.HookEvent("PreInvocation"))},
		string(event.PreToolUse):   tools(event.PreToolUse),
		string(event.PostToolUse):  tools(event.PostToolUse),
		string(event.Stop):         []timedHook{entry(event.Stop)},
	}
	return append(encode(doc, "", "  "), '\n'), nil
}

// copilotHooks is the whole file: this install owns it. PascalCase keys make copilot send Claude's payload shape.
func copilotHooks(command string, events []event.HookEvent) ([]byte, error) {
	hooks := map[string][]copilotHook{}
	for _, ev := range events {
		key := string(ev)
		if ev == event.SubagentStart {
			key = "subagentStart" // the one event copilot has no PascalCase spelling for
		}
		// copilot denies a tool call whose preToolUse hook exits non-zero, so a missing binary must not fail.
		bash := command + " " + string(ev) + " || true"
		hooks[key] = []copilotHook{{Type: "command", Bash: bash, TimeoutSec: hookTimeout(ev)}}
	}
	doc := struct {
		Version int                      `json:"version"`
		Hooks   map[string][]copilotHook `json:"hooks"`
	}{Version: 1, Hooks: hooks}
	return append(encode(doc, "", "  "), '\n'), nil
}

// errCodexLayout means hooks.json is valid JSON that codex's hook layout does not describe.
var errCodexLayout = errors.New("hooks.json does not have codex's layout: an object whose hooks hold arrays of groups")

// codexDoc is a codex hooks.json opened for an edit of the handlers that run the hook binary.
type codexDoc struct {
	top    []member
	at     int                          // index of "hooks" in top; -1 when the file has none
	groups map[string][]json.RawMessage // per event, the groups other tools own
	order  []string                     // event keys in file order
}

// codexHooks is have with every handler that runs the hook binary replaced by one group per event; others stay.
func codexHooks(have []byte, command, binary string, events []event.HookEvent) ([]byte, error) {
	doc, err := openCodex(have, binary)
	if err != nil {
		return nil, errCodexLayout
	}
	for _, ev := range events {
		key := string(ev)
		if _, listed := doc.groups[key]; !listed {
			doc.order = append(doc.order, key)
		}
		handler := timedHook{Type: "command", Command: command + " " + key, Timeout: hookTimeout(ev)}
		own := json.RawMessage(encode(codexGroup{Hooks: []timedHook{handler}}, "", ""))
		doc.groups[key] = append([]json.RawMessage{own}, doc.groups[key]...)
	}
	var hooks []member
	for _, key := range doc.order {
		if len(doc.groups[key]) > 0 {
			hooks = append(hooks, member{key, writeArray(doc.groups[key], "", 0)})
		}
	}
	block := member{"hooks", writeObject(hooks, "", 0)}
	if doc.at >= 0 {
		doc.top[doc.at] = block
	} else {
		doc.top = append(doc.top, block)
	}
	var out bytes.Buffer
	if err := json.Indent(&out, writeObject(doc.top, "", 0), "", "  "); err != nil {
		return nil, err
	}
	return append(out.Bytes(), '\n'), nil
}

// openCodex reads have and drops, per event, the handlers that run binary; an empty file is an empty document.
func openCodex(have []byte, binary string) (codexDoc, error) {
	doc := codexDoc{at: -1, groups: map[string][]json.RawMessage{}}
	if len(bytes.TrimSpace(have)) == 0 {
		return doc, nil
	}
	var err error
	if doc.top, err = members(have); err != nil {
		return doc, err
	}
	doc.at = slices.IndexFunc(doc.top, func(m member) bool { return m.key == "hooks" })
	if doc.at < 0 {
		return doc, nil
	}
	hooks, err := members(doc.top[doc.at].val)
	if err != nil {
		return doc, err
	}
	for _, m := range hooks {
		if doc.groups[m.key], err = foreignGroups(m.val, binary); err != nil {
			return doc, err
		}
		doc.order = append(doc.order, m.key)
	}
	return doc, nil
}

// foreignGroups is one event's groups without the handlers that run binary; a group left with none is dropped.
func foreignGroups(raw json.RawMessage, binary string) ([]json.RawMessage, error) {
	groups, err := elements(raw)
	if err != nil {
		return nil, err
	}
	var kept []json.RawMessage
	for _, group := range groups {
		ms, err := members(group)
		if err != nil {
			return nil, err
		}
		at := slices.IndexFunc(ms, func(m member) bool { return m.key == "hooks" })
		if at < 0 {
			kept = append(kept, group)
			continue
		}
		handlers, err := elements(ms[at].val)
		if err != nil {
			return nil, err
		}
		handlers = slices.DeleteFunc(handlers, func(h json.RawMessage) bool { return runsBinary(h, binary) })
		if len(handlers) == 0 {
			continue
		}
		ms[at].val = writeArray(handlers, "", 0)
		kept = append(kept, writeObject(ms, "", 0))
	}
	return kept, nil
}

// runsBinary reports whether a handler's command runs the hook binary, whatever arguments an older install gave it.
func runsBinary(handler json.RawMessage, binary string) bool {
	var h struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(handler, &h) != nil || !strings.Contains(h.Command, binary) {
		return false
	}
	_, runs := event.SettingsHook{Command: h.Command}.EventArg(binary)
	return runs
}
