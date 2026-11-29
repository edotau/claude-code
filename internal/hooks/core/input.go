// Package core holds the hook types every module shares: Input, Result, Runner, exit codes and agent renderers.
package core

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/settings"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentid"
)

// Exit codes per the Claude Code hook contract.
const (
	ExitProceed = 0
	ExitBlock   = 2
)

// Input is the parsed hook stdin; nested tool fields resolve through the raw document.
type Input struct {
	SessionID           string `json:"session_id"`
	CWD                 string `json:"cwd"`
	TranscriptPath      string `json:"transcript_path"`
	ToolName            string `json:"tool_name"`
	HookEventName       string `json:"hook_event_name"`
	StopHookActive      bool   `json:"stop_hook_active"`
	Prompt              string `json:"prompt"`
	Source              string `json:"source"`
	AgentID             string `json:"agent_id"`
	PermissionMode      string `json:"permission_mode"`
	AgentTranscriptPath string `json:"agent_transcript_path"`
	Trigger             string `json:"trigger"`
	BackgroundTasks     int    `json:"-"` // length of the Stop payload's background_tasks array

	Raw     []byte `json:"-"`
	Invalid string `json:"-"` // why a non-empty payload could not be read or parsed; "" when it parsed
	doc     map[string]any
	agent   string
}

const (
	AgentClaude   = agentid.Claude
	AgentCodex    = agentid.Codex
	AgentCopilot  = agentid.Copilot
	AgentGemini   = agentid.Gemini // agy
	AgentOpencode = agentid.OpenCode
	AgentPi       = agentid.Pi
)

// harnessAgentKey is the payload field the in-process opencode and pi hosts set, with no HARNESS_HOOK_AGENT env.
const harnessAgentKey = "harness_agent"

// Agent uses the explicit hook agent, the opencode or pi payload key or Copilot's payload shape, defaulting to Claude.
func (in *Input) Agent() string {
	if in == nil || in.agent == "" {
		return AgentClaude
	}
	return in.agent
}

// ParseInput never errors: malformed stdin yields a zero Input with Invalid set, empty stdin a zero Input.
func ParseInput(r io.Reader) *Input { return ParseInputFor(r, os.Getenv(settings.AgentEnv)) }

// ParseInputFor parses as ParseInput with the hook agent given explicitly ("" = detect from the payload).
func ParseInputFor(r io.Reader, agent string) *Input {
	raw, err := io.ReadAll(r)
	if err != nil {
		return &Input{Raw: raw, Invalid: "read: " + err.Error(), agent: knownAgent(agent)}
	}
	in := &Input{Raw: raw}
	if err := json.Unmarshal(raw, &in.doc); err != nil {
		return unparsed(raw, agent, err)
	}
	if in.doc == nil { // stdin `null` unmarshals without error and leaves the map nil
		return unparsed(raw, agent, errNotObject)
	}
	in.agent = knownAgent(agent)
	if a := in.Nested(harnessAgentKey); a == AgentOpencode || a == AgentPi { // only these hosts write the key
		in.agent = a
	}
	in.readStrings()
	in.StopHookActive, _ = in.doc["stop_hook_active"].(bool)
	tasks, _ := in.doc["background_tasks"].([]any)
	in.BackgroundTasks = len(tasks)
	if _, ok := in.doc["sessionId"].(string); ok && in.HookEventName == "" {
		in.agent = AgentCopilot
	}
	in.Invalid = in.normalizeTool()
	return in
}

var errNotObject = errors.New("payload is not a JSON object")

// readStrings fills the string fields from their keys, falling back to Copilot's name when the key is empty.
func (in *Input) readStrings() {
	for _, f := range []struct {
		dst      *string
		key, alt string
	}{
		{&in.SessionID, "session_id", "sessionId"}, {&in.CWD, "cwd", "workingDirectory"},
		{&in.TranscriptPath, "transcript_path", "transcriptPath"}, {&in.ToolName, "tool_name", "toolName"},
		{&in.HookEventName, "hook_event_name", ""}, {&in.Prompt, "prompt", ""}, {&in.AgentID, "agent_id", ""},
		{&in.PermissionMode, "permission_mode", ""}, {&in.Source, "source", ""},
		{&in.AgentTranscriptPath, "agent_transcript_path", ""}, {&in.Trigger, "trigger", ""},
	} {
		if *f.dst = in.Nested(f.key); *f.dst == "" && f.alt != "" {
			*f.dst = in.Nested(f.alt)
		}
	}
}

// normalizeTool maps the host's tool arguments onto tool_input; non-empty is why present arguments are misshapen.
func (in *Input) normalizeTool() string {
	switch in.Agent() {
	case AgentCopilot:
		return in.normalizeToolArgs()
	case AgentGemini:
		return in.normalizeAgy()
	}
	return shapeError(in.doc, "tool_input")
}

