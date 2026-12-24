package meter

import "time"

// SubscriptionSchema versions SubscriptionLimits and SubscriptionLimitHit records.
const SubscriptionSchema = 1

// Anthropic subscription (claude.ai login) rate-limit headers; names observed on a 200 answer on 2026-12-12.
const (
	HeaderUnifiedStatus        = "anthropic-ratelimit-unified-status"
	HeaderUnifiedReset         = "anthropic-ratelimit-unified-reset"
	HeaderUnifiedClaim         = "anthropic-ratelimit-unified-representative-claim"
	HeaderUnifiedFallbackPct   = "anthropic-ratelimit-unified-fallback-percentage"
	HeaderUnifiedOverageStatus = "anthropic-ratelimit-unified-overage-status"
	HeaderUnifiedOverageReason = "anthropic-ratelimit-unified-overage-disabled-reason"
	HeaderUnified7dStatus      = "anthropic-ratelimit-unified-7d-status"
	HeaderUnified7dUtilization = "anthropic-ratelimit-unified-7d-utilization"
	HeaderUnified7dReset       = "anthropic-ratelimit-unified-7d-reset"
)

// SubscriptionStatus is the value of a unified status header.
type SubscriptionStatus string

// Subscription statuses; only allowed is observed on unified-status, rejected was seen on overage-status.
const (
	SubscriptionAllowed        SubscriptionStatus = "allowed"
	SubscriptionAllowedWarning SubscriptionStatus = "allowed_warning"
	SubscriptionRejected       SubscriptionStatus = "rejected"
)

// SubscriptionWindow is one rolling window's reading; Seen is false when its headers were absent.
type SubscriptionWindow struct {
	Seen        bool               `json:"seen,omitempty"`
	Status      SubscriptionStatus `json:"status,omitempty"`
	Utilization float64            `json:"utilization,omitempty"`
	ResetAt     time.Time          `json:"reset_at,omitzero"`
}

// SubscriptionLimits is the unified rate-limit reading of one subscription answer.
type SubscriptionLimits struct {
	Schema              int                `json:"schema"`
	ObservedAt          time.Time          `json:"observed_at"`
	Status              SubscriptionStatus `json:"status,omitempty"`
	ResetAt             time.Time          `json:"reset_at,omitzero"`
	RepresentativeClaim string             `json:"representative_claim,omitempty"`
	SevenDay            SubscriptionWindow `json:"seven_day,omitzero"`
	FallbackPercentage  float64            `json:"fallback_percentage,omitempty"`
	OverageStatus       SubscriptionStatus `json:"overage_status,omitempty"`
	OverageReason       string             `json:"overage_disabled_reason,omitempty"`
}

// Seen reports that the answer carried the unified status header at all.
func (l SubscriptionLimits) Seen() bool { return l.Status != "" }

// Peak is the seven-day window's utilization, the one window Anthropic reports (no 5h headers seen, 2026-12-12).
func (l SubscriptionLimits) Peak() float64 {
	return l.SevenDay.Utilization
}

// PeakAt is Peak as of now: a window whose reset has passed reads as empty, so a stale reading does not linger.
func (l SubscriptionLimits) PeakAt(now time.Time) float64 {
	if w := l.SevenDay; w.ResetAt.IsZero() || w.ResetAt.After(now) {
		return w.Utilization
	}
	return 0
}

// Limited reports rule 4's trigger: a refusing status or a window at or past holdAt.
func (l SubscriptionLimits) Limited(holdAt float64) bool {
	if !l.Seen() {
		return false
	}
	refused := l.Status != SubscriptionAllowed && l.Status != SubscriptionAllowedWarning
	return refused || (holdAt > 0 && l.Peak() >= holdAt)
}

// Subscription routing bars (rules 4 and 8); Go defaults the routing overlay may override.
const (
	DefaultSubscriptionHoldAt    = 0.95
	DefaultSubscriptionLeafBelow = 0.80
)

// SubscriptionPolicy holds the utilization bars, the leaf switch and the model offload switch; zero bars are defaults.
type SubscriptionPolicy struct {
	HoldAt    float64 `json:"hold_at,omitempty"`
	LeafBelow float64 `json:"leaf_below,omitempty"`
	Leaves    bool    `json:"leaves,omitempty"`
	Offload   *bool   `json:"offload,omitempty"`
}

// Offloads reports the model offload switch, which is on unless the overlay writes it false.
func (p SubscriptionPolicy) Offloads() bool { return p.Offload == nil || *p.Offload }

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
	BillingRuleHeld  = 2
	BillingRuleProbe = 3
	BillingRuleHold  = 4
	BillingRuleRetry = 5
	BillingRuleAuth  = 6
	BillingRuleAPI   = 7
	BillingRuleLeaf  = 8
)

// SubscriptionAnswer is what the proxy saw of one answer from a subscription login.
type SubscriptionAnswer struct {
	Limits     SubscriptionLimits
	Limited    bool
	Quota      bool
	RetryAfter time.Duration
}
