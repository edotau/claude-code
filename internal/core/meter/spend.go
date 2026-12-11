package meter

import (
	"math"
	"math/big"
	"strconv"
	"time"
)

// MicroUSD is an exact amount of money in millionths of a US dollar.
type MicroUSD int64

// Money scale.
const (
	MicrosPerUSD  MicroUSD = 1_000_000 // micro-USD in one dollar
	tokensPerMTok int64    = 1_000_000 // tokens in one price unit
)

// Dollars converts to float64 dollars for display or ratios; never sum the result.
func (m MicroUSD) Dollars() float64 { return float64(m) / float64(MicrosPerUSD) }

// Add returns m + other.
func (m MicroUSD) Add(other MicroUSD) MicroUSD { return m + other }

// FormatUSD renders the exact amount as "$1.50", "$0.000123" or "-$2.00": at least two decimals, at most six.
func (m MicroUSD) FormatUSD() string {
	if m == 0 {
		return "$0.00"
	}
	var buf [32]byte
	n := 0
	v := uint64(m)
	if m < 0 {
		buf[n] = '-'
		n++
		v = uint64(-(m + 1)) + 1 // safe for the minimum int64
	}
	buf[n] = '$'
	n++
	whole := v / uint64(MicrosPerUSD)
	rem := v % uint64(MicrosPerUSD)
	out := strconv.AppendUint(buf[:n], whole, 10)
	out = append(out, '.')
	var frac [6]byte
	for i := 5; i >= 0; i-- {
		frac[i] = byte('0' + rem%10)
		rem /= 10
	}
	end := 6
	for end > 2 && frac[end-1] == '0' {
		end--
	}
	out = append(out, frac[:end]...)
	return string(out)
}

// Billing says how the serving profile is charged.
type Billing string

// Billing kinds.
const (
	BillingAPI          Billing = "api"          // charged per use at the price row
	BillingSubscription Billing = "subscription" // a plan already paid for; no marginal charge
	BillingFree         Billing = "free"         // an endpoint with no charge
	BillingUnknown      Billing = "unknown"      // not stated, or a sum over different kinds
)

// Valid reports one of the four kinds.
func (b Billing) Valid() bool {
	switch b {
	case BillingAPI, BillingSubscription, BillingFree, BillingUnknown:
		return true
	}
	return false
}

// Charged reports that usage under this billing costs real money (only api does).
func (b Billing) Charged() bool { return b == BillingAPI }

// Spend is what usage cost; on subscription and free rows USDMicros is 0 and ShadowMicros holds the list equivalent.
type Spend struct {
	USDMicros    MicroUSD `json:"usd_micros,omitempty"`
	ShadowMicros MicroUSD `json:"shadow_micros,omitempty"`
	Billing      Billing  `json:"billing,omitempty"`
	PriceRef     string   `json:"price,omitempty"`     // "<source>:<provider>/<model>@<YYYY-MM-DD>" the amount came from
	Estimated    bool     `json:"estimated,omitempty"` // true when any part is an estimate rather than a count
}

// Add returns the sum; billing and price ref survive only when both sides agree (an empty side defers to the other).
func (s Spend) Add(other Spend) Spend {
	return Spend{
		USDMicros:    s.USDMicros + other.USDMicros,
		ShadowMicros: s.ShadowMicros + other.ShadowMicros,
		Billing:      Billing(label(s.Billing).merge(label(other.Billing), label(BillingUnknown))),
		PriceRef:     string(label(s.PriceRef).merge(label(other.PriceRef), "")),
		Estimated:    s.Estimated || other.Estimated,
	}
}

// label is a string that merges under a common-value-else-fallback rule.
type label string

// merge returns the common value of a and b, the non-empty one when the other is empty, else fallback.
func (a label) merge(b, fallback label) label {
	switch {
	case a == b || b == "":
		return a
	case a == "":
		return b
	}
	return fallback
}

// PriceRow is one effective-dated price; every rate is micro-USD per million tokens.
type PriceRow struct {
	Model             string      `json:"model"`
	Provider          string      `json:"provider"`
	EffectiveFrom     time.Time   `json:"effective_from"`
	InputPerMTok      MicroUSD    `json:"input"`
	OutputPerMTok     MicroUSD    `json:"output"`
	CacheReadPerMTok  MicroUSD    `json:"cache_read,omitempty"`
	CacheWritePerMTok MicroUSD    `json:"cache_write,omitempty"`
	ReasoningPerMTok  MicroUSD    `json:"reasoning,omitempty"` // 0 = reasoning is priced as output
	Currency          string      `json:"currency,omitempty"`  // "" or "USD"
	Tiers             []PriceTier `json:"tiers,omitempty"`     // ascending by threshold; the base rates are the fallback
}

// PriceTier holds the rates of a call whose prompt is larger than AbovePromptTokens; they replace the base rates whole.
type PriceTier struct {
	AbovePromptTokens int64    `json:"above_prompt_tokens"`
	InputPerMTok      MicroUSD `json:"input"`
	OutputPerMTok     MicroUSD `json:"output"`
	CacheReadPerMTok  MicroUSD `json:"cache_read,omitempty"`
	CacheWritePerMTok MicroUSD `json:"cache_write,omitempty"`
	ReasoningPerMTok  MicroUSD `json:"reasoning,omitempty"`
}

