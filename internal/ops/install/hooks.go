package install

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

const geminiHooksKey = "claude-code"

type geminiHookEntry struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

type geminiMatcherGroup struct {
	Matcher string            `json:"matcher"`
	Hooks   []geminiHookEntry `json:"hooks"`
}

func planGeminiHooks(o Options) (Step, bool) {
	if o.GeminiHooksPath == "" {
		return Step{}, false
	}
	if info, err := os.Stat(filepath.Dir(o.GeminiHooksPath)); err != nil || !info.IsDir() {
		return Step{}, false
	}
	step := Step{Kind: KindHooks, Name: geminiHooksKey, Path: o.GeminiHooksPath, Status: Install}
	if _, err := os.Lstat(o.GeminiHooksPath); err == nil {
		step.Status = Replace
	}
	return step, true
}

// syncGeminiHooks updates the "claude-code" section of Antigravity's hooks.json while preserving other keys.
func syncGeminiHooks(o Options, s *Step) error {
	home, _ := os.UserHomeDir()
	hookCmd := "HARNESS_HOOK_AGENT=gemini " + shellPath(o.installedPath("harness-hook"), home)
	section := buildGeminiHooksSection(hookCmd)
	doc := map[string]any{}
	existing, readErr := os.ReadFile(s.Path)
	if readErr == nil && len(bytes.TrimSpace(existing)) > 0 {
		if err := json.Unmarshal(existing, &doc); err != nil {
			// A corrupted file is replaced cleanly only under Force; otherwise leave it untouched.
			if !o.Force {
				return err
			}
			doc = map[string]any{}
		}
	}
	doc[geminiHooksKey] = section
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return err
	}
	want := buf.Bytes()
	s.Bytes = int64(len(want))
	if readErr == nil && bytes.Equal(existing, want) {
		s.Status = Unchanged
		return nil
	}
	return fsx.WriteAtomic(s.Path, want, 0o644)
}

func buildGeminiHooksSection(hookCmd string) map[string]any {
	return map[string]any{
		"SessionStart": []geminiHookEntry{
			{Type: "command", Command: hookCmd + " SessionStart", Timeout: 10},
		},
		"PreToolUse": []geminiMatcherGroup{
			{
				Matcher: "run_command|write_file|edit_file",
				Hooks:   []geminiHookEntry{{Type: "command", Command: hookCmd + " PreToolUse", Timeout: 10}},
			},
		},
		"PostToolUse": []geminiMatcherGroup{
			{
				Matcher: "run_command|write_file|edit_file",
				Hooks:   []geminiHookEntry{{Type: "command", Command: hookCmd + " PostToolUse", Timeout: 15}},
			},
		},
		"Stop": []geminiHookEntry{
			{Type: "command", Command: hookCmd + " Stop", Timeout: 20},
		},
	}
}
