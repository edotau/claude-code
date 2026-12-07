package launch

import (
	"context"
	"fmt"
	"slices"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/route"
)

// SecretReader is the part of the vault store CapEnv needs; *vault.Store satisfies it.
type SecretReader interface {
	GetSecret(ctx context.Context, name string) (string, error)
}

// CapEnv resolves the vault references (`@secret:<NAME>`) of every capability that applies to the agent and runner
// into NAME=value pairs for the child's own environment; D7 (a). A missing secret is an error naming the secret.
func CapEnv(ctx context.Context, set capability.Set, agent route.AgentID, runner route.Runner, secrets SecretReader) ([]string, error) {
	byEnv := map[string]string{}
	for _, c := range set.For(agent, runner) {
		for env, name := range c.SecretRefs() {
			byEnv[env] = name
		}
	}
	if len(byEnv) == 0 {
		return nil, nil
	}
	if secrets == nil {
		return nil, fmt.Errorf("launch: capability secrets need the vault, which is not open")
	}
	names := make([]string, 0, len(byEnv))
	for env := range byEnv {
		names = append(names, env)
	}
	slices.Sort(names)
	out := make([]string, 0, len(names))
	for _, env := range names {
		val, err := secrets.GetSecret(ctx, byEnv[env])
		if err != nil {
			return nil, fmt.Errorf("launch: capability env %s: secret %q: %w", env, byEnv[env], err)
		}
		out = append(out, env+"="+val)
	}
	return out, nil
}