// shapeError names field when doc holds it as something other than an object or null.
func shapeError(doc map[string]any, field string) string {
	switch doc[field].(type) {
	case nil, map[string]any:
		return ""
	}
	return field + ": not a JSON object"
}

// copilotArgs decodes toolArgs (an object, or a string holding one); blank, absent or null is no arguments.
func copilotArgs(v any) (map[string]any, string) {
	switch v := v.(type) {
	case nil:
		return nil, ""
	case map[string]any:
		return v, ""
	case string:
		var args map[string]any
		if strings.TrimSpace(v) == "" {
			return nil, ""
		}
		if err := json.Unmarshal([]byte(v), &args); err != nil {
			return nil, "toolArgs: " + err.Error()
		}
		return args, ""
	}
	return nil, "toolArgs: not a JSON object"
}

// knownAgent is agent when it names a supported hook agent, else "" (detect from the payload).
func knownAgent(agent string) string {
	if agentid.Known(agent) {
		return agent
	}
	return ""
}

// unparsed is the zero Input for stdin that is not a JSON object; empty stdin has no Invalid, as Stop may carry none.
func unparsed(raw []byte, agent string, err error) *Input {
	in := &Input{Raw: raw, agent: knownAgent(agent)} // the agent stays so a gate's block renders for it
	if len(bytes.TrimSpace(raw)) != 0 {
		in.Invalid = err.Error()
	}
	return in
}

// normalizeAgy reads agy's {toolCall:{name,args}, workspacePaths} payload as tool_name/tool_input/cwd.
func (in *Input) normalizeAgy() string {
	if paths, _ := in.doc["workspacePaths"].([]any); len(paths) > 0 && in.CWD == "" {
		in.CWD, _ = paths[0].(string)
	}
	in.SessionID = cmp.Or(in.SessionID, in.Nested("conversationId"))
	in.HookEventName = cmp.Or(in.HookEventName, in.Nested("hookEventName"))
	if active, _ := in.doc["continuationActive"].(bool); active {
		in.StopHookActive = true // a Stop hook already kept this turn going: it must not ask again
	}
	if _, ok := in.doc["toolCall"]; !ok { // the Claude shape: tool_name/tool_input are already read
		return shapeError(in.doc, "tool_input")
	}
	if bad := shapeError(in.doc, "toolCall"); bad != "" {
		return bad
	}
	call, _ := in.doc["toolCall"].(map[string]any)
	if bad := shapeError(call, "args"); bad != "" {
		return "toolCall." + bad
	}
	args, _ := call["args"].(map[string]any)
	input := map[string]any{}
	maps.Copy(input, args)
	if cmd, _ := args["CommandLine"].(string); cmd != "" {
		input["command"] = cmd
	}
	if path, _ := args["Path"].(string); path != "" {
		input["file_path"] = path
	}
	in.ToolName, _ = call["name"].(string)
	if name, ok := toolAliases[AgentGemini][in.ToolName]; ok { // handlers compare Claude's tool names
		in.ToolName = name
	}
	in.doc["tool_input"] = input
	return ""
}

// normalizeToolArgs lets every existing tool_input consumer read Copilot's string or object arguments.
func (in *Input) normalizeToolArgs() string {
	args, bad := copilotArgs(in.doc["toolArgs"])
	if bad == "" {
		bad = shapeError(in.doc, "tool_input")
	}
	if bad != "" {
		return bad
	}
	input, _ := in.doc["tool_input"].(map[string]any)
	if input == nil {
		input = args
	}
	if input == nil {
		return ""
	}
	if path := ToolPath(input); path != "" {
		input["file_path"] = paths.AnchorPath(path, in.CWD)
	}
	in.doc["tool_input"] = input
	return ""
}

// patchKeys are the tool_input keys an apply_patch body arrives under: opencode's, then codex's.
var patchKeys = []string{"patchText", "patch", "input", "command"}

// ToolPath is a single-file edit tool's file: file_path (Claude, Gemini), filePath (OpenCode) or path (Copilot).
func ToolPath(input map[string]any) string {
	for _, key := range []string{"file_path", "filePath", "path"} {
		if path, _ := input[key].(string); path != "" {
			return path
		}
	}
	return ""
}

// EditedPaths are the files an edit tool call changes, in every agent's shape; a shell command edits none here.
func (in *Input) EditedPaths() []textutil.FileEdit {
	if strings.EqualFold(in.ToolName, "bash") {
		return nil
	}
	for _, key := range patchKeys {
		text := in.Nested("tool_input", key)
		if key == "command" {
			text = in.ToolCommand()
		}
		if edits := textutil.PatchEdits(text); len(edits) > 0 {
			return edits
		}
	}
	if path := ToolPath(in.ToolInput()); path != "" {
		return []textutil.FileEdit{{Path: path, Kind: textutil.PatchUpdate}}
	}
	return nil
}

