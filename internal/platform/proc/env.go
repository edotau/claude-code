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
	if len(rules.DropNames) <= 8 && len(rules.KeepNames) == 0 && len(rules.DropPrefixes) == 0 {
		if len(rules.DropNames) == 0 {
			return append(result, env...)
		}
		for _, entry := range env {
			name, _, _ := strings.Cut(entry, "=")
			if !slices.Contains(rules.DropNames, name) {
				result = append(result, entry)
			}
		}
		return result
	}
	if len(rules.DropNames) <= 8 && len(rules.KeepNames) <= 8 {
		for _, entry := range env {
			name, _, _ := strings.Cut(entry, "=")
			if !dropEnvSmall(name, rules) || slices.Contains(rules.KeepNames, name) {
				result = append(result, entry)
			}
		}
		return result
	}
	keep := make(map[string]bool, len(rules.KeepNames))
	for _, name := range rules.KeepNames {
		keep[name] = true
	}
	drop := make(map[string]bool, len(rules.DropNames))
	for _, name := range rules.DropNames {
		drop[name] = true
	}
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if !dropEnvName(name, drop, rules.DropPrefixes) || keep[name] {
			result = append(result, entry)
		}
	}
	return result
}

// dropEnvSmall is dropEnvName over the rules' own slices, for lists short enough that a scan beats building maps.
func dropEnvSmall(name string, rules EnvRules) bool {
	if slices.Contains(rules.DropNames, name) {
		return true
	}
	for _, prefix := range rules.DropPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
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
