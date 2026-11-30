package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/jev"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// JevShadow is Open-Jev's answer for a dispatch's brief beside the keyword pick; Final is the tier TaskTier acts on.
type JevShadow struct {
	Pick       string  `json:"pick,omitempty"`
	Confidence float64 `json:"confidence,omitempty"`
	Ms         int64   `json:"ms,omitempty"`
	Agent      string  `json:"agent,omitempty"` // Open-Jev's agent type pick
	AgentConf  float64 `json:"agent_conf,omitempty"`
	Helper     string  `json:"helper,omitempty"`    // helper's tier: local Qwen when Open-Jev is unsure, Haiku while Jev trains
	HelperBy   string  `json:"helper_by,omitempty"` // backend that gave Helper: haiku | local
	Final      string  `json:"final,omitempty"`     // Open-Jev if confident, else fast when Qwen says fast, else keyword
	Keyword    string  `json:"keyword,omitempty"`   // TaskTier's pick for the same brief: fast | standard | deep
	Warning    string  `json:"warning,omitempty"`   // down | timeout | bad-response | off | training: keywords decided
}

type jevCall struct {
	keyword string
	done    chan JevShadow
	cancel  context.CancelFunc
}

var jevPending sync.Map // record id -> *jevCall, taken by Record.Finish

// startJev records Open-Jev's answers for prompt in the background, sharing the calls TaskTier and JevAgent make.
func startJev(ctx context.Context, id, prompt string) {
	if id == "" || jevBrief(prompt) == "" {
		return
	}
	call := &jevCall{keyword: tierName(prompt), done: make(chan JevShadow, 1)}
	ctx, call.cancel = context.WithCancel(ctx) // the shadow dies with the dispatch, and takeJev/stopJev stop it sooner
	jevPending.Store(id, call)
	go func() {
		j, a := jevClassify(ctx, prompt)
		j.Agent, j.AgentConf, j.Final = a.Pick, a.Confidence, j.final()
		call.done <- j
	}()
}

// takeJev is the shadow result for id (timeout if the run ended first); nil when none was started.
func takeJev(id string) *JevShadow {
	v, ok := jevPending.LoadAndDelete(id)
	if !ok {
		return nil
	}
	call := v.(*jevCall)
	call.cancel() // the record is written: an unanswered shadow stops its call
	select {
	case j := <-call.done:
		return &j
	default:
		return &JevShadow{Keyword: call.keyword, Final: call.keyword, Warning: jev.ClassTimeout}
	}
}

// stopJev drops id's pending shadow and cancels its call; the parent of a respawned job never takes it.
func stopJev(id string) {
	if v, ok := jevPending.LoadAndDelete(id); ok {
		v.(*jevCall).cancel()
	}
}

// tierName is the keyword classifier's pick for brief as a tier name ("" for none).
func tierName(brief string) string {
	alias, _ := KeywordTier(brief)
	if alias == models.Fable {
		alias = models.Opus // Jev stays 3-tier: a frontier brief is labelled deep
	}
	return models.AliasTier(alias)
}

var jevMemo sync.Map // sha256(kind, brief) -> func() T: concurrent askers share one call

// jevOnce asks once per (kind, brief) in this process; the first asker's context bounds the shared call.
func jevOnce[T any](kind, brief string, ask func() T) T {
	key := sha256.Sum256([]byte(kind + "\x00" + brief))
	f, _ := jevMemo.LoadOrStore(key, sync.OnceValue(ask))
	return f.(func() T)()
}

type jevClassification struct {
	ctx         context.Context
	text        string
	tierErr     error
	tierReady   chan struct{} // closed once Open-Jev has answered the tier question (shadow is set)
	helperReady chan struct{} // closed once any helper opinion is in (helper is set)
	agentReady  chan struct{} // closed once the agent answer is in (agent is set)
	helperOnce  sync.Once     // the helper is asked only by a caller that routes on the tier
	agentOnce   sync.Once     // the agent question is asked only when someone wants it
	shadow      JevShadow
	helper      string
	helperBy    string
	agent       jev.Result
}

// jevShared starts or joins the one request for brief; the first asker's context bounds it.
func jevShared(ctx context.Context, brief string) *jevClassification {
	return jevOnce("classify", brief, func() *jevClassification {
		c := newJevClassification(ctx)
		go c.run(brief)
		return c
	})
}

// Least time each helper takes on a real brief (1.7 s, 2.4 s measured); haikuLimit bounds a stuck hosted call.
const (
	helperNeeds = 1500 * time.Millisecond
	haikuNeeds  = 2500 * time.Millisecond
	haikuLimit  = 8 * time.Second
	localLimit  = 4 * time.Second // hard cap on the local helper call
)

