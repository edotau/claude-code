package proc

import (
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
