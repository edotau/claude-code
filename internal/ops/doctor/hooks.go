package doctor

import (
	"context"
	"debug/buildinfo"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/shell"
)

type hookEntry struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

type hookGroup struct {
	Hooks []hookEntry `json:"hooks"`
}

// Hooks inspects metadata instead of invoking hooks, which could mutate state even with a version flag.
func Hooks(settingsPath, home, buildStamp string) Check {
	return NewCheck("hooks", "hooks", func(ctx context.Context) []Finding {
		raw, err := os.ReadFile(settingsPath)
		if err != nil {
			return []Finding{finding(StatusWarn, "settings.json not readable", "", "")}
		}
		var doc struct {
			Hooks map[string][]hookGroup `json:"hooks"`
		}
		if json.Unmarshal(raw, &doc) != nil {
			return []Finding{finding(StatusFail, "settings.json hooks do not decode", "", "")}
		}
		if len(doc.Hooks) == 0 {
			return []Finding{finding(StatusSkip, "no hook events configured", "", "")}
		}
		var out []Finding
		for _, event := range slices.Sorted(maps.Keys(doc.Hooks)) {
			if ctx.Err() != nil {
				return append(out, finding(StatusSkip, "hook inspection canceled", "", ""))
			}
			out = append(out, hookEvent(event, doc.Hooks[event], filepath.Dir(settingsPath), home, buildStamp)...)
		}
		return out
	})
}

func hookEvent(event string, groups []hookGroup, configDir, home, stamp string) []Finding {
	var out []Finding
	n := 0
	for _, group := range groups {
		for _, hook := range group.Hooks {
			n++
			label := fmt.Sprintf("%s hook %d", event, n)
			if hook.Type != "" && hook.Type != "command" {
				out = append(out, finding(StatusSkip, label+": not a command hook", "", ""))
				continue
			}
			out = append(out, hookBinary(label, hook.Command, configDir, home, stamp)...)
		}
	}
	if n == 0 {
		out = append(out, finding(StatusWarn, event+": no hook commands", "", ""))
	}
	return out
}

func hookBinary(label, command, configDir, home, stamp string) []Finding {
	program, ok := staticProgram(command, configDir, home)
	if !ok {
		// A shell one-liner belongs to another tool; it is not a harness hook, so it is skipped, not a warning.
		return []Finding{finding(StatusSkip, label+": external shell hook, not inspected", "command not executed", "")}
	}
	if program == "" || strings.ContainsAny(program, "$`\r\n") {
		return []Finding{finding(StatusWarn, label+": binary is empty or dynamic", "", "")}
	}
	// Relative hook paths depend on the session's cwd, not the settings directory.
	if strings.ContainsRune(program, '/') && !filepath.IsAbs(program) {
		return []Finding{finding(StatusWarn, label+": binary path is relative to the session", "", "")}
	}
	resolved, err := exec.LookPath(program)
	if err != nil {
		return []Finding{finding(StatusWarn, label+": binary missing or not executable", "", "")}
	}
	out := []Finding{finding(StatusOK, label+": binary exists ("+filepath.Base(resolved)+")", "", "")}
	return append(out, hookStamp(label, resolved, stamp))
}

// staticProgram expands home and config-dir variables in a single plain command's program; ok is false otherwise.
func staticProgram(command, configDir, home string) (string, bool) {
	segments, err := shell.SplitSegments(command)
	if err != nil || len(segments) != 1 || segments[0].HasSubshell || segments[0].Op != "" {
		return "", false
	}
	program := shell.Unwrap(segments[0].Words).Program
	program = strings.NewReplacer("${HOME}", home, "$HOME", home,
		"${CLAUDE_CONFIG_DIR}", configDir, "$CLAUDE_CONFIG_DIR", configDir).Replace(program)
	if strings.HasPrefix(program, "~/") && home != "" {
		program = filepath.Join(home, strings.TrimPrefix(program, "~/"))
	}
	return program, true
}

func hookStamp(label, path, want string) Finding {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return finding(StatusWarn, label+": build stamp unavailable", "binary has no readable Go build metadata", "")
	}
	var revision, dirty string
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			if setting.Value == "true" {
				dirty = "-dirty"
			}
		}
	}
	if revision == "" || want == "" {
		return finding(StatusWarn, label+": build stamp unavailable", "hook or claude-code has no VCS stamp", "")
	}
	// Match paths.BuildStamp's twelve-character revision and dirty suffix, not arbitrary build settings.
	got := revision[:min(12, len(revision))] + dirty
	if got != want {
		return finding(StatusWarn, label+": build stamp differs from claude-code", "", "")
	}
	return finding(StatusOK, label+": build stamp matches claude-code", "", "")
}