// classifierOrder is the configured routing.classifier; nil (unset) keeps the built-in order.
func classifierOrder() []string {
	if reg := loadRegistryWarn(); reg != nil {
		return reg.Routing.Classifier
	}
	return nil
}

func newJevClassification(ctx context.Context) *jevClassification {
	return &jevClassification{ctx: ctx, tierReady: make(chan struct{}), helperReady: make(chan struct{}),
		agentReady: make(chan struct{})}
}

// run asks the tier alone: with the agent in the same request no answer came back inside a second.
func (c *jevClassification) run(brief string) {
	defer close(c.tierReady)
	c.text = jevBrief(brief)
	order := classifierOrder()
	if order != nil && !slices.Contains(order, providers.ClassifierJev) { // not a listed backend: no call
		c.shadow, c.tierErr = JevShadow{Keyword: tierName(brief), Warning: jev.ClassOff}, jev.ErrOff
		return
	}
	if jev.Training() { // the GPU is the trainer's: no Jev or helper call, so the keyword rules decide
		c.shadow, c.tierErr = JevShadow{Keyword: tierName(brief), Warning: jev.ClassTraining}, jev.ErrTraining
		return
	}
	res, err := jev.Tier(c.ctx, c.text)
	c.shadow = JevShadow{Pick: res.Pick, Confidence: res.Confidence, Ms: res.Ms, Keyword: tierName(brief), Warning: jev.Class(err)}
	c.tierErr = err
}

// wantHelper asks the helper once after an unsure tier; a shadow-only caller (a typed-model ask) never pays for it.
func (c *jevClassification) wantHelper() {
	c.helperOnce.Do(func() {
		go func() {
			defer close(c.helperReady)
			<-c.tierReady
			if order := classifierOrder(); order != nil {
				c.helper, c.helperBy = c.askListed(order)
				return
			}
			switch {
			case errors.Is(c.tierErr, jev.ErrTraining): // Jev was not asked, so a hosted model decides
				c.helper, c.helperBy = askHaiku(c.ctx, c.text), providers.ClassifierHaiku
			case c.tierErr == nil && c.shadow.Confidence < jev.TierConfident:
				c.helper, c.helperBy = askHelper(c.ctx, c.text), providers.ClassifierLocal
			}
		}()
	})
}

// askListed walks the configured helpers in order until one names a tier; a confident Jev needs none.
func (c *jevClassification) askListed(order []string) (tier, by string) {
	if c.tierErr == nil && c.shadow.Confidence >= jev.TierConfident {
		return "", ""
	}
	for _, n := range order {
		switch n {
		case providers.ClassifierHaiku:
			tier = askHaiku(c.ctx, c.text)
		case providers.ClassifierLocal:
			tier = askHelper(c.ctx, c.text)
		}
		if tier != "" {
			return tier, n
		}
	}
	return "", ""
}

// askHaiku is the session's Haiku tier for brief over one bounded direct call, when this caller's budget fits it.
func askHaiku(ctx context.Context, text string) string {
	if d, ok := ctx.Deadline(); ok && time.Until(d) < haikuNeeds {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, haikuLimit)
	defer cancel()
	req := RunOptions{Agent: agentid.Claude, Model: models.Haiku, SystemPrompt: jev.HelperPrompt(), HTTPDirect: true}
	ctx, req.Values = RunValues(ctx, req.Values)
	t, ok := haikuTarget(ctx, req)
	if !ok {
		return ""
	}
	req.Prompt = jev.Clip(text)
	res, err := OneShotHTTP(ctx, t, req, wire.Discard)
	if err != nil {
		return ""
	}
	tier, _ := jev.HelperTier(res.Answer)
	return tier
}

// haikuTarget is a hosted Haiku that takes direct calls, Databricks first; no brief, which would re-enter here.
func haikuTarget(ctx context.Context, req RunOptions) (providers.Target, bool) {
	if t, own, err := SchemaFor(agentid.Claude).TargetCtx(ctx, req); err == nil && !own && CanOneShotHTTP(t.Provider, t.Model, req) {
		return t, true
	}
	reg := loadRegistryWarn()
	if reg == nil {
		return providers.Target{}, false
	}
	names := reg.Names()
	slices.SortStableFunc(names, func(a, b string) int { // Databricks rows first (R7), registry order otherwise
		return cmp.Compare(databricksRank(reg.Providers[a]), databricksRank(reg.Providers[b]))
	})
	for _, n := range names {
		if p := reg.Providers[n]; p != nil && !p.Options.LastResort && CanOneShotHTTP(p, p.Models[models.Haiku], req) {
			return providers.Target{Provider: p, Model: p.Models[models.Haiku]}, true
		}
	}
	return providers.Target{}, false
}

