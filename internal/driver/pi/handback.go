package pi

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// handbackTool is the tool name the model calls with the stage's final result.
const handbackTool = "handback"

// handbackDef is the Pi tool definition; parameters is the stage's output JSON Schema, which Pi validates as is.
type handbackDef struct {
	Name             string          `json:"name"`
	Label            string          `json:"label"`
	Description      string          `json:"description"`
	PromptSnippet    string          `json:"promptSnippet"`
	PromptGuidelines []string        `json:"promptGuidelines"`
	Parameters       json.RawMessage `json:"parameters"`
}

// newHandbackDef is the handback tool definition as JSON, with schema as its parameters.
func newHandbackDef(schema []byte) ([]byte, error) {
	if !json.Valid(schema) {
		return nil, fmt.Errorf("pi: output schema is not JSON")
	}
	return json.Marshal(handbackDef{Name: handbackTool, Label: "Handback",
		Description:      "Return the final result of this task as typed arguments.",
		PromptSnippet:    "Hand back the final result as typed arguments",
		PromptGuidelines: []string{"Call handback exactly once, as your last action, with the final result as its arguments."},
		Parameters:       schema})
}

// poolSetupCmd is the pi_turn.ts command (TURN_SETUP_COMMAND) that sets one turn's system text, headers and tools.
const poolSetupCmd = "turn-setup"

// extEntryFile is the staged entry Pi loads with -e; it installs pi_turn.ts and pi_tools.ts.
const extEntryFile = "harness.ts"

// extEntrySource is the static entry module; every behaviour lives in the staged mods/shared units it imports.
const extEntrySource = `import type { ExtensionAPI } from './pi'
import { installPiDagFlow } from './pi_dag'
import { defaultIPCClient } from './pi_net'
import { installPiTools } from './pi_tools'
import { installPiTurn } from './pi_turn'

export default function harness(pi: ExtensionAPI): void {
  const client = defaultIPCClient()
  installPiTurn(pi, { client })
  installPiTools(pi, client)
  installPiDagFlow(pi)
}
`

// extUnits are the mods/shared files the entry imports, directly or through pi_tools.ts.
var extUnits = []string{"pi.ts", "pi_dag.ts", "pi_ipc.ts", "pi_net.ts", "pi_tools.ts", "pi_turn.ts", "host.ts"}

// sharedModsDir finds mods/shared under the config dir, else beside this source file for an isolated test build.
func sharedModsDir() (string, error) {
	dirs := []string{filepath.Join(paths.ConfigDir(), "mods", "shared")}
	if _, file, _, ok := runtime.Caller(0); ok {
		dirs = append(dirs, filepath.Join(filepath.Dir(file), "..", "..", "..", "mods", "shared"))
	}
	for _, dir := range dirs {
		if hasUnits(dir) {
			return filepath.Clean(dir), nil
		}
	}
	return "", errors.New("pi: mods/shared Pi extension units not found")
}

func hasUnits(dir string) bool {
	for _, name := range extUnits {
		if info, err := os.Stat(filepath.Join(dir, name)); err != nil || info.IsDir() {
			return false
		}
	}
	return true
}

// stageExtension copies the Pi units, the entry and the IPC fallback config into dir and returns the entry path.
func stageExtension(dir, hookBin string) (string, error) {
	src, err := sharedModsDir()
	if err != nil {
		return "", err
	}
	for _, name := range extUnits {
		raw, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			return "", fmt.Errorf("pi: read %s: %w", name, err)
		}
		if err := fsx.WriteAtomic(filepath.Join(dir, name), raw, 0o600); err != nil {
			return "", fmt.Errorf("pi: stage %s: %w", name, err)
		}
	}
	stage, err := json.Marshal(ipcStage{HookBin: hookBin})
	if err != nil {
		return "", err
	}
	if err := fsx.WriteAtomic(filepath.Join(dir, ipcStageFile), stage, 0o600); err != nil {
		return "", fmt.Errorf("pi: stage %s: %w", ipcStageFile, err)
	}
	entry := filepath.Join(dir, extEntryFile)
	if err := fsx.WriteAtomic(entry, []byte(extEntrySource), 0o600); err != nil {
		return "", fmt.Errorf("pi: stage %s: %w", extEntryFile, err)
	}
	return entry, nil
}

