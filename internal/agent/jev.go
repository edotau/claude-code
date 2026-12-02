package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/jev"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// JevShadow is Open-Jev's answer for a dispatch's brief beside the keyword pick; Final is the tier TaskTier acts on.
type JevShadow struct {
	Pick       string             `json:"pick,omitempty"`
	Confidence float64            `json:"confidence,omitempty"`
	Ms         int64              `json:"ms,omitempty"`
	Probs      map[string]float64 `json:"probs,omitempty"` // tier probabilities the risk rule weighs
	Agent      string             `json:"agent,omitempty"` // Open-Jev's agent type pick
	AgentConf  float64            `json:"agent_conf,omitempty"`
	Final      string             `json:"final,omitempty"`   // Open-Jev if confident, else keyword
	Keyword    string             `json:"keyword,omitempty"` // TaskTier's pick for the same brief: fast | standard | deep
	Warning    string             `json:"warning,omitempty"` // down | timeout | bad-response | off: keywords decided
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

// jevOnceCtx memoizes ask per (kind, brief), evicting the entry when ctx is cancelled so caller cancels never stick.
func jevOnceCtx[T any](ctx context.Context, kind, brief string, ask func() T) T {
	if ctx.Err() != nil {
		var zero T
		return zero
	}
	key := sha256.Sum256([]byte(kind + "\x00" + brief))
	f, _ := jevMemo.LoadOrStore(key, sync.OnceValue(func() T {
		out := ask()
		if ctx.Err() != nil {
			jevMemo.Delete(key)
		}
		return out
	}))
	return f.(func() T)()
}

type jevClassification struct {
	ctx        context.Context
	text       string
	tierErr    error
	tierReady  chan struct{} // closed once Open-Jev has answered the tier question (shadow is set)
	agentReady chan struct{} // closed once the agent answer is in (agent is set)
	agentOnce  sync.Once     // the agent question is asked only when someone wants it
	shadow     JevShadow
	agent      jev.Result
}

// jevShared starts or joins the one request for brief; the first asker's context bounds it.
func jevShared(ctx context.Context, brief string) *jevClassification {
	return jevOnce("classify", brief, func() *jevClassification {
		c := newJevClassification(ctx)
		go c.run(brief)
		return c
	})
}

// classifierOrder is the configured routing.classifier; nil (unset) keeps the built-in order.
func classifierOrder() []string {
	if reg := loadRegistryWarn(); reg != nil {
		return reg.Routing.Classifier
	}
	return nil
}

func newJevClassification(ctx context.Context) *jevClassification {
	return &jevClassification{ctx: ctx, tierReady: make(chan struct{}), agentReady: make(chan struct{})}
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
	res, err := jev.Tier(c.ctx, c.text)
	c.shadow = JevShadow{Pick: res.Pick, Confidence: res.Confidence, Ms: res.Ms, Probs: res.Probs, Keyword: tierName(brief), Warning: jev.Class(err)}
	c.tierErr = err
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
		return c.shadow, c.agent
	}
	return JevShadow{Keyword: tierName(brief), Warning: jev.ClassTimeout}, jev.Result{}
}

// jevTierAnswer is the shared tier answer, without waiting for the agent.
func jevTierAnswer(ctx context.Context, brief string) JevShadow {
	brief = WithoutReviewLoop(brief)
	c := jevShared(ctx, brief)
	if c.wait(ctx, c.tierReady) {
		return c.shadow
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
	if res := jevAgentAnswer(ctx, brief); res.Confidence >= jev.Confident && agentid.IsSelectable(res.Pick) {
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

// jevTier is the shared tier pick from the configured classifier chain; "" falls back to keywords.
func jevTier(brief string) (alias, signal string) {
	return jevTierCtx(context.Background(), brief)
}

func jevTierCtx(ctx context.Context, brief string) (alias, signal string) {
	d := classifyTier(ctx, brief)
	if a := models.TierAliases[d.Tier]; a != "" {
		return a, d.Source + ":" + d.Tier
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

// tierNames and tierCost[true][pred] are the eval's asymmetric cost (scripts/jev/jev_eval.py COST).
var (
	tierNames = [3]string{"fast", "standard", "deep"}
	tierCost  = [3][3]float64{{0, 1, 2}, {2, 0, 1}, {6, 3, 0}}
)

// riskTier is the tier with the least expected cost over probs; "" when probs holds no valid tier distribution.
func riskTier(probs map[string]float64) string {
	total := 0.0
	for _, name := range tierNames {
		p := probs[name]
		if math.IsNaN(p) || math.IsInf(p, 0) || p < 0 {
			return ""
		}
		total += p
	}
	if total <= 0 {
		return ""
	}
	best, bestCost := "", 0.0
	for j, name := range tierNames {
		cost := 0.0
		for i, from := range tierNames {
			cost += probs[from] * tierCost[i][j]
		}
		if best == "" || cost < bestCost {
			best, bestCost = name, cost
		}
	}
	return best
}

// routed is the tier an answering Open-Jev decides (no probabilities: its pick at TierConfident); "" means keywords.
func (j JevShadow) routed() (tier, source string) {
	if j.Warning != "" {
		return "", ""
	}
	if tier = riskTier(j.Probs); tier != "" {
		return tier, "jev"
	}
	if j.Confidence >= jev.TierConfident {
		return j.Pick, "jev"
	}
	return "", ""
}

// final is the tier TaskTier acts on: routed's, else the keywords'.
func (j JevShadow) final() string {
	tier, _ := j.routed()
	return cmp.Or(tier, j.Keyword)
}
