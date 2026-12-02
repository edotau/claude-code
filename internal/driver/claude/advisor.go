package claude

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/settings"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/remote/tailscale"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
)

// advisorSources reads vault/env presence and the proxy's persisted 429 holds only: no mint, refresh or network.
func advisorSources() (token, key, tokenHeld, keyHeld bool) {
	st, now := router.LoadState(), time.Now()
	held := func(src string) bool { return st.CoolingUntil(router.AdvisorAccount(src)).After(now) }
	if reg, err := providers.Load(); err == nil && reg.Providers["anthropic"] != nil {
		key = providers.CredentialPresent(reg.Providers["anthropic"])
	}
	return providers.HasSecret(providers.OAuthTokenEnv) != "", key, held(router.AdvisorSubscription), held(router.AdvisorAPIKey)
}

// advisorAvailable is a configured source that is not held; advisorConfigured ignores holds. Vars: test seams.
var (
	advisorAvailable  = func() bool { return router.AdvisorAvailable(advisorSources()) }
	advisorConfigured = func() bool { token, key, _, _ := advisorSources(); return token || key }
)

// namesFable reports whether model resolves to the Fable family.
func namesFable(model string) bool {
	c, _, ok := models.Resolve(model)
	return ok && models.FamilyOf(c) == models.Fable
}

// advisorLaunch is the launch facts applyAdvisor decides on.
type advisorLaunch struct {
	o       agent.LaunchOptions
	proxied bool
	args    []string
}

// ownerHosts lists the tailnet-verified owner machines for the launch policy; a test seam.
var ownerHosts = tailscale.OwnerHosts

// plansDir is the native plan-mode folder of the launch's work dir (empty: the process cwd).
func (a advisorLaunch) plansDir() string {
	workDir := a.o.WorkDir
	if workDir == "" {
		workDir, _ = os.Getwd() // an unreadable cwd names the plans/home folder
	}
	return plans.Home(workDir)
}

// advisorFlag returns the value of --advisor from Claude Code args, or "" if absent.
func advisorFlag(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			break
		}
		if v, ok := strings.CutPrefix(args[i], "--advisor="); ok {
			return strings.TrimSpace(v)
		}
		if args[i] == "--advisor" && i+1 < len(args) {
			return strings.TrimSpace(args[i+1])
		}
	}
	return ""
}

// settingsAdvisor reads advisorModel from user settings.json, returning "" if absent or unreadable.
func settingsAdvisor() string {
	data, err := os.ReadFile(settings.SettingsFile())
	if err != nil {
		return ""
	}
	var s struct {
		AdvisorModel string `json:"advisorModel"`
	}
	if json.Unmarshal(data, &s) != nil {
		return ""
	}
	return strings.TrimSpace(s.AdvisorModel)
}

// applyAdvisor sets advisorModel and the proxy mark on a proxied Fable launch or --advisor/advisorModel Fable session.
func applyAdvisor(plan *agent.Plan, a advisorLaunch) error {
	requested := cmp.Or(advisorFlag(a.args), settingsAdvisor(), a.o.Model)
	if !a.proxied || requested == "" || !namesFable(requested) || !advisorAvailable() {
		return nil
	}
	doc, path, err := launchDoc(*plan)
	if doc == nil || err != nil {
		return err
	}
	id, _ := models.Alias(models.Fable)
	doc["advisorModel"] = id
	if plan.Set == nil {
		plan.Set = map[string]string{}
	}
	mark := proxy.AdvisorHeader + ": " + id
	if h := plan.Set[proc.EnvAnthropicCustomHeaders]; h != "" {
		mark = h + "\n" + mark
	}
	plan.Set[proc.EnvAnthropicCustomHeaders] = mark
	return putLaunchDoc(plan, path, doc)
}

// dropUnavailableAdvisor drops a Fable advisorModel on a proxied launch with no source configured (not a hold).
func dropUnavailableAdvisor(plan agent.Plan) {
	if plan.Set[ProxyKeyEnv] == "" {
		return
	}
	file := settings.SettingsFile()
	data, err := os.ReadFile(file)
	var s struct {
		AdvisorModel string `json:"advisorModel"`
	}
	if err != nil || json.Unmarshal(data, &s) != nil || !namesFable(s.AdvisorModel) || advisorConfigured() {
		return
	}
	backup, dropped, err := settings.DropKeyFileBackup(file, "advisorModel")
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "claude: settings.json advisorModel not removed: %v\n", err)
	case dropped:
		fmt.Fprintf(os.Stderr, "claude: no advisor source configured; advisorModel removed from %s (backup %s)\n", file, backup)
	}
}
