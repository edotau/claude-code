package agent

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/providers"
)

var personaNameRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`) })

func personaName(p *Schema) string {
	if p == nil {
		return ""
	}
	return p.Name
}

// loadSchema resolves ref: a bare name is <config dir>/agents/<name>.md, anything else is a file path.
func loadSchema(ref string) (*Schema, error) {
	path, err := schemaPath(ref)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("persona %q: %w", ref, err)
	}
	fm, body := textutil.ParseFrontmatter(string(raw))
	str := func(k string) string { s, _ := fm[k].(string); return strings.TrimSpace(s) }
	p := &Schema{Name: str("name"), Description: str("description"), Prompt: body, Model: str("model"),
		Agent: str("agent"), Profile: str("profile"), Effort: str("effort")}
	if _, old := fm["runner"]; old {
		return nil, fmt.Errorf("persona %q: frontmatter key runner is now agent", ref)
	}
	if p.Name == "" {
		p.Name = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	if !personaNameRE().MatchString(p.Name) {
		return nil, fmt.Errorf("persona %q: name %q is not a valid agent name", ref, p.Name)
	}
	if strings.TrimSpace(p.Prompt) == "" {
		return nil, fmt.Errorf("persona %q: %s has no body to use as the prompt", ref, path)
	}
	p.Tools, err = schemaTools(fm["tools"])
	if err = cmp.Or(err, checkPersonaModel(p)); err != nil { // front-matter model: <profile>:<id> is refused
		return nil, fmt.Errorf("persona %q: %w", ref, err)
	}
	if n, ok := fm["maxTurns"].(int); ok && n > 0 {
		p.MaxTurns = n
	}
	return p, nil
}

func schemaPath(ref string) (string, error) {
	if strings.ContainsAny(ref, `/\`) || strings.HasSuffix(ref, ".md") {
		return ref, nil
	}
	if !personaNameRE().MatchString(ref) {
		return "", fmt.Errorf("persona %q: not a valid agent name", ref)
	}
	return filepath.Join(paths.ConfigDir(), "agents", ref+".md"), nil
}

// schemaTools reads a tools value: absent inherits (nil), a list or comma string restricts; anything else is an error.
func schemaTools(tools any) ([]string, error) {
	switch t := tools.(type) {
	case nil:
		return nil, nil
	case []string:
		return append([]string{}, t...), nil
	case string:
		out := []string{}
		for f := range strings.SplitSeq(t, ",") {
			if f = strings.TrimSpace(f); f != "" {
				out = append(out, f)
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("tools must be a list or comma-separated string, not %v", tools)
}

// agentsDef is the strict wire shape of one --agents entry; every key is optional except the prompt.
type agentsDef struct {
	Description string   `json:"description"`
	Prompt      string   `json:"prompt"`
	Tools       []string `json:"tools"` // nil = inherit, empty = no tools
	Model       string   `json:"model"`
	MaxTurns    int      `json:"max_turns"`
	Agent       string   `json:"agent"`
	Profile     string   `json:"profile"`
	Effort      string   `json:"effort"`
}

// ParseAgents reads an --agents argument: inline JSON when it starts with "{", else a file of the same shape.
func ParseAgents(arg string) (map[string]*Schema, error) {
	body := strings.TrimSpace(arg)
	if body == "" {
		return nil, errors.New("--agents: no definitions")
	}
	if !strings.HasPrefix(body, "{") {
		data, err := os.ReadFile(arg)
		if err != nil {
			return nil, fmt.Errorf("--agents: %w", err)
		}
		body = strings.TrimSpace(string(data))
	}
	dec := json.NewDecoder(strings.NewReader(body))
	dec.DisallowUnknownFields()
	var wire map[string]agentsDef
	if err := dec.Decode(&wire); err != nil {
		if strings.Contains(err.Error(), `unknown field "runner"`) {
			return nil, errors.New(`--agents: key "runner" is now "agent"`)
		}
		return nil, fmt.Errorf("--agents: %w", err)
	}
	if extra := (json.RawMessage)(nil); !errors.Is(dec.Decode(&extra), io.EOF) {
		return nil, errors.New("--agents: trailing data after the JSON object")
	}
	return buildAgents(wire)
}

// buildAgents validates the decoded entries in key order and stamps each Schema.Name with its key.
func buildAgents(wire map[string]agentsDef) (map[string]*Schema, error) {
	if wire == nil { // a top-level null decodes to a nil map without error
		return nil, errors.New("--agents: top-level value must be a JSON object, not null")
	}
	allNames := RosterNames()
	names := SelectableRosterNames()
	agents := make(map[string]*Schema, len(wire))
	for _, key := range slices.Sorted(maps.Keys(wire)) {
		d := wire[key]
		switch {
		case slices.Contains(allNames, key):
			return nil, fmt.Errorf("--agents: key %q is a roster agent name (%s)", key, strings.Join(names, "|"))
		case !personaNameRE().MatchString(key):
			return nil, fmt.Errorf("--agents: key %q is not a valid agent name", key)
		case strings.TrimSpace(d.Prompt) == "":
			return nil, fmt.Errorf("--agents: %s has no prompt", key)
		case d.Agent != "" && !slices.Contains(names, d.Agent):
			return nil, fmt.Errorf("--agents: %s agent %q is not a roster agent (%s)", key, d.Agent, strings.Join(names, "|"))
		}
		agents[key] = &Schema{Name: key, Description: d.Description, Prompt: d.Prompt, Tools: d.Tools, Model: d.Model,
			MaxTurns: d.MaxTurns, Agent: d.Agent, Profile: d.Profile, Effort: d.Effort}
		if err := checkPersonaModel(agents[key]); err != nil {
			return nil, fmt.Errorf("--agents: %s: %w", key, err)
		}
	}
	return agents, nil
}

// SelectAgent resolves --agent: a selectable roster name, agents key, vendor:name, or agents/<name>.md or a file.
func SelectAgent(ref string, agents map[string]*Schema) (agent string, def *Schema, err error) {
	names := SelectableRosterNames()
	if ref == agentid.Pi {
		return "", nil, fmt.Errorf("agent %q is a runner, not a selectable agent (%s); pass --agent <agent> --runner pi or --agent coworker", ref, strings.Join(names, "|"))
	}
	if _, ok := LookupSchema(ref); ok {
		return ref, nil, nil
	}
	if ref == agentid.CoworkerType { // the coworker type is pi, not agents/coworker.md's relay; ask turns code mode on
		return agentid.Pi, nil, nil
	}
	if def, ok := agents[ref]; ok {
		return cmp.Or(def.Agent, "claude"), def, nil
	}
	if v, name, ok := strings.Cut(ref, ":"); ok {
		if !slices.Contains(names, v) {
			return "", nil, fmt.Errorf("unknown agent %q (%s)", v, strings.Join(names, "|"))
		}
		if def, ok := agents[name]; ok { // the agent beats def.Agent
			return v, def, nil
		}
		def, err = loadSchema(name)
		return v, def, err
	}
	if def, err = loadSchema(ref); err != nil {
		return "", nil, unknownPersonaError(ref, names, err)
	}
	return cmp.Or(def.Agent, "claude"), def, nil
}

func unknownPersonaError(ref string, names []string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("unknown agent %q (%s, or an agents/<name>.md definition)", ref, strings.Join(names, "|"))
	}
	return fmt.Errorf("unknown agent %q (%s, or an agents/<name>.md definition): %w", ref, strings.Join(names, "|"), err)
}

// refusePersona rejects a persona whose tool limit an emulating agent could not enforce.
func refusePersona(c Caps, agentName string, p *Schema) error {
	if p == nil || c.Persona != Emulated || p.Tools == nil {
		return nil
	}
	for _, tool := range []string{"Bash", "Write", "Edit"} {
		if !slices.Contains(p.Tools, tool) {
			return fmt.Errorf("persona %q limits tools to %q and %s cannot enforce that; run it on claude", p.Name, strings.Join(p.Tools, ","), agentName)
		}
	}
	return nil
}

// PersonaArgs renders claude's `--agents '{"<name>":{…}}' --agent <name>` with only the selected persona.
func PersonaArgs(p *Schema) []string {
	def := map[string]any{"description": cmp.Or(p.Description, p.Name), "prompt": p.Prompt}
	if p.Tools != nil {
		def["tools"] = p.Tools
	}
	if p.Model != "" {
		def["model"] = p.Model
	}
	if p.MaxTurns > 0 {
		def["maxTurns"] = p.MaxTurns
	}
	b, _ := json.Marshal(map[string]any{p.Name: def})
	return []string{"--agents", string(b), "--agent", p.Name}
}

// emulatePersona folds the persona into system text for an agent with no definition channel and names the fields lost.
func emulatePersona(c Caps, req RunOptions, dropped []string) (RunOptions, []string) {
	p := req.Persona
	if p.Tools != nil {
		dropped = append(dropped, "persona.tools="+cmp.Or(strings.Join(p.Tools, ","), "none"))
	}
	if p.MaxTurns > 0 {
		dropped = append(dropped, fmt.Sprintf("persona.max_turns=%d", p.MaxTurns))
	}
	text := assets.AgentPersona(assets.PersonaFrame{Name: p.Name, Description: p.Description, Prompt: p.Prompt})
	req.Persona = nil
	if c.AppendSystemPrompt == Emulated {
		req.Prompt = Preamble(text) + req.Prompt
	} else {
		req.AppendSystemPrompt = strings.TrimSpace(text + "\n\n" + req.AppendSystemPrompt)
	}
	return req, dropped
}

// applyCaps clears fields the agent cannot honor and names each drop; Emulated flags run a harness shim here.
func applyCaps(c Caps, req RunOptions) (out RunOptions, dropped, emulated []string) {
	drop := func(l Level, set bool, flag string, clear func()) {
		if set && l == None {
			dropped = append(dropped, flag)
			clear()
		}
	}
	drop(c.Model, req.Model != "", "--model="+req.Model, func() { req.Model = "" })
	drop(c.Provider, req.Provider != "", "--provider="+req.Provider, func() { req.Provider = "" })
	drop(c.Effort, req.Effort != "", "--effort="+req.Effort, func() { req.Effort = "" })
	drop(c.WorkDir, req.WorkDir != "", "--workdir="+req.WorkDir, func() { req.WorkDir = "" })
	drop(c.SessionID, req.SessionID != "", "--session="+req.SessionID, func() { req.SessionID = "" })
	drop(c.Tools, req.Tools, "--tools", func() { req.Tools = false })
	drop(c.NoTools, req.NoTools, "--no-tools", func() { req.NoTools = false })
	drop(c.Autonomous, req.Autonomous, "--autonomous", func() { req.Autonomous = false })
	drop(c.Fleet, req.Fleet, "--fleet", func() { req.Fleet = false })
	drop(c.Memory, req.EnableMemory, "--enable-memory", func() { req.EnableMemory = false })
	drop(c.NoPersist, req.NoPersist, "--no-persist", func() { req.NoPersist = false })
	drop(c.Direct, req.Direct, "--direct", func() { req.Direct = false })
	drop(c.DebugFile, req.DebugFile != "", "--debug-file="+req.DebugFile, func() { req.DebugFile = "" })
	drop(c.Env, len(req.Env) > 0, "--env", func() { req.Env = nil })
	drop(c.Persona, req.Persona != nil, "persona="+personaName(req.Persona), func() { req.Persona = nil })
	if req.Persona != nil && c.Persona == Emulated {
		req, dropped = emulatePersona(c, req, dropped)
		emulated = append(emulated, "persona")
	}
	for _, sp := range []struct {
		field *string
		level Level
		flag  string
	}{{&req.SystemPrompt, c.SystemPrompt, "--system-prompt"}, {&req.AppendSystemPrompt, c.AppendSystemPrompt, "--append-system-prompt"}} {
		if *sp.field != "" && sp.level == Emulated {
			req.Prompt, *sp.field = Preamble(*sp.field)+req.Prompt, ""
			emulated = append(emulated, sp.flag)
		}
	}
	drop(c.SystemPrompt, req.SystemPrompt != "", "--system-prompt", func() { req.SystemPrompt = "" })
	drop(c.AppendSystemPrompt, req.AppendSystemPrompt != "", "--append-system-prompt", func() { req.AppendSystemPrompt = "" })
	req, emulated = applySchema(c, req, emulated)
	return req, dropped, emulated
}

// ResolveSchema is the one default for a dispatch's typed return: explicit stands, optOut keeps none, else handback.
func ResolveSchema(explicit string, writes, optOut bool) string {
	if explicit != "" || optOut {
		return explicit
	}
	return wire.HandbackSchema(writes)
}

// applySchema routes the output schema to the handback tool, a prompt instruction, or nothing when native.
func applySchema(c Caps, req RunOptions, emulated []string) (RunOptions, []string) {
	switch {
	case req.OutputSchema == "" || c.OutputSchema == Native:
	case c.OutputSchema == None && !req.NoTools && !req.HTTPDirect && (c.Tools != Native || req.Tools) && wire.IsHandbackSchema(req.OutputSchema): // pi answers through its handback tool
		req.Prompt += "\n\n" + assets.PiHandback() // unconditional: quoted review material must not suppress it
	default: // the answer is validated either way; only the instruction differs
		req.Prompt += wire.SchemaInstruction(req.OutputSchema)
		emulated = append(emulated, "--output-schema")
	}
	return req, emulated
}

// checkPersonaModel refuses a persona's `model: <profile>:<id>`: the front matter's profile key carries the row.
func checkPersonaModel(p *Schema) error { return providers.CheckModelShared(p.Model) }

// adoptHandback sets the typed return from the checked JSON and renders the answer from it.
func adoptHandback(res *wire.Result) {
	if h, _, err := wire.Decode[wire.Handback](string(res.Structured)); err == nil {
		footer := h.Footer()
		alreadyRendered := res.Handback != nil && strings.HasSuffix(strings.TrimSpace(res.Answer), footer)
		res.Handback = &h
		if !alreadyRendered {
			res.Answer = strings.TrimSpace(reportProse(res.Answer) + "\n\n" + footer)
		}
	}
}

// reportProse is the prose ahead of a closing json fence (or unfenced non-JSON prose) minus UNFIXED: lines.
func reportProse(answer string) string {
	trimmed := strings.TrimSpace(answer)
	if trimmed == "" || json.Valid([]byte(trimmed)) {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	isFence := func(l string) bool { return strings.HasPrefix(strings.TrimSpace(l), "```") }
	end := len(lines) - 1
	for end >= 1 && strings.TrimSpace(lines[end]) != "```" {
		end--
	}
	if end >= 1 && strings.TrimSpace(lines[end]) == "```" {
		start := end - 1
		for start >= 0 && !isFence(lines[start]) {
			start--
		}
		if start >= 0 {
			return dropUnfixedLines(lines[:start])
		}
	}
	return dropUnfixedLines(lines)
}

