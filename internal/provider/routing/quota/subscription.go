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
	statedMax          = 8 * 24 * time.Hour // no stated reset is believed past the longest window plus a day
	utilizationStep    = 0.01               // a reading is stored only when it moved this far, so most answers write nothing
	reasonSubscription = "subscription"
)

// Subscription is one subscription login's last limit reading and counters; it outlives the hold it explains.
type Subscription struct {
	Limits  meter.SubscriptionLimits `json:"limits,omitzero"`
	Rule    int                      `json:"rule,omitempty"`    // the billing rule behind the current hold
	Strikes int                      `json:"strikes,omitempty"` // consecutive limits that stated no end
	Short   time.Time                `json:"short,omitzero"`    // the last short limit
	// Yield is set by utilization at the bar on an answer the provider still allowed: until then the failover login
	// leads and this login stays a hop, so a failing failover never strands the session.
	Yield time.Time `json:"yield,omitzero"`
	// Model is the model the current hold names (Holds[login][Model]); empty for a login-wide hold (D2).
	Model route.ModelID `json:"model,omitempty"`
}

// RecordSubscription applies billing rules 3-5 to one answer from a subscription login and returns the rule that
// fired, 0 for none. An ordinary answer whose reading has not moved takes a read lock only and writes nothing.
// model scopes the answer: a limit naming its model holds that model only, empty holds the login (D2); an allowed
// answer passes the model it served, so it settles a login-wide hold or that model's own.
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
				break // a stream that ended inside a hold, or another model's answer, says nothing about the hold
			}
			if sub.Rule == meter.BillingRuleHold {
				rule = meter.BillingRuleProbe
			}
			sub.Rule, sub.Strikes, sub.Yield, sub.Model = 0, 0, time.Time{}, ""
		case !a.Limited: // an answer that was served never holds the login; the failover only goes first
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
	_ = t.Refresh() // another process may have written the hold this answer settles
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
		return minTime(a.Limits.ResetAt, now.Add(statedMax)), true // a malformed reset header must not hold forever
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
		return held // parallel requests limited inside one running hold are one episode, so one strike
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
