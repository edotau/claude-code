package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/verb"
)

const ultraRotateLine = "claude-code gateway ultra-rotate [--tier standard|deep|frontier] [--include-databricks=true|false]\n" +
	"       [--offset-gemini=true|false] [--peek] [--vault <path>] [--format text|json]"

// ultraCandidate is one rotation slot: a Google AI Ultra bucket model or a verified Databricks model.
type ultraCandidate struct {
	Bucket   string // claude_3p | databricks | gemini
	Agent    route.AgentID
	Provider route.ProviderID
	Profile  route.ProfileID
	Pool     string
	Model    route.ModelID
	AgySlug  string
	weight   float64
}

func (c ultraCandidate) key() string { return string(c.Provider) + ":" + string(c.Model) }

// ultraRotation is the persisted fair-share state in providers/ultra-rotation.json.
type ultraRotation struct {
	Schema  int            `json:"schema"`
	Counts  map[string]int `json:"counts"`
	LastKey string         `json:"last_key"`
}

type ultraSlot struct{ model, slug string }

var (
	ultraClaude3p = map[route.Tier][]ultraSlot{
		route.TierFrontier: {{"claude-opus-5-5", "claude-opus-5-5-high"}, {"claude-sonnet-5-5", "claude-sonnet-5-5-high"}},
		route.TierDeep:     {{"claude-sonnet-5-5", "claude-sonnet-5-5-medium"}, {"claude-opus-5-5", "claude-opus-5-5-medium"}},
		route.TierStandard: {{"claude-sonnet-5-5", "claude-sonnet-5-5-low"}},
	}
	ultraGemini = map[route.Tier][]ultraSlot{
		route.TierFrontier: {{"gemini-4-argon", "gemini-pro-orchestrator-argon"}, {"gemini-4-carbon", "gemini-pro-orchestrator"}},
		route.TierDeep:     {{"gemini-4-carbon", "gemini-pro-orchestrator"}, {"gemini-4-neon", "gemini-pro-orchestrator-neon"}},
		route.TierStandard: {{"gemini-3-8-flash", "gemini-3-flash-agent"}},
	}
	ultraDatabricks = map[route.Tier][]route.ModelID{
		route.TierFrontier: {"claude-opus-5-5", "gpt-6-astra", "gpt-6-1-sol", "claude-sonnet-5-5"},
		route.TierDeep:     {"claude-sonnet-5-5", "gpt-6-sol", "gpt-6-luna"},
		route.TierStandard: {"claude-haiku-5-5", "gpt-5-4-mini", "gemini-3-8-flash"},
	}
)

type ultraFlags struct {
	tier, vaultPath, format        string
	includeDbx, offsetGemini, peek bool
}