// toolAliases maps an agent's tool names to Claude's; renderers map back (CopilotJSON, agyGateTools, codexMatcher).
var toolAliases = map[string]map[string]string{
	AgentCodex:   {"apply_patch": "Edit"},
	AgentCopilot: {"create": "Write", "view": "Read"},
	AgentGemini:  {"run_command": "Bash", "write_file": "Write", "edit_file": "Edit", "read_file": "Read"},
}

// CanonicalTool is ToolName under Claude's name, the one hookspec matchers select on; handlers still read ToolName.
func (in *Input) CanonicalTool() string {
	if name, ok := toolAliases[in.Agent()][in.ToolName]; ok {
		return name
	}
	return in.ToolName
}

// Field is a top-level key of the raw hook document; nil when absent.
func (in *Input) Field(key string) any { return in.doc[key] }

func (in *Input) Nested(path ...string) string {
	cur := any(in.doc)
	for _, k := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = m[k]
	}
	s, _ := cur.(string)
	return s
}

// ToolInput returns the decoded tool arguments, or nil when absent.
func (in *Input) ToolInput() map[string]any {
	input, _ := in.doc["tool_input"].(map[string]any)
	return input
}

// WithToolField is a copy of in whose tool_input has key set to value; in is unchanged.
func (in *Input) WithToolField(key, value string) *Input {
	c := *in
	c.doc = maps.Clone(in.doc)
	input := in.CloneToolInput()
	if input == nil {
		input = map[string]any{}
	}
	input[key] = value
	c.doc["tool_input"] = input
	return &c
}

// CloneToolInput preserves arguments while allowing a hook to replace individual keys.
func (in *Input) CloneToolInput() map[string]any {
	return maps.Clone(in.ToolInput())
}

// ToolCommand is the Bash command under tool_input (a top-level .command is the fallback).
func (in *Input) ToolCommand() string {
	if c := in.Nested("tool_input", "command"); c != "" {
		return c
	}
	return in.Nested("command")
}

// SubagentID names the subagent a SubagentStop belongs to: agent_id, else the id in agent-<id>.jsonl.
func (in *Input) SubagentID() string {
	if in.AgentID != "" {
		return in.AgentID
	}
	if id := in.Nested("agentId"); id != "" {
		return id
	}
	base := strings.TrimSuffix(filepath.Base(in.AgentTranscriptPath), ".jsonl")
	for _, p := range []string{"agent-", "agent_"} {
		if rest, ok := strings.CutPrefix(base, p); ok {
			return strings.TrimSuffix(rest, "_transcript")
		}
	}
	return ""
}

// ToolResponseText is tool_response as text: a bare string for most tools, an object with a text leaf for some.
func (in *Input) ToolResponseText() string {
	for _, path := range [][]string{{"tool_response"}, {"tool_response", "output"}, {"tool_response", "content"}} {
		if s := in.Nested(path...); s != "" {
			return s
		}
	}
	return ""
}

// ToolFailed reports that the payload states a Codex or Copilot tool call failed; unstated outcomes read as success.
func (in *Input) ToolFailed() bool {
	if t := in.Nested("toolResult", "resultType"); t != "" {
		return t != "success"
	}
	if m, ok := in.doc["tool_response"].(map[string]any); ok && (m["success"] == false || m["is_error"] == true) {
		return true
	}
	return strings.HasPrefix(in.ToolResponseText(), "apply_patch verification failed")
}

// ContextCapChars stays under Claude Code's 10,000-char additionalContext ceiling (larger payloads are dropped).
const ContextCapChars = 9500

// specsByName indexes the static hookspec registry once per process, keeping the first entry per name.
var specsByName = sync.OnceValue(func() map[string]settings.EventSpec {
	m := map[string]settings.EventSpec{}
	for _, s := range settings.Specs() {
		if _, dup := m[s.Name]; !dup {
			m[s.Name] = s
		}
	}
	return m
})

// SpecOf is the hookspec entry for a module; false when unknown.
func SpecOf(name string) (settings.EventSpec, bool) {
	s, ok := specsByName()[name]
	return s, ok
}

// HookMargin is how long before the dispatcher's budget timer a handler's own deadline expires; a test seam.
var HookMargin = time.Second

// HookContext gives subprocesses the budget less HookMargin (or half it), so a handler fails open before an overrun.
func HookContext(name string) (context.Context, context.CancelFunc) {
	spec, ok := SpecOf(name)
	if !ok {
		panic("unknown hook: " + name)
	}
	budget := spec.Budget - HookMargin
	if budget <= 0 {
		budget = spec.Budget / 2
	}
	return context.WithTimeout(context.Background(), budget)
}

// SpawnTools are Claude Code's subagent-spawn tool names (Agent; Task on older builds).
var SpawnTools = map[string]bool{"Agent": true, "Task": true}
