package doctor

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/inventory"
)

// Credentials reports the recorded login health per provider and profile from the login state file; it never probes.
func Credentials(loginStatePath string, now func() time.Time) Check {
	return NewCheck("credentials", "providers", func(context.Context) []Finding {
		logins, err := inventory.NewStateStore(loginStatePath).Load()
		if err != nil {
			return []Finding{finding(StatusFail, "login state unreadable: "+loginStatePath, err.Error(), "")}
		}
		if len(logins) == 0 {
			return []Finding{finding(StatusSkip, "no login state recorded", loginStatePath, "claude-code doctor")}
		}
		ids := make([]route.LoginID, 0, len(logins))
		for id := range logins {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		out := make([]Finding, 0, len(ids))
		for _, id := range ids {
			out = append(out, loginFinding(id, logins[id], now()))
		}
		return out
	})
}

func loginFinding(id route.LoginID, st reach.LoginState, now time.Time) Finding {
	summary := fmt.Sprintf("%s: %s (%s)", id, st.Health, st.Auth)
	switch st.Health {
	case reach.HealthOK:
		if !st.ExpiresAt.IsZero() && st.ExpiresAt.Before(now) {
			return finding(StatusWarn, summary, "credential expired at "+st.ExpiresAt.Format(time.RFC3339), "")
		}
		return finding(StatusOK, summary, "", "")
	case reach.HealthNeedsLogin, reach.HealthExpired:
		return finding(StatusWarn, summary, st.Source, "")
	case reach.HealthError:
		return finding(StatusFail, summary, st.Source, "")
	}
	return finding(StatusSkip, summary, "", "")
}
