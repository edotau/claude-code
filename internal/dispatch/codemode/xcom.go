package codemode

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"unicode/utf8"
)

// DepsFileEnv carries the spilled JSON artifact path when upstream CODEMODE_DEPS exceeds maxInlineDepsBytes.
const DepsFileEnv = "CODEMODE_DEPS_FILE"

const maxInlineDepsBytes = 16 << 10

type spilledDepsEnvelope struct {
	Spilled bool     `json:"_spilled"`
	File    string   `json:"file"`
	Bytes   int      `json:"bytes"`
	Keys    []string `json:"keys"`
}

func prepareScriptDeps(deps map[string]any, baseEnv []string) ([]string, func(), error) {
	env := make([]string, len(baseEnv), len(baseEnv)+2)
	copy(env, baseEnv)
	noop := func() {}
	if len(deps) == 0 {
		return env, noop, nil
	}
	raw, err := json.Marshal(deps)
	if err != nil {
		return env, noop, fmt.Errorf("marshal upstream deps: %w", err)
	}
	if len(raw) <= maxInlineDepsBytes {
		return append(env, DepsEnv+"="+string(raw)), noop, nil
	}
	file, err := os.CreateTemp("", "codemode-xcom-*.json")
	if err != nil {
		return env, noop, fmt.Errorf("create spilled deps file: %w", err)
	}
	path := file.Name()
	cleanup := func() { _ = os.Remove(path) }
	if _, err := file.Write(raw); err != nil {
		_ = file.Close()
		cleanup()
		return env, noop, fmt.Errorf("write spilled deps file: %w", err)
	}
	if err := file.Close(); err != nil {
		cleanup()
		return env, noop, fmt.Errorf("close spilled deps file: %w", err)
	}
	keys := make([]string, 0, len(deps))
	for k := range deps {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	summary, _ := json.Marshal(spilledDepsEnvelope{Spilled: true, File: path, Bytes: len(raw), Keys: keys})
	env = append(env, DepsEnv+"="+string(summary), DepsFileEnv+"="+path)
	return env, cleanup, nil
}

func formatPromptDeps(deps map[string]any) string {
	if len(deps) == 0 {
		return ""
	}
	raw, err := json.Marshal(deps)
	if err != nil {
		return ""
	}
	if len(raw) <= maxInlineDepsBytes {
		return "\n\nUpstream task outputs (JSON):\n" + string(raw)
	}
	cut := maxInlineDepsBytes
	for cut > 0 && !utf8.RuneStart(raw[cut]) {
		cut--
	}
	return fmt.Sprintf("\n\nUpstream task outputs (JSON, truncated to %d of %d bytes):\n%s…",
		cut, len(raw), string(raw[:cut]))
}
