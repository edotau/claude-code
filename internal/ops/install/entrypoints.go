package install

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// syncHostShims keeps single-binary host integrations separate from the user's interactive PATH.
func syncHostShims(o Options, home, binDir, bin string, dryRun bool) []Step {
	if filepath.Clean(binDir) != filepath.Join(home, ".claude", "bin") {
		return nil
	}
	dir := filepath.Join(binDir, "host")
	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		return []Step{{Name: "host-shims", Path: dir, Status: Skipped, Reason: "existing path is not a directory"}}
	}
	var steps []Step
	for _, name := range []string{"claude", "codex", "opencode", "pi"} {
		native := paths.NativeBinary(name, binDir, dir)
		if native == "" || filepath.Base(native) != name {
			if s := retireHostShim(name, filepath.Join(dir, name), dryRun); s != nil {
				steps = append(steps, *s)
			}
			continue
		}
		step := Step{Name: name + "-host", Path: filepath.Join(dir, name), Reason: "host entry point for " + native}
		steps = append(steps, syncHostShim(o, step, renderHostShim(bin, name, native), dryRun))
	}
	for _, h := range launch.HostRoutes() {
		names := make([]string, len(h.Agents))
		for i, agent := range h.Agents {
			names[i] = launch.VendorBin(agent)
		}
		steps = append(steps, syncRoutedHostShims(o, binDir, dir, bin, h.Provider, names, dryRun)...)
	}
	return steps
}

// syncRoutedHostShims writes host/<provider>/<name> for each name: each runs its vendor's protocol server on the route.
func syncRoutedHostShims(
	o Options, binDir, hostDir, bin string, provider route.ProviderID, names []string, dryRun bool,
) []Step {
	sub, group := filepath.Join(hostDir, string(provider)), string(provider)+"-host-shims"
	if info, err := os.Lstat(sub); err == nil && !info.IsDir() {
		return []Step{{Name: group, Path: sub, Status: Skipped, Reason: "existing path is not a directory"}}
	}
	registered, err := routeProviderEnabled(context.Background(), provider)
	if err != nil {
		return []Step{{Name: group, Path: sub, Status: Skipped, Reason: "provider registry unreadable: " + err.Error()}}
	}
	if registered && !dryRun {
		if err := os.MkdirAll(sub, 0o755); err != nil {
			return []Step{{Name: group, Path: sub, Status: Failed, Reason: err.Error()}}
		}
	}
	var steps []Step
	for _, name := range names {
		label, path := name+"-"+string(provider), filepath.Join(sub, name)
		native := paths.NativeBinary(name, binDir, hostDir, sub)
		if !registered || native == "" || filepath.Base(native) != name {
			if s := retireHostShim(label, path, dryRun); s != nil {
				steps = append(steps, *s)
			}
			continue
		}
		step := Step{Name: label + "-host", Path: path, Reason: "host entry point for " + native + " on " + string(provider)}
		steps = append(steps, syncHostShim(o, step, renderRoutedHostShim(bin, name, native, provider), dryRun))
	}
	return steps
}

func syncHostShim(o Options, step Step, want []byte, dryRun bool) Step {
	prev, foreign, err := readShim(step.Path)
	switch {
	case os.IsNotExist(err):
		step.Status = Install
	case err != nil:
		step.Status, step.Reason = Failed, err.Error()
		return step
	case foreign:
		step.Status, step.Reason = Skipped, "existing file belongs to another installation"
		return step
	case bytes.Equal(prev, want):
		step.Status = Unchanged
		return step
	default:
		step.Status = Replace
	}
	if dryRun {
		return step
	}
	return *writeLauncherShim(o, step, want, false)
}

// retireHostShim removes a host shim this install wrote once its native binary is gone; foreign files stay.
func retireHostShim(name, path string, dryRun bool) *Step {
	if _, foreign, err := readShim(path); err != nil || foreign {
		return nil
	}
	step := Step{Name: name + "-host", Path: path, Status: Replace, Reason: "native " + name + " not found; retired"}
	if dryRun {
		return &step
	}
	step.Status = Replaced
	if err := os.Remove(path); err != nil {
		step.Status, step.Reason = Failed, err.Error()
	}
	return &step
}

// renderHostShim hands native probes and servers straight through and keeps host flags out of Claude's profile parser.
func renderHostShim(bin, name, native string) []byte {
	direct, boundary := "--version|--help|-h", ""
	switch name {
	case "claude":
		boundary = " --"
	case "codex":
		direct += "|app-server"
	case "opencode":
		direct += "|serve"
	}
	return fmt.Appendf(nil, shimHead+"%s entry point for external hosts.\n"+
		"cc=%s\nnative=%s\n"+
		"if [ -f \"$native\" ] && [ -x \"$native\" ] && [ ! \"$native\" -ef \"$0\" ]; then\n"+
		"  case \"${1:-}\" in %s) exec \"$native\" \"$@\" ;; esac\n"+
		"  exec \"$cc\" %s --launcher \"$native\"%s \"$@\"\n"+
		"fi\n"+
		"exec \"$cc\" %s --launcher%s \"$@\"\n",
		name, shDoubleQuote(bin), shDoubleQuote(native), direct, name, boundary, name, boundary)
}

// renderRoutedHostShim hands native probes through and starts everything else on the provider's route.
func renderRoutedHostShim(bin, name, native string, provider route.ProviderID) []byte {
	return fmt.Appendf(nil, shimHead+"%s entry point for external hosts on the %s provider.\n"+
		"cc=%s\nnative=%s\n"+
		"if [ -f \"$native\" ] && [ -x \"$native\" ] && [ ! \"$native\" -ef \"$0\" ]; then\n"+
		"  case \"${1:-}\" in --version|--help|-h) exec \"$native\" \"$@\" ;; esac\n"+
		"  exec \"$cc\" %s --launcher \"$native\" --provider %s -- \"$@\"\n"+
		"fi\n"+
		"exec \"$cc\" %s --launcher --provider %s -- \"$@\"\n",
		name, provider, shDoubleQuote(bin), shDoubleQuote(native), name, provider, name, provider)
}
