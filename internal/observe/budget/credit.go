package budget

import (
	"context"
	"errors"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
)

// CreditSource supplies a login's credit grant beside the settled spend that draws it down.
type CreditSource interface {
	UsageSource
	Credit(ctx context.Context, login route.LoginID) (grant meter.Credit, ok bool, err error)
}

// CreditLeft is the grant minus the login's charged spend since the grant was set, never below zero. ok is false
// when no grant is set; a grant past its expiry has nothing left. It measures only and refuses nothing.
func CreditLeft(
	ctx context.Context, login route.LoginID, src CreditSource, now time.Time,
) (left meter.MicroUSD, expires time.Time, ok bool, err error) {
	if src == nil {
		return 0, time.Time{}, false, errors.New("credit left: nil source")
	}
	grant, ok, err := src.Credit(ctx, login)
	if err != nil || !ok {
		return 0, time.Time{}, false, err
	}
	if !grant.Expires.IsZero() && !now.Before(grant.Expires) {
		return 0, grant.Expires, true, nil
	}
	_, spend, err := src.Totals(ctx, grant.SetAt, now, string(login.Provider()), string(login.Profile()))
	if err != nil {
		return 0, grant.Expires, true, err
	}
	return max(grant.Granted-spend.USDMicros, 0), grant.Expires, true, nil
}
