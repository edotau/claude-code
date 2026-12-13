package meter

import "time"

// SubscriptionSchema versions SubscriptionLimits and SubscriptionLimitHit records.
const SubscriptionSchema = 1

// Anthropic subscription (claude.ai login) rate-limit headers; names observed on a 200 answer on 2026-12-12.
const (
	HeaderUnifiedStatus        = "anthropic-ratelimit-unified-status"
	HeaderUnifiedReset         = "anthropic-ratelimit-unified-reset" // unix seconds
	HeaderUnifiedClaim         = "anthropic-ratelimit-unified-representative-claim"
	HeaderUnifiedFallbackPct   = "anthropic-ratelimit-unified-fallback-percentage"
	HeaderUnifiedOverageStatus = "anthropic-ratelimit-unified-overage-status"
	HeaderUnifiedOverageReason = "anthropic-ratelimit-unified-overage-disabled-reason"
	HeaderUnified7dStatus      = "anthropic-ratelimit-unified-7d-status"
	HeaderUnified7dUtilization = "anthropic-ratelimit-unified-7d-utilization" // 0..1
	HeaderUnified7dReset       = "anthropic-ratelimit-unified-7d-reset"
	HeaderUnified5hStatus      = "anthropic-ratelimit-unified-5h-status"      // unverified: named by analogy with 7d
	HeaderUnified5hUtilization = "anthropic-ratelimit-unified-5h-utilization" // unverified
	HeaderUnified5hReset       = "anthropic-ratelimit-unified-5h-reset"       // unverified
)

// SubscriptionStatus is the value of a unified status header.
type SubscriptionStatus string

// Subscription statuses; only allowed is observed on unified-status, rejected was seen on overage-status.
const (
	SubscriptionAllowed        SubscriptionStatus = "allowed"
	SubscriptionAllowedWarning SubscriptionStatus = "allowed_warning" // unverified
	SubscriptionRejected       SubscriptionStatus = "rejected"
)

// SubscriptionWindow is one rolling window's reading; Seen is false when its headers were absent.
type SubscriptionWindow struct {
	Seen        bool               `json:"seen,omitempty"`
	Status      SubscriptionStatus `json:"status,omitempty"`
	Utilization float64            `json:"utilization,omitempty"` // fraction of the window's cap, 0..1
	ResetAt     time.Time          `json:"reset_at,omitzero"`
}

// SubscriptionLimits is the unified rate-limit reading of one subscription answer.
type SubscriptionLimits struct {
	Schema              int                `json:"schema"`
	ObservedAt          time.Time          `json:"observed_at"`
	Status              SubscriptionStatus `json:"status,omitempty"`
	ResetAt             time.Time          `json:"reset_at,omitzero"`
	RepresentativeClaim string             `json:"representative_claim,omitempty"` // seven_day observed
	FiveHour            SubscriptionWindow `json:"five_hour,omitzero"`
	SevenDay            SubscriptionWindow `json:"seven_day,omitzero"`
	FallbackPercentage  float64            `json:"fallback_percentage,omitempty"`
	OverageStatus       SubscriptionStatus `json:"overage_status,omitempty"`
	OverageReason       string             `json:"overage_disabled_reason,omitempty"`
}

// Seen reports that the answer carried the unified status header at all.
func (l SubscriptionLimits) Seen() bool { return l.Status != "" }

// Peak is the highest utilization across the windows that were seen.
func (l SubscriptionLimits) Peak() float64 {
	return max(l.FiveHour.Utilization, l.SevenDay.Utilization)
}

// PeakAt is Peak as of now: a window whose reset has passed reads as empty, so a stale reading does not linger.
func (l SubscriptionLimits) PeakAt(now time.Time) float64 {
	peak := 0.0
	for _, w := range []SubscriptionWindow{l.FiveHour, l.SevenDay} {
		if w.ResetAt.IsZero() || w.ResetAt.After(now) {
			peak = max(peak, w.Utilization)
		}
	}
	return peak
}

// Limited reports rule 4's header trigger: a refusing status, or a window at or past holdAt. The warning status is
// still served, so it counts only through its utilization.
func (l SubscriptionLimits) Limited(holdAt float64) bool {
	if !l.Seen() {
		return false
	}
	refused := l.Status != SubscriptionAllowed && l.Status != SubscriptionAllowedWarning
	return refused || (holdAt > 0 && l.Peak() >= holdAt)
}

// Subscription routing bars (rules 4 and 8); Go defaults the routing overlay may override.
const (
	DefaultSubscriptionHoldAt    = 0.95 // rule 4: hold the subscription at or past this utilization
	DefaultSubscriptionLeafBelow = 0.80 // rule 8: leaves may use the subscription below this utilization
)

// SubscriptionPolicy holds the two utilization bars and the leaf switch; zero bars take the defaults.
type SubscriptionPolicy struct {
	HoldAt    float64 `json:"hold_at,omitempty"`
	LeafBelow float64 `json:"leaf_below,omitempty"`
	Leaves    bool    `json:"leaves,omitempty"` // rule 8: dispatched leaves may bill the subscription and its failover
}

// Resolved fills zero bars with the defaults.
func (p SubscriptionPolicy) Resolved() SubscriptionPolicy {
	if p.HoldAt <= 0 {
		p.HoldAt = DefaultSubscriptionHoldAt
	}
	if p.LeafBelow <= 0 {
		p.LeafBelow = DefaultSubscriptionLeafBelow
	}
	return p
}

// SubscriptionLimitHit is one captured 429 or quota answer; Message is the scrubbed upstream text (shape unverified).
type SubscriptionLimitHit struct {
	Schema      int                `json:"schema"`
	At          time.Time          `json:"at"`
	Provider    string             `json:"provider"`
	Profile     string             `json:"profile"`
	Model       string             `json:"model,omitempty"`
	StatusCode  int                `json:"status_code"`
	Kind        string             `json:"kind"`
	Reason      string             `json:"reason,omitempty"`
	RetryAfterS int64              `json:"retry_after_s,omitempty"`
	Message     string             `json:"message,omitempty"`
	HeaderNames []string           `json:"header_names"`
	Limits      SubscriptionLimits `json:"limits,omitzero"`
}

// Billing rule numbers a subscription-first routing decision logs.
const (
	BillingRuleHeld  = 2 // the subscription login is held: the failover login leads
	BillingRuleProbe = 3 // the hold ended and the subscription answered: its counters clear
	BillingRuleHold  = 4 // a stated limit or utilization at the bar: hold the subscription login
	BillingRuleRetry = 5 // a short 429: wait, replay once
	BillingRuleAuth  = 6 // the subscription login was refused: the failover login serves
	BillingRuleAPI   = 7 // the metered login answered 400/401/403 as auth or quota: a Databricks hop serves
	BillingRuleLeaf  = 8 // a dispatched leaf: subscription below the leaf bar, else credit, else the standing pool
)

// SubscriptionAnswer is what the proxy saw of one answer from a subscription login.
type SubscriptionAnswer struct {
	Limits     SubscriptionLimits
	Limited    bool          // a 429 or a quota refusal
	Quota      bool          // the refusal classified as quota, not rate limit
	RetryAfter time.Duration // zero when the answer stated none
}
