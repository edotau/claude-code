package quota

import (
	"math"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
)

// Subscription limits: a 429 under shortLimit is short (rule 5), two inside shortWindow hold for shortHold (rule 4).
const (
	shortLimit         = time.Minute
	shortWindow        = 5 * time.Minute
	shortHold          = 15 * time.Minute
	unstatedHold       = 30 * time.Minute
	unstatedMax        = 5 * time.Hour
	statedMax          = 8 * 24 * time.Hour
	utilizationStep    = 0.01
	reasonSubscription = "subscription"
)

// Subscription is a login's last limit reading and counters; Yield leads the failover until the bar, Model is the held one.
type Subscription struct {
	Limits  meter.SubscriptionLimits `json:"limits,omitzero"`
	Rule    int                      `json:"rule,omitempty"`
	Strikes int                      `json:"strikes,omitempty"`
	Short   time.Time                `json:"short,omitzero"`
	Yield   time.Time                `json:"yield,omitzero"`
	Model   route.ModelID            `json:"model,omitempty"`
}

// RecordSubscription applies billing rules 3-5 to one answer, scoped by model, and returns the rule that fired, 0 for none.
func (t *Tracker) RecordSubscription(
	login route.LoginID, model route.ModelID, a meter.SubscriptionAnswer, policy meter.SubscriptionPolicy, now time.Time,
) (int, error) {
	if t == nil {
		return 0, nil
	}
	limited := a.Limited || a.Limits.Limited(policy.Resolved().HoldAt)
	if !limited && !t.subscriptionMoved(login, model, a.Limits) {
		return 0, nil
	}
	rule := 0
	err := t.mutate(login, model, now, func(state *Snapshot) bool {
		sub := state.Subscriptions[login]
		if a.Limits.Seen() {
			sub.Limits = a.Limits
		}
		switch {
		case !limited:
			if free, _ := state.Available(login, model, now); !free || !settles(sub, model) {
				break
			}
			if sub.Rule == meter.BillingRuleHold {
				rule = meter.BillingRuleProbe
			}
			sub.Rule, sub.Strikes, sub.Yield, sub.Model = 0, 0, time.Time{}, ""
		case !a.Limited:
			rule, sub.Rule = meter.BillingRuleHold, meter.BillingRuleHold
			sub.Yield = yieldEnd(a, now)
		case shortAnswer(a) && now.Sub(sub.Short) >= shortWindow:
			sub.Short, rule = now, meter.BillingRuleRetry
		default:
			rule, sub.Rule = meter.BillingRuleHold, meter.BillingRuleHold
			until := holdEnd(a, &sub, state.Holds[login][model].Until, now)
			applyHold(state, login, model, Hold{Until: until, Seen: now, Reason: reasonSubscription})
			sub.Model = model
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
func (t *Tracker) subscriptionMoved(login route.LoginID, model route.ModelID, limits meter.SubscriptionLimits) bool {
	_ = t.Refresh()
	t.mu.RLock()
	sub := t.state.Subscriptions[login]
	t.mu.RUnlock()
	if (sub.Rule != 0 || sub.Strikes != 0) && settles(sub, model) {
		return true
	}
	if !limits.Seen() {
		return false
	}
	return limits.Status != sub.Limits.Status || math.Abs(limits.Peak()-sub.Limits.Peak()) >= utilizationStep
}

// settles reports whether an answer for model can settle sub's hold: a login-wide one, or that model's own.
func settles(sub Subscription, model route.ModelID) bool {
	return sub.Model == "" || sub.Model == model
}

// shortAnswer is rule 5's trigger: a 429 that states under a minute or nothing, on a login the provider still allows.
func shortAnswer(a meter.SubscriptionAnswer) bool {
	allowed := !a.Limits.Limited(0)
	return a.Limited && !a.Quota && allowed && a.RetryAfter < shortLimit
}

// statedEnd is the end the answer states: its reset, else a Retry-After of at least a minute.
func statedEnd(a meter.SubscriptionAnswer, now time.Time) (time.Time, bool) {
	stated := a.Limits.Limited(0) || (a.Limits.Seen() && !a.Limited)
	switch {
	case stated && a.Limits.ResetAt.After(now):
		return minTime(a.Limits.ResetAt, now.Add(statedMax)), true
	case a.RetryAfter >= shortLimit:
		return now.Add(a.RetryAfter), true
	}
	return time.Time{}, false
}

// yieldEnd is a served answer's Yield: no strike is counted, since the provider still allowed the request.
func yieldEnd(a meter.SubscriptionAnswer, now time.Time) time.Time {
	if end, ok := statedEnd(a, now); ok {
		return end
	}
	return now.Add(unstatedHold)
}

// holdEnd is when a held subscription is tried again: the stated end, else a default that doubles per episode.
func holdEnd(a meter.SubscriptionAnswer, sub *Subscription, held, now time.Time) time.Time {
	if end, ok := statedEnd(a, now); ok {
		sub.Strikes = 0
		return end
	}
	if shortAnswer(a) {
		return now.Add(shortHold)
	}
	if held.After(now) {
		return held
	}
	wait := min(unstatedHold<<min(sub.Strikes, 4), unstatedMax)
	sub.Strikes++
	return now.Add(wait)
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
