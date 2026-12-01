package claude

import (
	"encoding/json"
	"fmt"
	"os"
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

// applyAdvisor sets advisorModel and the proxy mark only on a proxied --model fable launch with a source available.
func applyAdvisor(plan *agent.Plan, a advisorLaunch) error {
	if !a.proxied || a.o.Model == "" || !namesFable(a.o.Model) || !advisorAvailable() {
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
