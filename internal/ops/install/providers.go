package install

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
)

// providerShimProviders are the providers that get a <binDir>/claude-<provider> launcher for one-binary hosts.
var providerShimProviders = []string{"anthropic", "databricks"}

// RenderProviderShim builds bin/claude-<provider>: the claude launcher with --provider set before the host's arguments.
func RenderProviderShim(bin, provider string) []byte {
	return fmt.Appendf(nil, shimHead+"claude on the %[2]s provider, for hosts that take one binary path.\n"+
		"cc=%[1]s\n"+
		"[ -x \"$cc\" ] || { echo \"claude-%[2]s: $cc is missing\" >&2; exit 127; }\n"+
		"case \"${1:-}\" in /*) n=$1; shift; exec \"$cc\" claude --launcher \"$n\" --provider %[2]s \"$@\" ;; esac\n"+
		"exec \"$cc\" claude --launcher --provider %[2]s \"$@\"\n", bin, provider)
}

// syncProviderShims writes one claude-<provider> launcher per providerShimProviders entry into the harness bin dir.
func syncProviderShims(o Options, home, binDir, bin string, dryRun bool) []Step {
	if binDir == "" || filepath.Clean(binDir) != filepath.Join(home, ".claude", "bin") {
		return nil
	}
	steps := make([]Step, 0, len(providerShimProviders))
	for _, p := range providerShimProviders {
		steps = append(steps, *syncProviderShim(o, filepath.Clean(binDir), bin, p, dryRun))
	}
	return steps
}

func syncProviderShim(o Options, binDir, bin, provider string, dryRun bool) *Step {
	step := Step{Name: "claude-" + provider + "-shim", Path: filepath.Join(binDir, "claude-"+provider),
		Reason: "claude launcher on --provider " + provider}
	want := RenderProviderShim(bin, provider)
	prev, foreign, err := readShim(step.Path)
	if err != nil && !os.IsNotExist(err) {
		step.Status, step.Reason = Failed, err.Error()
		return &step
	}
	switch {
	case err == nil && !foreign && bytes.Equal(prev, want):
		step.Status = Unchanged
		return &step
	case foreign:
		step.Reason += "; the file found there moves to " + shimBackupDir(o)
	}
	step.Status = Replace
	if os.IsNotExist(err) {
		step.Status = Install
	}
	if dryRun {
		return &step
	}
	return writeLauncherShim(o, step, want, foreign)
}
