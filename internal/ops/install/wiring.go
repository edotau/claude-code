package install

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/shell"
)

// hookWiring tracks settings.json vs hook binary disagreements: missing, unused, or narrow matchers.
type hookWiring struct {
	missing []string
	unused  []string
	narrow  []string
}

func (w hookWiring) clean() bool {
	return len(w.missing) == 0 && len(w.unused) == 0 && len(w.narrow) == 0
}

// findings words what is open, one string per kind; none when the wiring is clean.
func (w hookWiring) findings() []string {
	var parts []string
	if len(w.missing) > 0 {
		parts = append(parts, "no hook entry for: "+strings.Join(w.missing, ", "))
	}
	if len(w.unused) > 0 {
		parts = append(parts, "unused hook entry under: "+strings.Join(w.unused, ", "))
	}
	if len(w.narrow) > 0 {
		parts = append(parts, "narrow hook matcher under: "+strings.Join(w.narrow, ", "))
	}
	return parts
}

func (w hookWiring) report() string { return strings.Join(w.findings(), "; ") }

// hookCatalog asks the installed hook binary for its full catalog (--describe), falling back to --events.
func hookCatalog(ctx context.Context, o Options) (event.HookCatalog, bool) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	bin := o.installedPath("hookd")
	if out, err := exec.CommandContext(ctx, bin, "--describe").Output(); err == nil {
		var cat event.HookCatalog
		if json.Unmarshal(out, &cat) == nil && len(cat.Events) > 0 {
			return cat, true
		}
	}
	out, err := exec.CommandContext(ctx, bin, "--events").Output()
	cat := event.HookCatalog{Schema: event.HookCatalogSchema}
	for name := range strings.FieldsSeq(string(out)) {
		cat.Events = append(cat.Events, event.CatalogEvent{Event: event.HookEvent(name)})
	}
	return cat, err == nil && len(cat.Events) > 0
}

// wiringOf reads the findings install repairs out of a settings.json document; one that does not parse has none.
func wiringOf(cat event.HookCatalog, raw []byte, binary string) hookWiring {
	var hooks event.SettingsHooks
	var w hookWiring
	if json.Unmarshal(raw, &hooks) != nil {
		return w
	}
	for _, issue := range cat.Wiring(hooks, binary) {
		switch {
		case issue.Kind == event.WiringMissing:
			w.missing = append(w.missing, issue.Event)
		case issue.Kind == event.WiringUndeclared && !slices.Contains(w.unused, issue.Event):
			w.unused = append(w.unused, issue.Event)
		case issue.Kind == event.WiringMatcher && (issue.Event == string(event.PreToolUse) || issue.Event == string(event.PostToolUse)) &&
			!slices.Contains(w.narrow, issue.Event):
			w.narrow = append(w.narrow, issue.Event)
		}
	}
	return w
}

// reconcileHooks adds missing hook entries and drops unused ones; a layout it cannot write back is left alone.
func reconcileHooks(ctx context.Context, o Options, s *Step, apply bool) {
	s.Reason, s.Open = ownerFile, nil
	target, err := filepath.EvalSymlinks(s.Path)
	if err != nil {
		return
	}
	raw, err := os.ReadFile(target)
	cat, ok := hookCatalog(ctx, o)
	if err != nil || !ok {
		return
	}
	hook := o.installedPath("hookd")
	before := wiringOf(cat, raw, filepath.Base(hook))
	if before.clean() {
		return
	}
	edited, err := editHooks(raw, cat, before, hook)
	after := wiringOf(cat, edited, filepath.Base(hook))
	switch {
	case err != nil || bytes.Equal(edited, raw):
		s.Open, s.Reason = before.findings(), ownerFile+"; "+before.report()
		if err != nil {
			s.Reason += " (" + err.Error() + ")"
		}
	case !apply:
		s.Open, s.Reason = before.findings(), ownerFile+"; will fix: "+before.report()
	default:
		writeHooks(o, s, target, edited, before, after)
	}
}

// writeHooks backs the file up, replaces it with the edited bytes and says what changed and what is still open.
func writeHooks(o Options, s *Step, target string, edited []byte, before, after hookWiring) {
	mode := os.FileMode(0o644)
	if info, err := os.Stat(target); err == nil {
		mode = info.Mode().Perm()
	}
	backup, err := backupSettings(o, target)
	if err == nil {
		err = fsx.WriteAtomic(target, edited, mode)
	}
	if err != nil {
		s.Open, s.Reason = before.findings(), ownerFile+"; "+before.report()+" ("+err.Error()+")"
		return
	}
	var parts []string
	if added := without(before.missing, after.missing); len(added) > 0 {
		parts = append(parts, "hook entries added: "+strings.Join(added, ", "))
	}
	if removed := without(before.unused, after.unused); len(removed) > 0 {
		parts = append(parts, "unused hook entries removed: "+strings.Join(removed, ", "))
	}
	if widened := without(before.narrow, after.narrow); len(widened) > 0 {
		parts = append(parts, "hook matchers widened: "+strings.Join(widened, ", "))
	}
	parts = append(parts, after.findings()...)
	s.Status, s.Bytes, s.Open = Replaced, int64(len(edited)), after.findings()
	s.Reason = strings.Join(append(parts, "backup: "+backup), "; ")
}

// editHooks is raw with an entry for every missing event and without the hook binary's entries for undeclared ones.
func editHooks(raw []byte, cat event.HookCatalog, w hookWiring, hook string) ([]byte, error) {
	doc, err := openHooks(raw)
	if err != nil {
		return raw, err
	}
	declared := map[string]bool{}
	for _, ev := range cat.Events {
		declared[string(ev.Event)] = true
	}
	stale := func(command string) bool {
		segments, err := shell.SplitSegments(command)
		if err != nil || len(segments) != 1 {
			return false
		}
		arg, runs := event.SettingsHook{Command: command}.EventArg(filepath.Base(hook))
		return runs && !declared[arg]
	}
	for _, key := range w.unused {
		if doc, err = doc.drop(key, stale); err != nil {
			return raw, err
		}
	}
	for _, key := range w.narrow {
		runsEvent := func(command string) bool {
			arg, runs := event.SettingsHook{Command: command}.EventArg(filepath.Base(hook))
			return runs && arg == key
		}
		if doc, err = doc.widen(key, runsEvent); err != nil {
			return raw, err
		}
	}
	home, _ := os.UserHomeDir()
	for _, name := range w.missing {
		cmd := hookCommand{Type: "command", Command: shellPath(hook, home) + " " + name}
		if doc, err = doc.add(name, hookGroup{Hooks: []hookCommand{cmd}}); err != nil {
			return raw, err
		}
	}
	return doc.bytes(), nil
}

// without is the names of a that b no longer holds.
func without(a, b []string) []string {
	var out []string
	for _, name := range a {
		if !slices.Contains(b, name) {
			out = append(out, name)
		}
	}
	return out
}
