package agent

import (
	"context"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
)

// HealthyRows returns the Databricks registry rows ready to run model on opencode from cached health only (no network).
func HealthyRows(model string, now time.Time) (rows []string, skipped []Finding) {
	reg, err := providers.Load()
	if err != nil || reg == nil {
		detail := "providers registry unavailable"
		if err != nil {
			detail = err.Error()
		}
		return nil, []Finding{{Check: "registry", Detail: detail}}
	}
	ctx := PeekContext(context.Background())
	if f := healthyCLIFinding(ctx); f != nil {
		return nil, []Finding{*f}
	}
	st := loadState()
	for _, name := range providers.DatabricksProfiles(reg) {
		p := reg.Row(name)
		if p == nil {
			continue
		}
		if f := healthyRowFinding(ctx, p, st, model, now); f != nil {
			skipped = append(skipped, *f)
			continue
		}
		rows = append(rows, name)
	}
	return rows, skipped
}

func healthyCLIFinding(ctx context.Context) *Finding {
	bin, err := paths.AgentBin(agentid.OpenCode)
	if err != nil {
		return &Finding{Check: "cli", Detail: err.Error()}
	}
	if CLIVersionAt(ctx, bin) == "" {
		return &Finding{Check: "cli", Detail: "opencode: version probe of " + bin + " gave no answer"}
	}
	if note, policy := CLIVersionDrift(ctx, agentid.OpenCode); note != "" && policy == VersionRequire {
		return &Finding{Check: "cli", Detail: note}
	}
	return nil
}

func healthyRowFinding(ctx context.Context, p *providers.Provider, st router.State, model string, now time.Time) *Finding {
	account := router.AccountOf(p)
	if reason, marked := st.AuthMarked(account, now); marked && !st.VerifiedOK(account, workspaceKey(p), verdictFP(ctx, p), now) {
		return &Finding{Check: "auth", Profile: p.Name, Detail: p.Name + " is auth-marked: " + reason}
	}
	if fs := checkWorkspaceCached(ctx, p, st, now, DefaultToolsTimeout, &Preflight{}, true); len(fs) > 0 {
		return &fs[0]
	}
	if f := cachedTokenFinding(ctx, p, now); f != nil {
		return f
	}
	if st[account].Status(now) == router.StateExhausted || st.CoolingUntil(account).After(now) || StallHeld(st, account, agentid.OpenCode, now) {
		return &Finding{Check: "quota", Profile: p.Name, Model: model, Detail: p.Name + " is cooling on quota or stall hold"}
	}
	target := providers.ConcreteModel(agentid.OpenCode, p, model)
	if _, failed, _ := checkServed(agentid.OpenCode, p, target, now); failed != nil {
		return failed
	}
	return nil
}

func cachedTokenFinding(ctx context.Context, p *providers.Provider, now time.Time) *Finding {
	kind := providers.CredentialKind(ctx, p)
	if p.Auth.Type != providers.AuthOAuth && pairedSPFor(ctx, p) {
		kind = providers.IdentitySP
	}
	if exp, _, ok := providers.TokenExpiryMethodFor(p.Name, kind); ok && !exp.After(now) {
		return &Finding{Check: "token", Profile: p.Name, Detail: p.Name + " token expired: run `" + tokenHint(p) + "`"}
	}
	return nil
}
