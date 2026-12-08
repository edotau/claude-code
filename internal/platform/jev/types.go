package jev

import (
	"math"
	"time"
)

const (
	// DefaultEndpoint is the local Open-Jev System One decision endpoint.
	DefaultEndpoint = "http://127.0.0.1:11401/v1/systemone"
	// DefaultTimeout bounds per-request inference latency so callers fail open quickly.
	DefaultTimeout = 1500 * time.Millisecond
)

// Band represents a three-way decision band for a noul predicate probability.
type Band string

const (
	BandNo        Band = "no"
	BandUncertain Band = "uncertain"
	BandYes       Band = "yes"
)

// Request is a prefix-cached batch of independent questions over a shared state.
type Request struct {
	State     any                 `json:"state"`
	Questions map[string]Question `json:"questions"`
	Model     string              `json:"model,omitempty"`
}

// Question defines a single typed System One judgment within a Request.
type Question struct {
	Type         string `json:"type"`
	Instructions any    `json:"instructions"`
	Criteria     any    `json:"criteria,omitempty"`
}

// NoulCriteria holds contrastive branch descriptions for a boolean noul predicate.
type NoulCriteria struct {
	True  any `json:"true,omitempty"`
	False any `json:"false,omitempty"`
}

// Choice constructs a closed-set choice question with map or OrderedMap criteria.
func Choice(instructions any, criteria any) Question {
	if om, ok := criteria.(*OrderedMap); ok && om == nil {
		criteria = nil
	}
	return Question{
		Type:         "choice",
		Instructions: instructions,
		Criteria:     criteria,
	}
}

// Score constructs an ordered rubric score question.
func Score(instructions any, criteria []any) Question {
	return Question{
		Type:         "score",
		Instructions: instructions,
		Criteria:     criteria,
	}
}

// Noul constructs a yes/no predicate question with optional contrastive criteria.
func Noul(instructions any, criteria *NoulCriteria) Question {
	var crit any
	if criteria != nil {
		crit = criteria
	}
	return Question{
		Type:         "noul",
		Instructions: instructions,
		Criteria:     crit,
	}
}

// Usage reports token accounting for a System One batch call.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// Response is the decoded payload from POST /v1/systemone.
type Response struct {
	Model    string            `json:"model"`
	Answers  map[string]Answer `json:"answers"`
	Usage    Usage             `json:"usage"`
	Metadata map[string]any    `json:"metadata,omitempty"`
}

// Answer holds the calibrated probabilities and selected outcome for one question.
type Answer struct {
	Type          string             `json:"type"`
	Choice        string             `json:"choice,omitempty"`
	Score         float64            `json:"score,omitempty"`
	Noul          float64            `json:"noul,omitempty"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
	Confidence    float64            `json:"confidence,omitempty"`
	PFrontier     float64            `json:"p_frontier,omitempty"`
	FrontierPick  bool               `json:"frontier_pick,omitempty"`
}

// HealthInfo describes the response from GET /health.
type HealthInfo struct {
	Status string `json:"status"`
	Model  string `json:"model"`
	Method string `json:"method"`
}

// TopProb returns the probability of Choice if present, else the maximum probability in Probabilities.
func (a Answer) TopProb() float64 {
	if len(a.Probabilities) == 0 {
		return 0
	}
	if p, ok := a.Probabilities[a.Choice]; ok {
		return p
	}
	first := true
	var best float64
	for _, p := range a.Probabilities {
		if first || p > best {
			best = p
			first = false
		}
	}
	return best
}

// Margin returns p_max / p_second across Probabilities, or +Inf when uncontested.
func (a Answer) Margin() float64 {
	n := len(a.Probabilities)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return math.Inf(1)
	}
	var first, second float64
	for _, p := range a.Probabilities {
		if p >= first {
			second = first
			first = p
		} else if p > second {
			second = p
		}
	}
	if second <= 0 {
		if first > 0 {
			return math.Inf(1)
		}
		return 0
	}
	return first / second
}

// NoulBand classifies a.Noul into BandNo, BandUncertain, or BandYes (defaulting thresholds to 0.3 and 0.7).
func (a Answer) NoulBand(low, high float64) Band {
	if low <= 0 && high <= 0 {
		low, high = 0.3, 0.7
	}
	if a.Noul >= high {
		return BandYes
	}
	if a.Noul <= low {
		return BandNo
	}
	return BandUncertain
}

// BeamScore returns the geometric mean exp(mean(log(p))), or 0 if empty or any value is <= 0 or non-finite.
func BeamScore(probs []float64) float64 {
	if len(probs) == 0 {
		return 0
	}
	sumLog := 0.0
	for _, p := range probs {
		if math.IsNaN(p) || math.IsInf(p, 0) || p <= 0 {
			return 0
		}
		sumLog += math.Log(p)
	}
	return math.Exp(sumLog / float64(len(probs)))
}

// VerifyRisk returns answerable when declines >= 0.5, else 1 - supported, clamped to [0, 1].
func VerifyRisk(answerable, declines, supported float64) float64 {
	risk := 1 - supported
	if declines >= 0.5 {
		risk = answerable
	}
	if math.IsNaN(risk) {
		return 0
	}
	if risk < 0 {
		return 0
	}
	if risk > 1 {
		return 1
	}
	return risk
}
