package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/routing/jev"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// TierDecision is one classifier backend's answer for a cleaned brief; empty Tier means abstain and try next.
type TierDecision struct {
	Tier       string             `json:"tier,omitempty"`
	Source     string             `json:"source,omitempty"`
	Confidence float64            `json:"confidence,omitempty"`
	Probs      map[string]float64 `json:"probs,omitempty"`
	Reason     string             `json:"reason,omitempty"`
	Ms         int64              `json:"ms,omitempty"`
	Warning    string             `json:"warning,omitempty"`
}

// TierClassifier classifies a cleaned task brief into an abstract tier; concrete model selection stays in Go.
type TierClassifier interface {
	Name() string
	ClassifyTier(ctx context.Context, brief string) TierDecision
}

// fastClassifierTimeout bounds one direct-HTTP fast-model classification call.
var fastClassifierTimeout = 2 * time.Second

// fastClassifierTarget picks a ready fast-tier HTTP target; nil returns none (tests swap it to stub HTTP routing).
var fastClassifierTarget = defaultFastClassifierTarget

// fastClassifierOneShot runs the direct-HTTP classification call; a seam so tests avoid live network traffic.
var fastClassifierOneShot = OneShotHTTP

// DefaultTierClassifiers builds the ordered classifier chain for order (nil = DefaultClassifierOrder; [] = none).
func DefaultTierClassifiers(order []string) []TierClassifier {
	if order == nil {
		order = providers.DefaultClassifierOrder
	}
	out := make([]TierClassifier, 0, len(order))
	for _, name := range order {
		switch name {
		case providers.ClassifierJev:
			out = append(out, jevClassifier{})
		case providers.ClassifierFast:
			out = append(out, fastClassifier{})
		case providers.ClassifierLocal:
			out = append(out, localClassifier{})
		}
	}
	return out
}

func classifyTierCleaned(ctx context.Context, cleaned string, chain []TierClassifier) TierDecision {
	if cleaned == "" || len(chain) == 0 {
		return TierDecision{}
	}
	var last TierDecision
	for _, c := range chain {
		if c == nil || ctx.Err() != nil {
			break
		}
		d := c.ClassifyTier(ctx, cleaned)
		if d.Source == "" {
			d.Source = c.Name()
		}
		if models.TierAliases[d.Tier] != "" {
			return d
		}
		last = d
	}
	return last
}

// classifyTier runs the Routing.Classifier chain within tierChainBudget; memoized per process, decided tiers per day.
func classifyTier(ctx context.Context, brief string) TierDecision {
	cleaned := jev.Clip(jevBrief(WithoutReviewLoop(brief)))
	if cleaned == "" {
		return TierDecision{}
	}
	chain := DefaultTierClassifiers(classifierOrder())
	if len(chain) == 0 {
		return TierDecision{}
	}
	names := chainKey(chain)
	key := tierMemoKey(names, cleaned)
	if d, ok := memoTier(key); ok {
		return d
	}
	ctx, cancel := context.WithTimeout(ctx, tierChainBudget)
	time.AfterFunc(tierChainBudget, cancel) // not on return: the shared Jev call (jevShared) still answers the agent
	fresh := false
	day := time.Now().Unix() / int64(tierMemoTTL/time.Second) // a new day bucket expires the process cache too
	d := jevOnceCtx(ctx, "tier-chain:"+names+":"+strconv.FormatInt(day, 10), cleaned, func() TierDecision {
		fresh = true
		return classifyTierCleaned(ctx, cleaned, chain)
	})
	if fresh { // a process-cache hit is not re-remembered; the day bucket in its key ends it
		rememberTier(key, d)
	}
	return d
}

func chainKey(chain []TierClassifier) string {
	names := make([]string, 0, len(chain))
	for _, c := range chain {
		if c != nil {
			names = append(names, c.Name())
		}
	}
	return strings.Join(names, ",")
}

type jevClassifier struct{}

func (jevClassifier) Name() string { return providers.ClassifierJev }

func (jevClassifier) ClassifyTier(ctx context.Context, brief string) TierDecision {
	shadow := jevTierAnswer(ctx, brief)
	tier, src := shadow.routed()
	return TierDecision{
		Tier: tier, Source: cmp.Or(src, providers.ClassifierJev),
		Confidence: shadow.Confidence, Probs: shadow.Probs, Ms: shadow.Ms, Warning: shadow.Warning,
	}
}

