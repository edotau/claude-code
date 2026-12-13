package doctor

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/store/reachdb"
)

// Credentials reports login health from the login state file, then reach.db for a login it leaves unknown; no probe.
func Credentials(loginStatePath, reachDBPath string, now func() time.Time) Check {
	return NewCheck("credentials", "providers", func(ctx context.Context) []Finding {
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
		cells := loginCells(ctx, reachDBPath)
		out := make([]Finding, 0, len(ids))
		for _, id := range ids {
			st := logins[id]
			if rows := cells[id]; len(rows) > 0 && (st.Health == "" || st.Health == reach.HealthUnknown) {
				out = append(out, matrixFinding(id, rows))
				continue
			}
			out = append(out, loginFinding(id, st, now()))
		}
		return out
	})
}

// loginCells groups the stored reach.db checks by login; a missing or unreadable store yields none (Matrix reports it).
func loginCells(ctx context.Context, reachDBPath string) map[route.LoginID][]reach.Check {
	if _, err := os.Stat(reachDBPath); err != nil {
		return nil
	}
	db, err := reachdb.OpenReadOnly(ctx, reachDBPath)
	if err != nil {
		return nil
	}
	defer func() { _ = db.Close() }()
	checks, err := db.List(ctx)
	if err != nil {
		return nil
	}
	out := map[route.LoginID][]reach.Check{}
	for _, c := range checks {
		id := c.Cell.Provider.Login(c.Cell.Profile)
		out[id] = append(out[id], c)
	}
	return out
}

// matrixFinding states a login's health from its discovery rows: one verified cell proves the credential worked.
func matrixFinding(id route.LoginID, rows []reach.Check) Finding {
	var ok int
	var auth reach.AuthKind
	var newest time.Time
	var kinds []string
	for _, c := range rows {
		if auth == "" {
			auth = c.Cell.Auth
		}
		if c.CheckedAt.After(newest) {
			newest = c.CheckedAt
		}
		switch {
		case c.Status == reach.CheckOK:
			ok++
		case c.ErrorKind != "" && !slices.Contains(kinds, c.ErrorKind):
			kinds = append(kinds, c.ErrorKind)
		}
	}
	detail := fmt.Sprintf("reach.db: %d of %d cells verified, last checked %s", ok, len(rows),
		newest.UTC().Format(time.DateOnly))
	if ok > 0 {
		return finding(StatusOK, loginSummary(id, string(reach.HealthOK), auth), detail, "")
	}
	slices.Sort(kinds)
	return finding(StatusWarn, loginSummary(id, "no verified cell", auth), detail+": "+strings.Join(kinds, ", "),
		fmt.Sprintf("claude-code %s login --profile %s", id.Provider(), id.Profile()))
}

// loginSummary omits the auth parentheses when no auth kind is recorded, so a row never ends in "()".
func loginSummary(id route.LoginID, health string, auth reach.AuthKind) string {
	if health == "" {
		health = string(reach.HealthUnknown)
	}
	if auth == "" {
		return fmt.Sprintf("%s: %s", id, health)
	}
	return fmt.Sprintf("%s: %s (%s)", id, health, auth)
}

func loginFinding(id route.LoginID, st reach.LoginState, now time.Time) Finding {
	summary := loginSummary(id, string(st.Health), st.Auth)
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
	return finding(StatusSkip, summary, "no health recorded in the login state or reach.db", "")
}
