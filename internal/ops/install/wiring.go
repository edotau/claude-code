package install

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
)

// settingsKept is the reason an existing settings.json stays, and the hook events it has no entry for.
func settingsKept(ctx context.Context, o Options, path string) (string, []string) {
	missing := missingHookEvents(ctx, o, path)
	if len(missing) == 0 {
		return ownerFile, nil
	}
	return ownerFile + "; no hook entry for: " + strings.Join(missing, ", "), missing
}

// missingHookEvents compares the installed hook binary's events with the entries in settings.json; report only.
func missingHookEvents(ctx context.Context, o Options, path string) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var hooks event.SettingsHooks
	if json.Unmarshal(raw, &hooks) != nil {
		return nil
	}
	hook := o.installedPath("harness-hook")
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, hook, "--events").Output()
	if err != nil {
		return nil
	}
	cat := event.HookCatalog{Schema: event.HookCatalogSchema}
	for _, name := range strings.Fields(string(out)) {
		cat.Events = append(cat.Events, event.CatalogEvent{Event: event.HookEvent(name)})
	}
	var missing []string
	for _, issue := range cat.Wiring(hooks, filepath.Base(hook)) {
		if issue.Kind == event.WiringMissing {
			missing = append(missing, issue.Event)
		}
	}
	return missing
}