func parseUltraFlags(args []string, streams verb.IO) (ultraFlags, int) {
	fs := flag.NewFlagSet("gateway ultra-rotate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var f ultraFlags
	fs.StringVar(&f.tier, "tier", string(route.TierFrontier), "standard|deep|frontier")
	fs.BoolVar(&f.includeDbx, "include-databricks", true, "include verified same-tier databricks models")
	fs.BoolVar(&f.offsetGemini, "offset-gemini", true, "halve Gemini weight to offset Google Gemini quota")
	fs.BoolVar(&f.peek, "peek", false, "preview the next pick without advancing rotation state")
	fs.StringVar(&f.vaultPath, "vault", "", "vault database path")
	fs.StringVar(&f.format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(ultraRotateLine))
	if code != -1 {
		return f, code
	}
	if code := verb.CheckTextJSON(streams, "gateway ultra-rotate", pos, f.format); code != -1 {
		return f, code
	}
	if _, ok := ultraClaude3p[route.Tier(f.tier)]; !ok {
		fmt.Fprintf(streams.Err, "claude-code gateway ultra-rotate: invalid --tier %q (want standard|deep|frontier)\n", f.tier)
		return f, verb.ExitUsage
	}
	return f, -1
}

func runGatewayUltraRotate(ctx context.Context, args []string, streams verb.IO) int {
	f, code := parseUltraFlags(args, streams)
	if code != -1 {
		return code
	}
	tier := route.Tier(f.tier)
	snap, cands, dbxCount := ultraCandidates(ctx, f, tier)
	statePath := filepath.Join(paths.StateDir(), "providers", "ultra-rotation.json")
	picked, err := advanceUltraRotation(ctx, statePath, cands, f.peek)
	if err != nil {
		return verb.FailRuntime(streams, "gateway ultra-rotate", err)
	}
	if f.format == "json" {
		return verb.WriteJSONExit(streams, ultraJSON(tier, picked, snap, len(cands)))
	}
	fmt.Fprintf(streams.Out, "%s·%s  %s  (%s, dispatch: %s)\n", picked.Provider, orDashUltra(string(picked.Profile)),
		picked.Model, picked.Bucket, strings.Join(ultraDispatchFlags(picked), " "))
	fmt.Fprintf(streams.Out, "claude-3p: %.0f%%  gemini: %.0f%%  databricks: %d models\n",
		snap.claudeRemaining*100, snap.remaining*100, dbxCount)
	return verb.ExitOK
}

// ultraCandidates builds the tier's pool: agy Claude 3p, verified Databricks models, then agy Orchestrator Gemini.
func ultraCandidates(ctx context.Context, f ultraFlags, tier route.Tier) (agyQuotaSnapshot, []ultraCandidate, int) {
	snap := agyQuotaSnapshot{signedOut: true}
	var agyProfile route.ProfileID
	if reg, err := launchRegistry(ctx, f.vaultPath); err == nil {
		if targets := agyTargets(reg); len(targets) > 0 {
			agyProfile, snap = targets[0].ID, cachedAgyQuota(ctx, time.Now())
		}
	}
	var cands []ultraCandidate
	if !snap.signedOut && !snap.claudeExhausted {
		cands = append(cands, agySlots(ultraClaude3p[tier], "claude_3p", agyProfile, snap.claudeRemaining)...)
	}
	dbxCount := 0
	if f.includeDbx {
		dbx := verifiedDatabricksCandidates(ctx, ultraDatabricks[tier])
		dbxCount = len(dbx)
		cands = append(cands, dbx...)
	}
	if !snap.signedOut && !snap.exhausted {
		w := snap.remaining
		if f.offsetGemini {
			w *= 0.5
		}
		cands = append(cands, agySlots(ultraGemini[tier], "gemini", agyProfile, w)...)
	}
	return snap, cands, dbxCount
}

func agySlots(slots []ultraSlot, bucket string, profile route.ProfileID, weight float64) []ultraCandidate {
	out := make([]ultraCandidate, 0, len(slots))
	for _, s := range slots {
		out = append(out, ultraCandidate{
			Bucket: bucket, Agent: route.AgentGemini, Provider: route.ProviderGoogle, Profile: profile,
			Model: route.ModelID(s.model), AgySlug: s.slug, weight: weight,
		})
	}
	return out
}

// verifiedDatabricksCandidates keeps the tier models with at least one ok databricks cell in reach.db.
func verifiedDatabricksCandidates(ctx context.Context, want []route.ModelID) []ultraCandidate {
	rows, err := readStoredChecks(ctx, filepath.Join(paths.StateDir(), "providers", "reach.db"))
	if err != nil {
		return nil
	}
	okProfile := map[route.ModelID]route.ProfileID{}
	for _, r := range rows {
		if r.Status == reach.CheckOK && r.Cell.Provider == route.ProviderDatabricks && okProfile[r.Cell.Model] == "" {
			okProfile[r.Cell.Model] = r.Cell.Profile
		}
	}
	var out []ultraCandidate
	for _, m := range want {
		prof, ok := okProfile[m]
		if !ok {
			continue
		}
		out = append(out, ultraCandidate{
			Bucket: "databricks", Agent: ultraAgentFor(m), Provider: route.ProviderDatabricks, Profile: prof,
			Pool: string(route.PoolDatabricks), Model: m, weight: 1,
		})
	}
	return out
}

func ultraAgentFor(m route.ModelID) route.AgentID {
	switch {
	case strings.HasPrefix(string(m), "gpt-"):
		return route.AgentCodex
	case strings.HasPrefix(string(m), "gemini-"):
		return route.AgentGemini
	}
	return route.AgentClaude
}

// pickUltra scores weight/(count+1); ties step away from the last pick, then keep list order.
func pickUltra(cands []ultraCandidate, st ultraRotation) (ultraCandidate, bool) {
	best, bestScore, found := ultraCandidate{}, -1.0, false
	for _, c := range cands {
		if c.weight <= 0 {
			continue
		}
		score := c.weight / float64(st.Counts[c.key()]+1)
		if score > bestScore || (score == bestScore && best.key() == st.LastKey && c.key() != st.LastKey) {
			best, bestScore, found = c, score, true
		}
	}
	return best, found
}

func advanceUltraRotation(ctx context.Context, path string, cands []ultraCandidate, peek bool) (ultraCandidate, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return ultraCandidate{}, err
	}
	unlock, err := lockStateFile(ctx, path+".lock", 5*time.Second)
	if err != nil {
		return ultraCandidate{}, err
	}
	defer unlock()
	st := ultraRotation{Schema: 1, Counts: map[string]int{}}
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &st) // a corrupt state file restarts the rotation
	}
	if st.Counts == nil {
		st.Counts = map[string]int{}
	}
	picked, ok := pickUltra(cands, st)
	if !ok {
		return ultraCandidate{}, errors.New("no healthy ultra-rotate candidate for this tier")
	}
	if peek {
		return picked, nil
	}
	st.Schema, st.LastKey = 1, picked.key()
	st.Counts[picked.key()]++
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return ultraCandidate{}, err
	}
	return picked, fsx.WriteAtomic(path, data, 0o600)
}

func ultraDispatchFlags(c ultraCandidate) []string {
	flags := []string{"--agent", string(c.Agent)}
	if c.Pool != "" {
		flags = append(flags, "--pool", c.Pool)
	} else {
		flags = append(flags, "--provider", string(c.Provider), "--profile", string(c.Profile))
	}
	flags = append(flags, "--model", string(c.Model))
	if c.Bucket == "claude_3p" {
		flags = append(flags, "--effort", c.AgySlug[strings.LastIndexByte(c.AgySlug, '-')+1:])
	}
	return flags
}

func ultraJSON(tier route.Tier, c ultraCandidate, snap agyQuotaSnapshot, n int) map[string]any {
	return map[string]any{
		"schema": 1, "tier": tier, "bucket": c.Bucket, "agent": c.Agent, "provider": c.Provider,
		"profile": c.Profile, "pool": c.Pool, "model": c.Model, "agy_slug": c.AgySlug,
		"dispatch_flags": slices.Clip(ultraDispatchFlags(c)),
		"quota":          map[string]float64{"gemini_remaining": snap.remaining, "claude_3p_remaining": snap.claudeRemaining},
		"candidates":     n,
	}
}

func orDashUltra(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
