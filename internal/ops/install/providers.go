package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/store/vault"
)

// providerShimFile is the one script every claude-<provider> link runs; it reads the provider from its own name.
const providerShimFile = "claude-provider"

// RenderProviderShim builds bin/claude-provider: the claude launcher on the provider its link's name carries.
func RenderProviderShim(bin string) []byte {
	return fmt.Appendf(nil, shimHead+"claude on the provider named by the link it runs as (claude-<provider>), for hosts "+
		"that take one binary path.\n"+
		"cc=%[1]s\n"+
		"p=${0##*/}; p=${p#claude-}\n"+
		"[ \"$p\" != provider ] || { echo \"run it as claude-<provider>, a link to %[2]s\" >&2; exit 64; }\n"+
		"[ -x \"$cc\" ] || { echo \"claude-$p: $cc is missing\" >&2; exit 127; }\n"+
		"case \"${1:-}\" in /*) n=$1; shift; exec \"$cc\" claude --launcher \"$n\" --provider \"$p\" \"$@\" ;; esac\n"+
		"exec \"$cc\" claude --launcher --provider \"$p\" \"$@\"\n", shDoubleQuote(bin), providerShimFile)
}

// shimProviders lists the registry providers with an enabled profile of their own; a machine with no vault lists none.
func shimProviders(ctx context.Context) ([]string, error) {
	reg, err := shimRegistry(ctx)
	if reg == nil || err != nil {
		return nil, err
	}
	var out []string
	for _, spec := range reg.AllProviders() {
		if spec.Disabled {
			continue
		}
		for _, prof := range reg.AllProfiles(spec.ID) {
			if !prof.Disabled {
				out = append(out, string(spec.ID))
				break
			}
		}
	}
	return out, nil
}

// shimRegistry loads the provider registry from the vault; nil with no error when no vault exists yet.
func shimRegistry(ctx context.Context) (*registry.Registry, error) {
	store, err := vault.OpenReadOnly(ctx, vault.Options{Path: paths.VaultPath(), Timeout: 2 * time.Second})
	if errors.Is(err, vault.ErrNotInitialized) || errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = store.Close() }()
	return registry.LoadFromVault(assets.ProviderDefaults(), store)
}

// routeProviderEnabled reports an enabled provider with an enabled account, its implicit one included.
func routeProviderEnabled(ctx context.Context, provider route.ProviderID) (bool, error) {
	reg, err := shimRegistry(ctx)
	if reg == nil || err != nil {
		return false, err
	}
	if spec, ok := reg.Provider(provider); !ok || spec.Disabled {
		return false, nil
	}
	return slices.ContainsFunc(reg.Accounts(provider), func(p registry.ProfileSpec) bool { return !p.Disabled }), nil
}

// syncProviderShims writes claude-provider and one claude-<provider> link per shimProviders entry into the bin dir.
func syncProviderShims(o Options, home, binDir, bin string, dryRun bool) []Step {
	if binDir == "" || filepath.Clean(binDir) != filepath.Join(home, ".claude", "bin") {
		return nil
	}
	dir := filepath.Clean(binDir)
	steps := []Step{*syncProviderShim(o, dir, bin, dryRun)}
	providers, err := shimProviders(context.Background())
	if err != nil {
		return append(steps, Step{Name: "claude-provider-links", Path: dir, Status: Skipped,
			Reason: "provider registry unreadable: " + err.Error()})
	}
	want := map[string]bool{}
	for _, p := range providers {
		want["claude-"+p] = true
		steps = append(steps, syncProviderLink(dir, p, dryRun))
	}
	return append(steps, dropProviderLinks(dir, want, dryRun)...)
}

func syncProviderShim(o Options, binDir, bin string, dryRun bool) *Step {
	step := Step{Name: "claude-provider-shim", Path: filepath.Join(binDir, providerShimFile),
		Reason: "claude launcher on the provider its link names"}
	want := RenderProviderShim(bin)
	prev, foreign, err := readShim(step.Path)
	if err != nil && !os.IsNotExist(err) {
		step.Status, step.Reason = Failed, err.Error()
		return &step
	}
	switch {
	case err == nil && !foreign && executableContent(step.Path, prev, want):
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

// syncProviderLink points claude-<provider> at claude-provider, replacing an older per-provider script of this install.
func syncProviderLink(binDir, provider string, dryRun bool) Step {
	name := "claude-" + provider
	step := Step{Name: name + "-link", Path: filepath.Join(binDir, name), Reason: "claude launcher on --provider " + provider}
	if target, err := os.Readlink(step.Path); err == nil && target == providerShimFile {
		step.Status = Unchanged
		return step
	}
	_, foreign, err := readShim(step.Path)
	switch {
	case err == nil && foreign:
		step.Status, step.Reason = Skipped, "a file not written by this install is there; left alone"
		return step
	case err != nil && !os.IsNotExist(err):
		step.Status, step.Reason = Failed, err.Error()
		return step
	}
	step.Status, step.Reason = Replace, step.Reason+"; now a link to "+providerShimFile
	if os.IsNotExist(err) {
		step.Status = Install
	}
	if dryRun {
		return step
	}
	_ = os.Remove(step.Path)
	if err := os.Symlink(providerShimFile, step.Path); err != nil {
		step.Status, step.Reason = Failed, err.Error()
		return step
	}
	if step.Status == Install {
		step.Status = Installed
	} else {
		step.Status = Replaced
	}
	return step
}

// dropProviderLinks removes claude-<provider> links to claude-provider whose provider has no enabled profile now.
func dropProviderLinks(binDir string, want map[string]bool, dryRun bool) []Step {
	entries, err := os.ReadDir(binDir)
	if err != nil {
		return nil
	}
	var steps []Step
	for _, e := range entries {
		name := e.Name()
		path := filepath.Join(binDir, name)
		if !strings.HasPrefix(name, "claude-") || want[name] || name == providerShimFile {
			continue
		}
		if target, err := os.Readlink(path); err != nil || target != providerShimFile {
			continue
		}
		step := Step{Name: name + "-link", Path: path, Status: Replace, Reason: "removed: its provider has no enabled profile"}
		if !dryRun {
			if err := os.Remove(path); err != nil {
				step.Status, step.Reason = Failed, err.Error()
			} else {
				step.Status = Replaced
			}
		}
		steps = append(steps, step)
	}
	return steps
}