func databricksRank(p *providers.Provider) int {
	if p != nil && p.Preset == providers.PresetDatabricks {
		return 0
	}
	return 1
}

// askHelper is the local model's tier for an unsure brief, when this caller's budget fits it.
func askHelper(ctx context.Context, text string) string {
	if d, ok := ctx.Deadline(); ok && time.Until(d) < helperNeeds {
		return "" // the local model cannot answer inside this caller's budget, so the keywords decide now
	}
	ctx, cancel := context.WithTimeout(ctx, localLimit)
	defer cancel()
	if row := providers.LastResort(loadRegistryWarn()); row != nil {
		tier, _ := jev.Helper(ctx, row.BaseURL, row.Models["haiku"], text)
		return tier
	}
	return ""
}

// wantAgent asks the agent question once, after the tier's: a dispatch hook that only needs the tier never pays for it.
func (c *jevClassification) wantAgent() {
	c.agentOnce.Do(func() {
		go func() {
			defer close(c.agentReady)
			<-c.tierReady
			if c.tierErr != nil {
				return
			}
			if a, err := jev.Agent(c.ctx, c.text); err == nil {
				c.agent = a
			}
		}()
	})
}

// withHelper is the shadow plus the helper's opinion when one was asked and is in; it never waits.
func (c *jevClassification) withHelper() JevShadow {
	s := c.shadow
	select {
	case <-c.helperReady:
		s.Helper, s.HelperBy = c.helper, c.helperBy
	default:
	}
	return s
}

// wait reports whether ch closed before ctx or the shared call's own context ended.
func (c *jevClassification) wait(ctx context.Context, ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
	}
	select {
	case <-ch:
		return true
	case <-ctx.Done():
	case <-c.ctx.Done():
	}
	return false
}

// jevClassify shares one classification per brief and waits for both answers; each waiter can leave on its deadline.
func jevClassify(ctx context.Context, brief string) (JevShadow, jev.Result) {
	brief = WithoutReviewLoop(brief)
	c := jevShared(ctx, brief)
	c.wantAgent()
	if c.wait(ctx, c.tierReady) && c.wait(ctx, c.agentReady) {
		return c.withHelper(), c.agent
	}
	return JevShadow{Keyword: tierName(brief), Warning: jev.ClassTimeout}, jev.Result{}
}

// jevTierAnswer is the shared tier answer and any low-confidence helper opinion, without waiting for the agent.
func jevTierAnswer(ctx context.Context, brief string) JevShadow {
	brief = WithoutReviewLoop(brief)
	c := jevShared(ctx, brief)
	c.wantHelper()
	if c.wait(ctx, c.tierReady) && c.wait(ctx, c.helperReady) {
		return c.withHelper()
	}
	return JevShadow{Keyword: tierName(brief), Warning: jev.ClassTimeout}
}

// jevAgentAnswer is the shared agent answer, which follows the tier's.
func jevAgentAnswer(ctx context.Context, brief string) jev.Result {
	brief = WithoutReviewLoop(brief)
	c := jevShared(ctx, brief)
	c.wantAgent()
	if c.wait(ctx, c.agentReady) {
		return c.agent
	}
	return jev.Result{}
}

// JevAgent asks Open-Jev for brief's agent vendor when confident; "" falls back to the default agent.
func JevAgent(brief string) string {
	return JevAgentCtx(context.Background(), brief)
}

// JevAgentCtx bounds the shared classifier by the caller's deadline.
func JevAgentCtx(ctx context.Context, brief string) string {
	if jevBrief(brief) == "" {
		return ""
	}
	if res := jevAgentAnswer(ctx, brief); res.Confidence >= jev.Confident && agentid.Known(res.Pick) {
		return MaskAgent(res.Pick)
	}
	return ""
}

// MaskAgent is pick when it has a ready available-options row, else the next ready agent; pick when unjudgeable.
func MaskAgent(pick string) string {
	reg, err := providers.Load() // quiet: a hook caller must not print to stderr
	if err != nil || reg == nil {
		return pick
	}
	return maskAgent(AvailableOptions(reg, time.Now()), pick)
}

func maskAgent(rows []Option, pick string) string {
	order := append([]string{agentid.Claude}, DefaultAgents...)
	if len(rows) == 0 || !slices.Contains(order, pick) { // no rows to judge by; pi and local have no options rows
		return pick
	}
	ready := func(a string) bool {
		return slices.ContainsFunc(rows, func(o Option) bool { return o.Agent == a && o.Ready })
	}
	if ready(pick) {
		return pick
	}
	for _, a := range order {
		if ready(a) {
			return a
		}
	}
	return ""
}

