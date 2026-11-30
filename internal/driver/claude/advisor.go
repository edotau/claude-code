package claude

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/settings"
	"github.com/edotau/claude-code/internal/proxy"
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

// dropUnavailableAdvisor removes a Fable advisorModel line from user settings.json on a proxied launch when no source
// is configured; a 429 hold never deletes it.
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
