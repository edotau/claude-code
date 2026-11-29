package cli

import (
	"context"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/preflight"
	usagecmd "github.com/edotau/claude-code/internal/dev/usage"
	"github.com/edotau/claude-code/internal/driver/copilot"
	"github.com/edotau/claude-code/internal/driver/gemini"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// preflightRefresh re-lists stale served-endpoint caches within the preflight budget, silently.
func preflightRefresh(ctx context.Context, reg *providers.Registry) {
	now := time.Now()
	ctx, cancel := context.WithTimeout(ctx, preflight.Budget)
	defer cancel()
	preflight.RefreshStale(ctx, reg, preflight.Check(ctx, reg, now), now, false)
}

func init() {
	preflight.RefreshQuota = func(ctx context.Context, key string) { usagecmd.RefreshAccount(ctx, key) }
	preflight.WarmGemini = func(ctx context.Context) { _, _ = gemini.Quotas(ctx) }
}

// preflightDiscover re-seals one profile's model snapshot within the preflight budget.
func preflightDiscover(ctx context.Context, profile string) int {
	ctx, cancel := context.WithTimeout(ctx, preflight.Budget)
	defer cancel()
	if err := copilot.RefreshProfile(ctx, profile); err != nil {
		return helptext.Fail("preflight: %v", err)
	}
	return 0
}

// preflightLive runs the post-install pong round against the running binary.
func preflightLive(ctx context.Context, reg *providers.Registry, profile string) int {
	bin, err := os.Executable()
	if err != nil {
		return helptext.Fail("preflight: %v", err)
	}
	var pongs []preflight.Pong
	if profile != "" {
		pongs = preflight.RunProfilePongs(ctx, os.Stdout, reg, bin, profile)
		if len(pongs) == 0 {
			return helptext.Fail("preflight: no pong ran for %q (unknown, non-Databricks or no credential)", profile)
		}
	} else {
		pongs = preflight.RunInstallStep(ctx, os.Stdout, reg, bin, time.Now(), true)
		if len(pongs) == 0 && pinsBroken(ctx, reg) { // a vault error skips every pong; that must not exit 0
			return helptext.Fail("preflight: no pong ran: the pin check failed (see the fix rows above)")
		}
	}
	if slices.ContainsFunc(pongs, func(p preflight.Pong) bool { return !p.OK }) {
		return 1
	}
	return 0
}

var preflightPage = helptext.Page{
	Usage: "claude-code models preflight [--live [--profile <p>|all]]\nclaude-code models preflight --refresh|--discover <profile>",
	About: "Print each agent's pin check; --live also refreshes stale listings and runs the post-install pong round.\n" +
		"--refresh only re-lists stale listings, silently.\n" +
		"--discover re-seals one profile's model snapshot (Databricks or github), silently (a launch spawns it when expired).",
}

// cmdPreflight is `models preflight [--live|--refresh]`: pin rows, the post-install step, or a silent re-list.
func cmdPreflight(args []string) int {
	fs := helptext.NewFlagSet("models preflight", preflightPage)
	live := fs.Bool("live", false, "refresh stale listings and ask each pinned agent for pong")
	profile := fs.String("profile", "", "with --live: pong every agent on this profile, or all Databricks profiles (all)")
	refresh := fs.Bool("refresh", false, "re-list stale served-endpoint caches, print nothing")
	discover := fs.String("discover", "", "re-seal one profile's model snapshot (Databricks or github)")
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	if msg := preflightConflict(*discover, *live, *refresh, *profile); msg != "" {
		return helptext.Fail("preflight: %s", msg)
	}
	ctx := context.Background()
	if *discover != "" {
		return preflightDiscover(ctx, *discover)
	}
	reg, err := providers.Load()
	if err != nil {
		return helptext.Fail("preflight: %v", err)
	}
	return preflightReport(ctx, reg, *refresh, *live, *profile)
}

// pinsBroken reports whether the pin check hit an unreadable vault (a StatusError row).
func pinsBroken(ctx context.Context, reg *providers.Registry) bool {
	return slices.ContainsFunc(preflight.Check(ctx, reg, time.Now()), func(p preflight.Pin) bool { return p.Status == preflight.StatusError })
}

// preflightConflict names the flag combination that would silently drop a flag, or "" when valid.
func preflightConflict(discover string, live, refresh bool, profile string) string {
	switch {
	case discover != "" && (live || refresh || profile != ""):
		return "--discover cannot be combined with --live, --refresh or --profile"
	case profile != "" && !live:
		return "--profile requires --live"
	case refresh && live:
		return "--refresh cannot be combined with --live"
	}
	return ""
}

// preflightReport runs the refresh or live step when asked, else prints each agent's pin check.
func preflightReport(ctx context.Context, reg *providers.Registry, refresh, live bool, profile string) int {
	if refresh {
		preflightRefresh(ctx, reg)
		return 0
	}
	if live {
		return preflightLive(ctx, reg, profile)
	}
	for _, p := range preflight.Check(ctx, reg, time.Now()) {
		fmt.Printf("%-8s %-9s %s\n", p.Agent, p.Status, p.Line())
	}
	return 0
}

// preflightSpec is the `models preflight` completion node.
func preflightSpec() *helptext.Node {
	return &helptext.Node{Flags: []helptext.Flag{{Name: "discover"}, {Name: "live", IsBool: true}, {Name: "profile"}, {Name: "refresh", IsBool: true}}}
}