// dropUnfixedLines strips UNFIXED: footer lines from prose lines before appending the canonical footer.
func dropUnfixedLines(lines []string) string {
	var keep []string
	for _, l := range lines {
		if !strings.HasPrefix(strings.TrimSpace(l), "UNFIXED:") {
			keep = append(keep, l)
		}
	}
	return strings.TrimSpace(strings.Join(keep, "\n"))
}

// structureHandback fills Structured from Pi's handback tool answer, which arrives typed instead of as text.
func structureHandback(res *wire.Result) {
	if res.Handback != nil && len(res.Structured) == 0 {
		res.Structured, _ = json.Marshal(res.Handback)
	}
}

// proseHandback sets a DONE_WITH_CONCERNS return from a prose answer with no typed return; false when none applies.
func proseHandback(res *wire.Result) bool {
	if res.Handback != nil || len(res.Structured) > 0 || strings.TrimSpace(res.Answer) == "" {
		return false
	}
	var prose []string
	unfixed := []string{"no typed return: summary taken from the prose answer"}
	for l := range strings.SplitSeq(strings.TrimSpace(res.Answer), "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(l), "UNFIXED:")
		if !ok {
			prose = append(prose, l)
			continue
		}
		for it := range strings.SplitSeq(rest, ";") {
			if it = strings.TrimSpace(it); it != "" && !strings.EqualFold(it, "none") {
				unfixed = append(unfixed, it)
			}
		}
	}
	h := wire.Handback{Status: "DONE_WITH_CONCERNS", Summary: strings.TrimSpace(strings.Join(prose, "\n")), Unfixed: unfixed, Changes: []wire.Change{},
		SubtreeIndex: wire.SubtreeIndex{SubtreeIndex: []wire.SubtreeContract{}}}
	if h.Summary == "" {
		return false
	}
	b, err := json.Marshal(h)
	res.Structured = b
	return err == nil
}

// repairOptions is the one-shot rerun of a rejected typed return: the answer is data, tools only for Pi's handback.
func repairOptions(req RunOptions, engine string, err error, answer string) RunOptions {
	req.Prompt, req.Tools = assets.AgentSchemaRepair(err.Error(), answer), engine == "pi"
	req.Attach, req.SessionID = nil, ""
	if req.Tools {
		req.NoTools = false
	}
	return req
}
