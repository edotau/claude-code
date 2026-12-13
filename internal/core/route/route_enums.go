package route

import "strings"

// Runner identifies the execution mechanism, independently of the agent and wire dialect.
type Runner string

// Concrete runners, plus the request-only auto selector.
const (
	RunnerCLI   Runner = "cli"
	RunnerPi    Runner = "pi"
	RunnerServe Runner = "serve"
	RunnerSDK   Runner = "sdk"
	RunnerHTTP  Runner = "http"
	RunnerAuto  Runner = "auto"
)

// Valid reports a concrete runner; auto is accepted only by request validation.
func (r Runner) Valid() bool {
	switch r {
	case RunnerCLI, RunnerPi, RunnerServe, RunnerSDK, RunnerHTTP:
		return true
	}
	return false
}

// Wire names a model API dialect; serving is a Surface, not a wire.
type Wire string

// Supported wire dialects.
const (
	WireAnthropic   Wire = "anthropic"
	WireOpenAI      Wire = "openai"
	WireResponses   Wire = "responses"
	WireGemini      Wire = "gemini"
	WireInvocations Wire = "invocations"
)

// Valid reports one of the five dialects.
func (w Wire) Valid() bool {
	switch w {
	case WireAnthropic, WireOpenAI, WireResponses, WireGemini, WireInvocations:
		return true
	}
	return false
}

// Surface identifies the endpoint surface rather than its message encoding.
type Surface string

// Endpoint surfaces.
const (
	SurfaceServing Surface = "serving"
	SurfaceGateway Surface = "gateway"
	SurfaceDirect  Surface = "direct"
	SurfaceProxy   Surface = "proxy"
	SurfaceCLI     Surface = "cli"
)

// Valid reports a known surface.
func (s Surface) Valid() bool {
	switch s {
	case SurfaceServing, SurfaceGateway, SurfaceDirect, SurfaceProxy, SurfaceCLI:
		return true
	}
	return false
}

// Tier describes the requested reasoning class, not a model alias.
type Tier string

// Routing tiers, from fast work to the strongest served model.
const (
	TierFast     Tier = "fast"
	TierStandard Tier = "standard"
	TierDeep     Tier = "deep"
	TierFrontier Tier = "frontier"
)

// Valid reports one of the four tiers.
func (t Tier) Valid() bool {
	return t == TierFast || t == TierStandard || t == TierDeep || t == TierFrontier
}

// Effort is the harness reasoning scale; vendor-specific clamping happens outside core.
type Effort string

// Reasoning efforts.
const (
	EffortMinimal Effort = "minimal"
	EffortLow     Effort = "low"
	EffortMedium  Effort = "medium"
	EffortHigh    Effort = "high"
	EffortXHigh   Effort = "xhigh"
)

// Valid reports one of the five effort levels.
func (e Effort) Valid() bool {
	switch e {
	case EffortMinimal, EffortLow, EffortMedium, EffortHigh, EffortXHigh:
		return true
	}
	return false
}

// ThinkingMode names which thinking shapes a model accepts on its wire; empty is unknown and changes nothing.
type ThinkingMode string

// Thinking modes, each measured against the serving endpoint (HTTP 200 or 400 per shape).
const (
	ThinkingBudget       ThinkingMode = "budget"        // enabled with budget_tokens, or disabled; adaptive is rejected
	ThinkingAdaptive     ThinkingMode = "adaptive"      // adaptive or disabled; a token budget is rejected
	ThinkingAdaptiveOnly ThinkingMode = "adaptive_only" // adaptive or no field; a budget and disabled are rejected
	ThinkingLevel        ThinkingMode = "level"         // gemini wire: thinkingLevel only; any thinkingBudget is rejected
)

// Valid reports a known mode or the empty unknown one.
func (m ThinkingMode) Valid() bool {
	switch m {
	case "", ThinkingBudget, ThinkingAdaptive, ThinkingAdaptiveOnly, ThinkingLevel:
		return true
	}
	return false
}

// Adaptive reports a model that rejects a token budget and takes adaptive thinking instead.
func (m ThinkingMode) Adaptive() bool { return m == ThinkingAdaptive || m == ThinkingAdaptiveOnly }

// FallbackMode describes which dispatch hops a request asks the planner to consider.
type FallbackMode string

// Fallback modes; the zero value leaves the choice to the request's defaults.
const (
	FallbackNone   FallbackMode = "none"
	FallbackPin    FallbackMode = "pin"
	FallbackPool   FallbackMode = "pool"
	FallbackAgents FallbackMode = "agents"
	FallbackAll    FallbackMode = "all"
)

// Valid reports a concrete fallback mode.
func (f FallbackMode) Valid() bool {
	return f == FallbackNone || f == FallbackPin || f == FallbackPool || f == FallbackAgents || f == FallbackAll
}

// Pool is the set of model slots a planner considers before ranking candidates.
type Pool string

// Routing pools; auto considers all ready slots in the requested tier.
const (
	PoolAuto       Pool = "auto"
	PoolClaude     Pool = "claude"
	PoolNative     Pool = "native"
	PoolHybrid     Pool = "hybrid"
	PoolDatabricks Pool = "databricks"
	PoolAIGateway  Pool = "ai-gateway"
	PoolManual     Pool = "manual"
)

// Valid reports a known pool, including auto.
func (p Pool) Valid() bool {
	switch p {
	case PoolAuto, PoolClaude, PoolNative, PoolHybrid, PoolDatabricks, PoolAIGateway, PoolManual:
		return true
	}
	return false
}

// HopRole explains a dispatch-level hop; proxy retries remain inside that hop.
type HopRole string

// Planned hop roles, not execution statuses.
const (
	HopLead     HopRole = "lead"
	HopPin      HopRole = "pin"
	HopSibling  HopRole = "sibling"
	HopAgent    HopRole = "agent"
	HopOverflow HopRole = "overflow"
	HopLocal    HopRole = "local"
)

// Valid reports a known hop role.
func (r HopRole) Valid() bool {
	switch r {
	case HopLead, HopPin, HopSibling, HopAgent, HopOverflow, HopLocal:
		return true
	}
	return false
}

// AuthMode filters profiles by authentication style; oauth matches cli/oauth and apikey matches key/pat.
type AuthMode string

// Auth selectors for CLI flags and route overlays.
const (
	AuthModeOAuth  AuthMode = "oauth"
	AuthModeAPIKey AuthMode = "apikey"
	AuthModeCLI    AuthMode = "cli"
	AuthModeKey    AuthMode = "key"
	AuthModePAT    AuthMode = "pat"
	AuthModeM2M    AuthMode = "m2m"
	AuthModeNone   AuthMode = "none"
)

// Valid reports a known auth mode selector.
func (m AuthMode) Valid() bool {
	switch m {
	case AuthModeOAuth, AuthModeAPIKey, AuthModeCLI, AuthModeKey, AuthModePAT, AuthModeM2M, AuthModeNone:
		return true
	}
	return false
}

// MatchesKind reports whether a profile auth kind satisfies selector m.
func (m AuthMode) MatchesKind(kind string) bool {
	k := strings.ToLower(strings.TrimSpace(kind))
	switch m {
	case "":
		return true
	case AuthModeOAuth:
		return k == "oauth" || k == "cli"
	case AuthModeAPIKey:
		return k == "key" || k == "pat"
	default:
		return k == string(m)
	}
}