type fastClassifier struct{}

func (fastClassifier) Name() string { return providers.ClassifierFast }

func (fastClassifier) ClassifyTier(ctx context.Context, brief string) TierDecision {
	target, ok := fastClassifierTarget(time.Now())
	if !ok {
		return TierDecision{Source: providers.ClassifierFast, Warning: jev.ClassOff}
	}
	callCtx, cancel := context.WithTimeout(ctx, fastClassifierTimeout)
	defer cancel()
	start := time.Now()
	req := RunOptions{SystemPrompt: jev.HelperPrompt(), Prompt: jev.Clip(brief)}
	res, err := fastClassifierOneShot(callCtx, target, req, wire.Discard)
	ms := time.Since(start).Milliseconds()
	if err != nil {
		return TierDecision{Source: providers.ClassifierFast, Ms: ms, Warning: fastErrClass(callCtx, err)}
	}
	tier, err := jev.HelperTier(res.Answer)
	if err != nil {
		return TierDecision{Source: providers.ClassifierFast, Ms: ms, Warning: jev.ClassBadResponse}
	}
	return TierDecision{Tier: tier, Source: providers.ClassifierFast, Reason: helperReason(res.Answer), Ms: ms}
}

func fastErrClass(ctx context.Context, err error) string {
	if ctx.Err() != nil {
		return jev.ClassTimeout
	}
	return jev.Class(err)
}

func helperReason(answer string) string {
	if i, j := strings.Index(answer, "{"), strings.LastIndex(answer, "}"); i >= 0 && j > i {
		answer = answer[i : j+1]
	}
	var got struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal([]byte(answer), &got) != nil {
		return ""
	}
	return strings.TrimSpace(got.Reason)
}

// defaultFastClassifierTarget picks the first ready fast-tier HTTP target from AvailableOptions (off under go test).
func defaultFastClassifierTarget(now time.Time) (providers.Target, bool) {
	if testing.Testing() {
		return providers.Target{}, false
	}
	reg := loadRegistryWarn()
	if reg == nil {
		return providers.Target{}, false
	}
	return pickFastTarget(reg, AvailableOptions(reg, now))
}

// pickFastTarget finds the first ready, unheld fast-tier HTTP target, preferring primary-band rows over API keys.
func pickFastTarget(reg *providers.Registry, rows []Option) (providers.Target, bool) {
	seen := map[string]bool{}
	var spillover providers.Target
	for _, row := range rows {
		if !row.Ready || seen[row.Profile] {
			continue
		}
		seen[row.Profile] = true
		p := reg.Providers[row.Profile]
		if p == nil || p.Options.LastResort {
			continue
		}
		model := fastRowModel(p, row)
		if model == "" || !CanOneShotHTTP(p, model, RunOptions{}) {
			continue
		}
		target := providers.Target{Provider: p, Model: model}
		if isPrimaryBand(row.Provider, row.Billing) {
			return target, true
		}
		if spillover.Provider == nil {
			spillover = target
		}
	}
	return spillover, spillover.Provider != nil
}

func fastRowModel(p *providers.Provider, row Option) string {
	model := p.Models[models.Haiku]
	if model == "" || !optionServesModel(row, model) {
		return ""
	}
	return model
}

type localClassifier struct{}

func (localClassifier) Name() string { return providers.ClassifierLocal }

func (localClassifier) ClassifyTier(ctx context.Context, brief string) TierDecision {
	reg := loadRegistryWarn()
	row := providers.LastResort(reg)
	if row == nil {
		return TierDecision{Source: providers.ClassifierLocal, Warning: jev.ClassOff}
	}
	base, ok := row.Route(providers.ProtocolOpenAI)
	model := cmp.Or(row.Models[models.Haiku], row.Models[models.Sonnet])
	if !ok || model == "" {
		return TierDecision{Source: providers.ClassifierLocal, Warning: jev.ClassOff}
	}
	start := time.Now()
	tier, err := jev.Helper(ctx, base, model, brief)
	ms := time.Since(start).Milliseconds()
	if err != nil {
		return TierDecision{Source: providers.ClassifierLocal, Ms: ms, Warning: jev.Class(err)}
	}
	return TierDecision{Tier: tier, Source: providers.ClassifierLocal, Ms: ms}
}