// jevTier is the shared tier pick; "" falls back to keywords.
func jevTier(brief string) (alias, signal string) {
	return jevTierCtx(context.Background(), brief)
}

func jevTierCtx(ctx context.Context, brief string) (alias, signal string) {
	if jevBrief(brief) == "" {
		return "", ""
	}
	tier, source := jevTierAnswer(ctx, brief).routed()
	if a := models.TierAliases[tier]; a != "" {
		return a, source + ":" + tier
	}
	return "", ""
}

// TaskTierCtx preserves explicit tier and keyword precedence while bounding the shared Jev call.
func TaskTierCtx(ctx context.Context, brief string) (alias, signal string) {
	brief = WithoutReviewLoop(brief)
	if tierLineRe().MatchString(brief) {
		return KeywordTier(brief)
	}
	if alias, signal := jevTierCtx(ctx, brief); alias != "" {
		return alias, signal
	}
	return KeywordTier(brief)
}

// JevPair is Open-Jev's shadow answer to "does B need A's result first?"; it changes no dispatch order.
type JevPair struct {
	A          int     `json:"a"`
	B          int     `json:"b"`
	Needs      string  `json:"needs,omitempty"` // yes | no
	Confidence float64 `json:"confidence,omitempty"`
	Ms         int64   `json:"ms,omitempty"`
	Warning    string  `json:"warning,omitempty"`
}

// jevPairSlots bounds concurrent pair calls: Jev and the local model share one GPU.
const jevPairSlots = 4

// JevPairs asks about every ordered pair (i<j) of tasks and returns the ones that dialed, in that order.
func JevPairs(ctx context.Context, tasks []string) []JevPair {
	var idx [][2]int
	for i := range tasks {
		for j := i + 1; j < len(tasks); j++ {
			idx = append(idx, [2]int{i, j})
		}
	}
	type asked struct {
		pair JevPair
		ran  bool
	}
	// A down or off dial returns its error so Map cancels the rest: one failed dial, not N.
	out, _ := parallel.Map(ctx, idx, jevPairSlots, func(ctx context.Context, p [2]int) (asked, error) {
		if ctx.Err() != nil {
			return asked{}, nil // cancelled before dialing: not on the record, as in the serial early return
		}
		res, err := jev.Needs(ctx, tasks[p[0]], tasks[p[1]])
		pair := JevPair{A: p[0], B: p[1], Needs: res.Pick, Confidence: res.Confidence, Ms: res.Ms, Warning: jev.Class(err)}
		if pair.Warning != jev.ClassDown && pair.Warning != jev.ClassOff {
			err = nil
		}
		return asked{pair: pair, ran: true}, err
	})
	var answered []JevPair
	for _, a := range out {
		if a.ran {
			answered = append(answered, a.pair)
		}
	}
	return answered
}

var (
	jevRecallRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?s)<memory-recall>.*?</memory-recall>`) })
	jevTailRe   = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`\n\s*(?:## Leaf rules|Review loop|Before reporting)`)
	})
	jevMetaRe = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?m)^[ \t]*(?:Tier|Workdir|Owned|Verify|Report|HARD CAP):.*$`)
	})
	jevBlankRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\n{3,}`) })
)

// jevBrief mirrors clean_brief in the router's finetune_jev.py so Open-Jev sees what it trained on; code spans stay.
func jevBrief(prompt string) string {
	text := jevRecallRe().ReplaceAllString(prompt, "")
	if loc := jevTailRe().FindStringIndex(text); loc != nil {
		text = text[:loc[0]]
	}
	text = jevMetaRe().ReplaceAllString(text, "")
	return strings.TrimSpace(jevBlankRe().ReplaceAllString(text, "\n\n"))
}

// routed is the tier a confident Open-Jev or a helper decides, and which did; a helper never turns deep to fast.
func (j JevShadow) routed() (tier, source string) {
	switch {
	case j.Warning == "" && j.Confidence >= jev.TierConfident:
		return j.Pick, "jev"
	case j.Helper == "" || j.Helper == "fast" && j.Keyword == "deep":
		return "", ""
	case j.HelperBy == providers.ClassifierHaiku:
		return j.Helper, "haiku"
	}
	return j.Helper, "jev-qwen"
}

// final is the tier TaskTier acts on: routed's, else the keywords'.
func (j JevShadow) final() string {
	tier, _ := j.routed()
	return cmp.Or(tier, j.Keyword)
}
