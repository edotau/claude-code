package agent

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/routing/jev"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
)

type stubTierClassifier struct {
	name string
	fn   func(ctx context.Context, brief string) TierDecision
}

func (s stubTierClassifier) Name() string { return s.name }
func (s stubTierClassifier) ClassifyTier(ctx context.Context, brief string) TierDecision {
	return s.fn(ctx, brief)
}

func TestDefaultTierClassifiersOrder(t *testing.T) {
	names := func(order []string) []string {
		var got []string
		for _, c := range DefaultTierClassifiers(order) {
			got = append(got, c.Name())
		}
		return got
	}
	if got := names(nil); !slices.Equal(got, []string{providers.ClassifierJev, providers.ClassifierFast}) {
		t.Fatalf("nil order = %v, want [jev fast]", got)
	}
	if got := names([]string{}); len(got) != 0 {
		t.Fatalf("empty order = %v, want none", got)
	}
	if got := names([]string{providers.ClassifierFast, providers.ClassifierLocal, providers.ClassifierJev}); !slices.Equal(got, []string{"fast", "local", "jev"}) {
		t.Fatalf("custom order = %v, want [fast local jev]", got)
	}
}

func TestClassifyTierChainFailoverAndTaskTierFastFallback(t *testing.T) {
	jevMemo.Clear()
	t.Cleanup(jevMemo.Clear)
	var calls []string
	chain := []TierClassifier{
		stubTierClassifier{"jev", func(context.Context, string) TierDecision {
			calls = append(calls, "jev")
			return TierDecision{Warning: jev.ClassDown}
		}},
		stubTierClassifier{"fast", func(context.Context, string) TierDecision {
			calls = append(calls, "fast")
			return TierDecision{Tier: "deep", Reason: "race condition investigation"}
		}},
	}
	got := ClassifyTierChain(context.Background(), "investigate race condition", chain)
	if got.Tier != "deep" || got.Source != "fast" || !slices.Equal(calls, []string{"jev", "fast"}) {
		t.Fatalf("chain = %+v calls=%v, want deep from fast after jev miss", got, calls)
	}
	t.Setenv("HARNESS_JEV_URL", "off")
	oldTarget, oldOneShot := fastClassifierTarget, fastClassifierOneShot
	t.Cleanup(func() { fastClassifierTarget, fastClassifierOneShot = oldTarget, oldOneShot })
	fastClassifierTarget = func(time.Time) (providers.Target, bool) {
		return providers.Target{Provider: &providers.Provider{Name: "p1"}, Model: "fast-model"}, true
	}
	fastClassifierOneShot = func(context.Context, providers.Target, RunOptions, wire.Sink) (wire.Result, error) {
		return wire.Result{Answer: `{"reason":"multi-file root cause","tier":"deep"}`}, nil
	}
	if alias, sig := TaskTierCtx(context.Background(), "track down intermittent race"); alias != models.Opus || sig != "fast:deep" {
		t.Fatalf("TaskTierCtx fast failover = (%q, %q), want (opus, fast:deep)", alias, sig)
	}
	jevMemo.Clear()
	fastClassifierOneShot = func(context.Context, providers.Target, RunOptions, wire.Sink) (wire.Result, error) {
		return wire.Result{}, errors.New("upstream 503")
	}
	if alias, _ := TaskTierCtx(context.Background(), "fix typo in README.md"); alias != models.Haiku {
		t.Fatalf("TaskTierCtx keyword last resort = %q, want haiku", alias)
	}
}

func TestPickFastTargetSkipsUnreadyHeldAndLastResort(t *testing.T) {
	reg := &providers.Registry{Providers: map[string]*providers.Provider{
		"local-row": {Name: "local-row", Protocol: providers.ProtocolOpenAI, BaseURL: "http://127.0.0.1:10100/v1",
			Options: providers.Options{LastResort: true}, Models: map[string]string{models.Haiku: "local-fast"}},
		"held-row": {Name: "held-row", Provider: "anthropic", Protocol: providers.ProtocolAnthropic, BaseURL: "https://api.example.invalid",
			Models: map[string]string{models.Haiku: "claude-haiku-4-5"}},
		"api-row": {Name: "api-row", Provider: "anthropic", Protocol: providers.ProtocolAnthropic, BaseURL: "https://api.example.invalid",
			Models: map[string]string{models.Haiku: "claude-haiku-4-5"}},
		"dbx-row": {Name: "dbx-row", Provider: "databricks", Protocol: providers.ProtocolAnthropic, BaseURL: "https://dbx.example.invalid",
			Models: map[string]string{models.Haiku: "databricks-claude-haiku-4-5"}},
	}}
	rows := []Option{
		{Profile: "local-row", Ready: true},
		{Provider: "anthropic", Profile: "held-row", Billing: router.BillSubscription, Ready: true, Held: []string{"haiku"}},
		{Provider: "anthropic", Profile: "api-row", Billing: router.BillCredits, Ready: true},
		{Provider: "databricks", Profile: "dbx-row", Billing: router.BillCredits, Ready: true},
	}
	got, ok := pickFastTarget(reg, rows)
	if !ok || got.Provider.Name != "dbx-row" || got.Model != "databricks-claude-haiku-4-5" {
		t.Fatalf("pickFastTarget = (%+v, %v), want primary-band dbx-row skipping family-held held-row", got, ok)
	}
	rows[3].Ready = false
	got, ok = pickFastTarget(reg, rows)
	if !ok || got.Provider.Name != "api-row" {
		t.Fatalf("pickFastTarget spillover = (%+v, %v), want api-row", got, ok)
	}
}

func TestClassifyTierCancelledContextDoesNotPoisonMemo(t *testing.T) {
	jevMemo.Clear()
	t.Cleanup(jevMemo.Clear)
	t.Setenv("HARNESS_JEV_URL", "off")
	oldTarget, oldOneShot := fastClassifierTarget, fastClassifierOneShot
	t.Cleanup(func() { fastClassifierTarget, fastClassifierOneShot = oldTarget, oldOneShot })
	fastClassifierTarget = func(time.Time) (providers.Target, bool) {
		return providers.Target{Provider: &providers.Provider{Name: "p1"}, Model: "fast-model"}, true
	}
	fastClassifierOneShot = func(context.Context, providers.Target, RunOptions, wire.Sink) (wire.Result, error) {
		return wire.Result{Answer: `{"tier":"deep"}`}, nil
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if got := classifyTier(cancelled, "diagnose deadlock"); got.Tier != "" {
		t.Fatalf("cancelled classifyTier = %+v, want empty", got)
	}
	if got := classifyTier(context.Background(), "diagnose deadlock"); got.Tier != "deep" {
		t.Fatalf("subsequent live classifyTier = %+v, want deep (not poisoned)", got)
	}
}