// poolSetupPrompt builds one /turn-setup RPC prompt carrying system text, trace headers, codemode, tools, and pacing.
func poolSetupPrompt(req PoolRequest) (string, error) {
	setup := struct {
		System        string            `json:"system,omitempty"`
		Headers       map[string]string `json:"headers,omitempty"`
		Env           map[string]string `json:"env,omitempty"` // set in the worker for this turn, so a child dispatch names its parent
		CodeMode      string            `json:"codemode,omitempty"`
		AllowedTools  *[]string         `json:"allowed_tools,omitempty"`
		DisallowWrite bool              `json:"disallow_write,omitempty"`
		MaxTurns      int               `json:"max_turns,omitempty"`
		DeadlineMS    int64             `json:"deadline_ms,omitempty"`
		Handback      json.RawMessage   `json:"handback,omitempty"`
		ContextWindow int               `json:"context_window,omitempty"` // sizes the running model, whatever models.json says
		MaxOutput     int               `json:"max_output,omitempty"`
	}{
		ContextWindow: req.ContextWindow,
		MaxOutput:     req.MaxOutput,
		System:        req.System,
		CodeMode:      req.CodeMode,
		AllowedTools:  piAllowedToolsPtr(req.AllowedTools),
		DisallowWrite: req.ReadOnly || disallowsWriteTools(req.DisallowedTools),
		MaxTurns:      max(0, req.MaxTurns),
		DeadlineMS:    max(int64(0), req.DeadlineMS),
	}
	if req.Dispatch != "" || req.AgentType != "" || req.TargetProfile != "" {
		setup.Headers = map[string]string{}
		if req.Dispatch != "" {
			setup.Headers[servers.HeaderDispatch] = req.Dispatch
			setup.Headers[servers.HeaderTry] = strconv.Itoa(req.Try)
			setup.Env = map[string]string{
				subagents.DispatchIDEnv: req.Dispatch,
			}
		}
		if req.AgentType != "" {
			setup.Headers[servers.HeaderAgentType] = req.AgentType
		}
		if req.TargetProfile != "" {
			setup.Headers[servers.HeaderTargetProfile] = req.TargetProfile
		}
	}
	if len(req.Schema) > 0 {
		def, err := newHandbackDef(req.Schema)
		if err != nil {
			return "", err
		}
		setup.Handback = def
	}
	enc, err := json.Marshal(setup)
	return "/" + poolSetupCmd + " " + string(enc), err
}

// piAllowedToolsPtr distinguishes an unset allowlist (nil) from a non-empty allowlist with zero Pi matches (&[]{}).
func piAllowedToolsPtr(allowed []string) *[]string {
	list, ok := piAllowedTools(allowed)
	if !ok {
		return nil
	}
	return &list
}

// piAllowedTools maps roster tool names to Pi's builtin tool names; ok reports at least one non-empty entry.
func piAllowedTools(allowed []string) ([]string, bool) {
	out := []string{}
	hasEntry := false
	for _, raw := range allowed {
		tok := strings.ToLower(strings.TrimSpace(raw))
		if tok == "" {
			continue
		}
		hasEntry = true
		for _, n := range mapPiToolToken(tok) {
			if !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	if !hasEntry {
		return nil, false
	}
	return out, true
}

func mapPiToolToken(tok string) []string {
	switch tok {
	case "read":
		return []string{"read"}
	case "bash":
		return []string{"bash"}
	case "grep":
		return []string{"grep"}
	case "glob":
		return []string{"glob", "find", "ls"}
	case "find":
		return []string{"find", "ls"}
	case "ls":
		return []string{"ls"}
	case "edit", "multiedit", "notebookedit":
		return []string{"edit"}
	case "write":
		return []string{"write"}
	case "websearch", "web_search", "webfetch", "web":
		return []string{"websearch"}
	case "codemode":
		return []string{"codemode"}
	case "run_goroutines":
		return []string{"run_goroutines"}
	case "graph_slice":
		return []string{"graph_slice"}
	case "ctx_search":
		return []string{"ctx_search"}
	case "ctx_batch":
		return []string{"ctx_batch"}
	case "verify_changes":
		return []string{"verify_changes"}
	case "run_script":
		return []string{"run_script"}
	default:
		return nil
	}
}

// writeHandbackExt stages the Pi extension for a cold run that hands back a schema or runs tools; "" when neither.
func writeHandbackExt(dir string, spec subagents.LaunchSpec, hookBin string) (string, error) {
	if len(spec.OutputSchema) > 0 && !json.Valid(spec.OutputSchema) {
		return "", fmt.Errorf("pi: output schema is not JSON")
	}
	if len(spec.OutputSchema) == 0 && !spec.Tools {
		return "", nil
	}
	return stageExtension(dir, hookBin)
}

// coldSetupPrompt is the /turn-setup a cold run sends before its prompt: handback and pacing; "" when it needs none.
func coldSetupPrompt(spec subagents.LaunchSpec) (string, error) {
	req := PoolRequest{Schema: spec.OutputSchema}
	if spec.Tools {
		req.MaxTurns = max(0, spec.MaxTurns, spec.Budget.MaxTurns)
		req.DeadlineMS = max(int64(0), spec.Budget.Deadline.Milliseconds())
	}
	if len(req.Schema) == 0 && req.MaxTurns == 0 && req.DeadlineMS == 0 {
		return "", nil
	}
	return poolSetupPrompt(req)
}
