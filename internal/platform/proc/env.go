package proc

import "strings"

type EnvRules struct {
	DropNames    []string
	DropPrefixes []string
	KeepNames    []string
}

// ScrubEnv preserves entry order and duplicates; explicit keeps override name and prefix drops.
func ScrubEnv(env []string, rules EnvRules) []string {
	keep := make(map[string]bool, len(rules.KeepNames))
	for _, name := range rules.KeepNames {
		keep[name] = true
	}
	drop := make(map[string]bool, len(rules.DropNames))
	for _, name := range rules.DropNames {
		drop[name] = true
	}
	result := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if keep[name] || !dropEnvName(name, drop, rules.DropPrefixes) {
			result = append(result, entry)
		}
	}
	return result
}

func dropEnvName(name string, drop map[string]bool, prefixes []string) bool {
	if drop[name] {
		return true
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}
