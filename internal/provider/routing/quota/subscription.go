package quota

import (
	"math"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
)

const (
	shortLimit         = time.Minute      // a 429 asking for less than this is a short limit (rule 5)
	shortWindow        = 5 * time.Minute  // two short limits inside it are a hold (rule 4)
	shortHold          = 15 * time.Minute // that hold's length
	unstatedHold       = 30 * time.Minute // a limit that states no end; doubles per consecutive one
	unstatedMax        = 5 * time.Hour
	utilizationStep    = 0.01 // a reading is stored only when it moved this far, so most answers write nothing
	reasonSubscription = "subscription"
)

// Subscription is one subscription login's last limit reading and counters; it outlives the hold it explains.
type Subscription struct {
	Limits  meter.SubscriptionLimits `json:"limits,omitzero"`
	Rule    int                      `json:"rule,omitempty"`    // the billing rule behind the current hold
	Strikes int                      `json:"strikes,omitempty"` // consecutive limits that stated no end
	Short   time.Time                `json:"short,omitzero"`    // the last short limit
}

// RecordSubscription applies billing rules 3-5 to one answer from a subscription login and returns the rule that
// fired, 0 for none. An ordinary answer whose reading has not moved takes a read lock only and writes nothing.
func (t *Tracker) RecordSubscription(
	login route.LoginID, a meter.SubscriptionAnswer, policy meter.SubscriptionPolicy, now time.Time,
) (int, error) {
	if t == nil {
		return 0, nil
	}
	limited := a.Limited || a.Limits.Limited(policy.Resolved().HoldAt)
	if !limited && !t.subscriptionMoved(login, a.Limits) {
		return 0, nil
	}
	rule := 0
	err := t.mutate(login, "", now, func(state *Snapshot) bool {
		sub := state.Subscriptions[login]
		if a.Limits.Seen() {
			sub.Limits = a.Limits
		}
		switch {
		case !limited:
			if sub.Rule == meter.BillingRuleHold {
				rule = meter.BillingRuleProbe
			}
			sub.Rule, sub.Strikes = 0, 0
		case shortAnswer(a) && now.Sub(sub.Short) >= shortWindow:
			sub.Short, rule = now, meter.BillingRuleRetry
		default:
			rule, sub.Rule = meter.BillingRuleHold, meter.BillingRuleHold
			applyHold(state, login, "", Hold{Until: holdEnd(a, &sub, now), Seen: now, Reason: reasonSubscription})
		}
		if state.Subscriptions == nil {
			state.Subscriptions = make(map[route.LoginID]Subscription)
		}
		state.Subscriptions[login] = sub
		return true
	})
	return rule, err
}

// subscriptionMoved reports whether an ordinary answer changes what is stored: a probe to settle, or a new reading.
func (t *Tracker) subscriptionMoved(login route.LoginID, limits meter.SubscriptionLimits) bool {
	t.mu.RLock()
	sub := t.state.Subscriptions[login]
	t.mu.RUnlock()
	if sub.Rule != 0 || sub.Strikes != 0 {
		return true
	}
	if !limits.Seen() {
		return false
	}
	return limits.Status != sub.Limits.Status || math.Abs(limits.Peak()-sub.Limits.Peak()) >= utilizationStep
}

// shortAnswer is rule 5's trigger: a 429 that states under a minute or nothing, on a login the provider still allows.
func shortAnswer(a meter.SubscriptionAnswer) bool {
	allowed := !a.Limits.Seen() || a.Limits.Status == meter.SubscriptionAllowed
	return a.Limited && !a.Quota && allowed && a.RetryAfter < shortLimit
}

// holdEnd is when a held subscription is tried again: the stated reset, else Retry-After, else a doubling default.
func holdEnd(a meter.SubscriptionAnswer, sub *Subscription, now time.Time) time.Time {
	stated := a.Limits.Seen() && (a.Limits.Status != meter.SubscriptionAllowed || !a.Limited)
	switch {
	case stated && a.Limits.ResetAt.After(now):
		sub.Strikes = 0
		return a.Limits.ResetAt
	case a.RetryAfter >= shortLimit:
		sub.Strikes = 0
		return now.Add(a.RetryAfter)
	case shortAnswer(a):
		return now.Add(shortHold)
	}
	wait := min(unstatedHold<<min(sub.Strikes, 4), unstatedMax)
	sub.Strikes++
	return now.Add(wait)
}
