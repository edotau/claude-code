package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// hookProgram is the installed name of the hook binary a settings.json entry runs.
const hookProgram = ".hookd"

// HookWiring compares settings.json with the events the hook binary declares: entries, matchers and timeouts.
func HookWiring(settingsPath, home string) Check {
	return NewCheck("hook-wiring", "hooks", func(ctx context.Context) []Finding {
		hooks, binary, early := hookSetup(settingsPath, home)
		if early != nil {
			return early
		}
		cat, err := hookCatalog(ctx, binary)
		if err != nil {
			return []Finding{finding(StatusWarn, "hook binary does not describe itself", err.Error(), "make compile")}
		}
		issues := cat.Wiring(hooks, hookProgram)
		if len(issues) == 0 {
			return []Finding{finding(StatusOK, fmt.Sprintf("settings.json wires all %d declared events", len(cat.Events)), "", "")}
		}
		out := make([]Finding, 0, len(issues))
		for _, issue := range issues {
			fix := ""
			if issue.Kind == event.WiringMissing {
				fix = "add a " + issue.Event + " entry running " + hookProgram + " " + issue.Event + " to settings.json"
			}
			out = append(out, finding(StatusWarn, issue.Event+": "+string(issue.Kind), issue.Detail, fix))
		}
		return out
	})
}

// HookProbe runs the hook binary once per declared event on an empty config directory and checks each reply.
func HookProbe(settingsPath, home string) Check {
	return NewCheck("hook-probe", "hooks", func(ctx context.Context) []Finding {
		_, binary, early := hookSetup(settingsPath, home)
		if early != nil {
			return early
		}
		cat, err := hookCatalog(ctx, binary)
		if err != nil {
			return []Finding{finding(StatusWarn, "hook binary does not describe itself", err.Error(), "make compile")}
		}
		dir, err := os.MkdirTemp("", "hook-probe-")
		if err != nil {
			return []Finding{finding(StatusWarn, "no temporary directory for the probe", err.Error(), "")}
		}
		defer func() { _ = os.RemoveAll(dir) }()
		// A payload that does not decode must draw a warning, or a clean probe row would prove nothing.
		out := []Finding{probeControl(ctx, binary, dir, cat)}
		for _, ev := range cat.Events {
			out = append(out, probeEvent(ctx, binary, dir, ev))
		}
		return out
	})
}

// hookSetup reads settings.json and resolves the hook binary its entries run; early is the finding when it cannot.
func hookSetup(settingsPath, home string) (event.SettingsHooks, string, []Finding) {
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		return nil, "", []Finding{finding(StatusSkip, "settings.json not readable", "", "")}
	}
	var hooks event.SettingsHooks
	if err := json.Unmarshal(raw, &hooks); err != nil {
		return nil, "", []Finding{finding(StatusFail, "settings.json hooks do not decode", err.Error(), "")}
	}
	for _, h := range hooks {
		program, ok := staticProgram(h.Command, filepath.Dir(settingsPath), home)
		if !ok || filepath.Base(program) != hookProgram {
			continue
		}
		if resolved, err := exec.LookPath(program); err == nil {
			return hooks, resolved, nil
		}
	}
	return nil, "", []Finding{finding(StatusWarn, "no runnable "+hookProgram+" entry in settings.json", "", "make install")}
}

func hookCatalog(ctx context.Context, binary string) (event.HookCatalog, error) {
	var cat event.HookCatalog
	res, err := proc.Run(ctx, proc.Spec{Name: binary, Args: []string{"--describe"}})
	if err != nil {
		return cat, err
	}
	if err := json.Unmarshal(res.Stdout, &cat); err != nil {
		return cat, fmt.Errorf("--describe output: %w", err)
	}
	if cat.Schema != event.HookCatalogSchema {
		return cat, fmt.Errorf("--describe schema %d, want %d", cat.Schema, event.HookCatalogSchema)
	}
	return cat, nil
}

// probePayload is the smallest payload each event's modules read: a tool call, a prompt or a hand-back.
func probePayload(ev event.HookEvent, dir string) []byte {
	doc := map[string]any{
		"hook_event_name": string(ev), "session_id": "doctor-probe", "cwd": dir,
		"tool_name": "Bash", "tool_input": map[string]any{"command": "git status"},
		"tool_response": map[string]any{"stdout": "ok"}, "error": "Exit code 1",
		"prompt": "probe", "trigger": "manual", "last_assistant_message": "probe",
	}
	raw, _ := json.Marshal(doc) // a map of strings always encodes
	return raw
}

func runProbe(ctx context.Context, binary, dir, name string, payload []byte) (proc.Result, time.Duration, error) {
	env := append(os.Environ(), "CLAUDE_CONFIG_DIR="+dir, "CLAUDE_CODE_HOOK_AGENT=")
	start := time.Now()
	res, err := proc.Run(ctx, proc.Spec{Dir: dir, Name: binary, Args: []string{name}, Env: env, Stdin: bytes.NewReader(payload)})
	return res, time.Since(start), err
}

// hookFault returns the first stderr line the hook binary wrote itself; a module's own log lines are not faults.
func hookFault(stderr []byte) string {
	for line := range strings.SplitSeq(string(stderr), "\n") {
		if strings.HasPrefix(line, hookProgram+": ") {
			return line
		}
	}
	return ""
}

func probeEvent(ctx context.Context, binary, dir string, ev event.CatalogEvent) Finding {
	name := string(ev.Event)
	res, took, err := runProbe(ctx, binary, dir, name, probePayload(ev.Event, dir))
	summary := fmt.Sprintf("%s: %d ms, modules %s", name, took.Milliseconds(), strings.Join(ev.Modules, ", "))
	var reply map[string]any
	switch {
	case err != nil:
		return finding(StatusFail, name+": probe did not run", err.Error(), "")
	case res.ExitCode != 0:
		return finding(StatusFail, fmt.Sprintf("%s: exit %d, a hook must exit 0", name, res.ExitCode), firstLine(res.Stderr), "")
	case json.Unmarshal(res.Stdout, &reply) != nil:
		return finding(StatusFail, name+": reply is not one JSON document", firstLine(res.Stdout), "")
	case hookFault(res.Stderr) != "":
		return finding(StatusWarn, name+": a module reported an error", hookFault(res.Stderr), "")
	case took.Milliseconds() > ev.BudgetMS:
		return finding(StatusWarn, summary, fmt.Sprintf("slower than the modules' deadlines, %d ms", ev.BudgetMS), "")
	}
	return finding(StatusOK, summary, "", "")
}

func probeControl(ctx context.Context, binary, dir string, cat event.HookCatalog) Finding {
	if len(cat.Events) == 0 {
		return finding(StatusWarn, "control: the hook binary declares no event", "", "make compile")
	}
	res, _, err := runProbe(ctx, binary, dir, string(cat.Events[0].Event), []byte("{not json"))
	if err != nil || res.ExitCode != 0 {
		return finding(StatusFail, "control: a malformed payload did not exit 0", firstLine(res.Stderr), "")
	}
	if hookFault(res.Stderr) == "" {
		return finding(StatusWarn, "control: a malformed payload drew no warning, so the probe cannot see faults", "", "")
	}
	return finding(StatusOK, "control: a malformed payload is reported and still exits 0", "", "")
}

func firstLine(b []byte) string {
	line, _, _ := bytes.Cut(bytes.TrimSpace(b), []byte("\n"))
	return string(line)
}
