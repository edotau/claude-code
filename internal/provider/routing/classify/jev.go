package classify

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/jev"
)

const (
	// JevTimeout bounds per-call System One routing classification so callers fail open quickly.
	JevTimeout = 1000 * time.Millisecond
	// DefaultJevEndpoint is the loopback Open-Jev System One decision endpoint.
	DefaultJevEndpoint = jev.DefaultEndpoint
)

var routingFeatureNames = []string{
	"multi_package_arch",
	"subtle_bug_or_concurrency",
	"ambiguous_design",
	"high_blast_radius",
	"mechanical_edit",
}

var loadRoutingContract = sync.OnceValues(func() (jev.Contract, error) {
	reg, err := jev.LoadRegistry(assets.DecisionDefaults())
	if err != nil {
		return jev.Contract{}, err
	}
	c, ok := reg.Contracts["routing"]
	if !ok {
		return jev.Contract{}, errors.New("jev: missing routing contract")
	}
	return c, nil
})

// JevVerdict holds the calibrated System One routing outcome and diagnostic probabilities.
type JevVerdict struct {
	Tier       route.Tier
	Confidence float64
	TopProb    float64
	Margin     float64
	Features   map[string]float64
	Accepted   bool // true if direct choice or composite features crossed threshold; false = low confidence
}

// JevClient is explicitly wired and loopback-only; no ambient environment variable enables it.
type JevClient struct {
	client   *jev.Client
	contract jev.Contract
}

// NewJevClient accepts a loopback endpoint or DefaultJevEndpoint when empty; it makes no HTTP request.
func NewJevClient(endpoint string) (*JevClient, error) {
	return NewJevClientWithTimeout(endpoint, JevTimeout)
}

// NewJevClientWithTimeout constructs a loopback System One routing client bounded by timeout.
func NewJevClientWithTimeout(endpoint string, timeout time.Duration) (*JevClient, error) {
	if endpoint == "" {
		endpoint = DefaultJevEndpoint
	}
	if timeout <= 0 {
		timeout = JevTimeout
	}
	client, err := jev.NewClient(endpoint, timeout)
	if err != nil {
		return nil, err
	}
	contract, err := loadRoutingContract()
	if err != nil {
		return nil, err
	}
	return &JevClient{client: client, contract: contract}, nil
}

// Classify returns the accepted tier or an error when Jev is unavailable or below threshold.
func (j *JevClient) Classify(ctx context.Context, task string) (route.Tier, error) {
	v, err := j.ClassifyDetailed(ctx, task)
	if err != nil {
		return "", err
	}
	if !v.Accepted {
		return "", errors.New("jev verdict below confidence threshold")
	}
	return v.Tier, nil
}

// ClassifyDetailed sends one batched /v1/systemone request and applies choice and composite feature gates.
func (j *JevClient) ClassifyDetailed(ctx context.Context, task string) (JevVerdict, error) {
	if j == nil || j.client == nil {
		return JevVerdict{}, errors.New("jev is disabled")
	}
	req := jev.Request{
		State: map[string]any{
			"task":   task,
			"prompt": task,
		},
		Questions: j.contract.Questions,
	}
	resp, err := j.client.Ask(ctx, req)
	if err != nil {
		return JevVerdict{}, err
	}
	return evaluateRoutingContract(j.contract, resp)
}

func evaluateRoutingContract(contract jev.Contract, resp jev.Response) (JevVerdict, error) {
	ans, ok := resp.Answers["tier"]
	if !ok {
		return JevVerdict{}, errors.New("jev response missing tier answer")
	}
	tier := route.Tier(ans.Choice)
	if !tier.Valid() {
		return JevVerdict{}, fmt.Errorf("jev returned invalid tier %q", ans.Choice)
	}
	features := extractRoutingFeatures(resp.Answers)
	topProb := ans.TopProb()
	margin := ans.Margin()
	verdict := JevVerdict{
		Tier:       tier,
		Confidence: ans.Confidence,
		TopProb:    topProb,
		Margin:     margin,
		Features:   features,
	}
	if topProb >= contract.Threshold("choice_min_prob", 0.8) &&
		margin >= contract.Threshold("margin_min", 1.5) {
		verdict.Accepted = true
		return verdict, nil
	}
	applyCompositeFeatureGate(&verdict, contract)
	return verdict, nil
}

func applyCompositeFeatureGate(verdict *JevVerdict, contract jev.Contract) {
	deepScore, fastScore := compositeRoutingScores(verdict.Features)
	if deepScore >= contract.Threshold("deep_score_min", 0.65) {
		// Preserve frontier when already top-ranked with >= 0.5 probability; otherwise escalate to deep.
		if verdict.Tier != route.TierFrontier || verdict.TopProb < 0.5 {
			verdict.Tier = route.TierDeep
		}
		verdict.Accepted = true
		return
	}
	if fastScore >= contract.Threshold("fast_score_min", 0.7) &&
		deepScore < contract.Threshold("noul_no", 0.3) {
		verdict.Tier = route.TierFast
		verdict.Accepted = true
	}
}

func extractRoutingFeatures(answers map[string]jev.Answer) map[string]float64 {
	features := make(map[string]float64, len(routingFeatureNames))
	for _, name := range routingFeatureNames {
		if ans, ok := answers[name]; ok {
			features[name] = ans.Noul
		}
	}
	return features
}

// compositeRoutingScores combines independent noul probabilities into deep-escalation and fast-path scores.
func compositeRoutingScores(features map[string]float64) (deepScore, fastScore float64) {
	weightedDeep := 0.45*features["multi_package_arch"] +
		0.30*features["high_blast_radius"] +
		0.25*features["ambiguous_design"]
	deepScore = math.Max(features["subtle_bug_or_concurrency"], weightedDeep)
	fastScore = features["mechanical_edit"] * (1 - deepScore)
	return deepScore, fastScore
}