// TierFor returns the tier u's prompt size selects. Only a single call (Requests == 1) has a prompt size of its own:
// a summed row crosses no threshold, so it keeps the base rates.
func (p PriceRow) TierFor(u Usage) (PriceTier, bool) {
	if u.Requests != 1 {
		return PriceTier{}, false
	}
	prompt := u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
	var chosen PriceTier
	found := false
	for _, t := range p.Tiers {
		if prompt > t.AbovePromptTokens && (!found || t.AbovePromptTokens > chosen.AbovePromptTokens) {
			chosen, found = t, true
		}
	}
	return chosen, found
}

// atTier returns p with the tier's rates in place of the base rates.
func (p PriceRow) atTier(t PriceTier) PriceRow {
	p.InputPerMTok, p.OutputPerMTok, p.CacheReadPerMTok = t.InputPerMTok, t.OutputPerMTok, t.CacheReadPerMTok
	p.CacheWritePerMTok, p.ReasoningPerMTok, p.Tiers = t.CacheWritePerMTok, t.ReasoningPerMTok, nil
	return p
}

// Cost prices u exactly: products are summed in micro-micro-USD and divided once, rounded half up.
func (p PriceRow) Cost(u Usage) MicroUSD {
	if t, ok := p.TierFor(u); ok {
		p = p.atTier(t)
	}
	reasoningRate := p.ReasoningPerMTok
	if reasoningRate == 0 {
		reasoningRate = p.OutputPerMTok
	}
	reasoning := min(max(u.ReasoningTokens, 0), max(u.OutputTokens, 0))
	nonReasoningOut := u.OutputTokens - reasoning
	if p.canFastCost(u, nonReasoningOut, reasoningRate) {
		sum := u.InputTokens*int64(p.InputPerMTok) +
			nonReasoningOut*int64(p.OutputPerMTok) +
			reasoning*int64(reasoningRate) +
			u.CacheReadTokens*int64(p.CacheReadPerMTok) +
			u.CacheWriteTokens*int64(p.CacheWritePerMTok)
		if sum < 0 {
			return -MicroUSD((-sum + tokensPerMTok/2) / tokensPerMTok)
		}
		return MicroUSD((sum + tokensPerMTok/2) / tokensPerMTok)
	}
	return p.wideCost(u, nonReasoningOut, reasoning, reasoningRate)
}

func (p PriceRow) canFastCost(u Usage, nonReasoningOut int64, reasoningRate MicroUSD) bool {
	const safeTok = 1 << 32
	const safeRate = 1 << 28
	return u.InputTokens >= 0 && u.InputTokens < safeTok &&
		nonReasoningOut >= 0 && nonReasoningOut < safeTok &&
		u.ReasoningTokens >= 0 && u.ReasoningTokens < safeTok &&
		u.CacheReadTokens >= 0 && u.CacheReadTokens < safeTok &&
		u.CacheWriteTokens >= 0 && u.CacheWriteTokens < safeTok &&
		p.InputPerMTok >= 0 && p.InputPerMTok < safeRate &&
		p.OutputPerMTok >= 0 && p.OutputPerMTok < safeRate &&
		reasoningRate >= 0 && reasoningRate < safeRate &&
		p.CacheReadPerMTok >= 0 && p.CacheReadPerMTok < safeRate &&
		p.CacheWritePerMTok >= 0 && p.CacheWritePerMTok < safeRate
}

func (p PriceRow) wideCost(u Usage, nonReasoningOut, reasoning int64, reasoningRate MicroUSD) MicroUSD {
	var sum, term, rate big.Int
	add := func(tok int64, r MicroUSD) {
		if tok == 0 || r == 0 {
			return
		}
		term.SetInt64(tok)
		rate.SetInt64(int64(r))
		sum.Add(&sum, term.Mul(&term, &rate))
	}
	add(u.InputTokens, p.InputPerMTok)
	add(nonReasoningOut, p.OutputPerMTok)
	add(reasoning, reasoningRate)
	add(u.CacheReadTokens, p.CacheReadPerMTok)
	add(u.CacheWriteTokens, p.CacheWritePerMTok)
	if sum.Sign() == 0 {
		return 0
	}
	neg := sum.Sign() < 0
	sum.Abs(&sum)
	sum.Add(&sum, term.SetInt64(tokensPerMTok/2))
	sum.Quo(&sum, term.SetInt64(tokensPerMTok))
	if neg {
		sum.Neg(&sum)
		if !sum.IsInt64() {
			return MicroUSD(math.MinInt64)
		}
		return MicroUSD(sum.Int64())
	}
	if !sum.IsInt64() {
		return MicroUSD(math.MaxInt64)
	}
	return MicroUSD(sum.Int64())
}

// Spend prices u under billing b: api rows are charged, subscription and free rows carry the shadow amount only.
func (p PriceRow) Spend(u Usage, b Billing, ref string) Spend {
	cost := p.Cost(u)
	s := Spend{Billing: b, PriceRef: ref}
	if b.Charged() {
		s.USDMicros = cost
	} else {
		s.ShadowMicros = cost
	}
	return s
}
