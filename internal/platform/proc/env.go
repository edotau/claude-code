package proc

import (
	"os"
	"slices"
	"strings"
)

type EnvRules struct {
	DropNames    []string
	DropPrefixes []string
	KeepNames    []string
}

// ScrubEnv preserves entry order and duplicates; explicit keeps override name and prefix drops.
func ScrubEnv(env []string, rules EnvRules) []string {
	result := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if !rules.drops(name) || slices.Contains(rules.KeepNames, name) {
			result = append(result, entry)
		}
	}
	return result
}

func (r *EnvRules) drops(name string) bool {
	if slices.Contains(r.DropNames, name) {
		return true
	}
	for _, prefix := range r.DropPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// MergeEnv keeps primary entries not in dropNames, then appends fallback entries whose keys are unset in primary.
func MergeEnv(primary, fallback []string, dropNames ...string) []string {
	seen := make(map[string]bool, len(primary)+len(dropNames))
	for _, drop := range dropNames {
		seen[drop] = true
	}
	out := make([]string, 0, len(primary)+len(fallback))
	for _, kv := range primary {
		k, _, _ := strings.Cut(kv, "=")
		if slices.Contains(dropNames, k) {
			continue
		}
		seen[k] = true
		out = append(out, kv)
	}
	for _, kv := range fallback {
		if k, _, ok := strings.Cut(kv, "="); ok && k != "" && !seen[k] {
			seen[k] = true
			out = append(out, kv)
		}
	}
	return out
}

// ScriptEnv returns the child environment with CODEMODE=on and BashEnvLoaded, dropping BASH_ENV to skip profile loads.
func ScriptEnv(extra ...string) []string {
	base := ScrubEnv(os.Environ(), EnvRules{DropNames: []string{"BASH_ENV"}})
	out := make([]string, 0, len(base)+3+len(extra))
	out = append(out, base...)
	out = append(out, "CODEMODE=on", "RTK_SUPPRESS_HOOK_WARNING=1", BashEnvLoaded)
	return append(out, extra...)
}
