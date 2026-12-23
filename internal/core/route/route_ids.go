// Package route defines execution targets and routing requests without I/O or global state.
package route

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// AgentID names a vendor agent; pi is a Runner, not an agent.
type AgentID string

// Canonical agents.
const (
	AgentClaude   AgentID = "claude"
	AgentCodex    AgentID = "codex"
	AgentCopilot  AgentID = "copilot"
	AgentGemini   AgentID = "gemini"
	AgentOpencode AgentID = "opencode"
	AgentQwen     AgentID = "qwen"
)

// Valid reports a canonical agent, never a runner or an alias.
func (id AgentID) Valid() bool {
	switch id {
	case AgentClaude, AgentCodex, AgentCopilot, AgentGemini, AgentOpencode, AgentQwen:
		return true
	}
	return false
}

// String preserves the stored spelling, including invalid input.
func (id AgentID) String() string { return string(id) }

// ProviderID names an endpoint platform in the closed provider catalog.
type ProviderID string

// Canonical providers; profiles name accounts within these platforms.
const (
	ProviderAIGateway  ProviderID = "ai-gateway"
	ProviderAnthropic  ProviderID = "anthropic"
	ProviderDatabricks ProviderID = "databricks"
	ProviderGitHub     ProviderID = "github"
	ProviderGoogle     ProviderID = "google"
	ProviderMagnitude  ProviderID = "magnitude"
	ProviderOpenAI     ProviderID = "openai"
)

// Valid reports a provider from the catalog, not a profile or runner.
func (id ProviderID) Valid() bool {
	switch id {
	case ProviderAIGateway, ProviderAnthropic, ProviderDatabricks, ProviderGitHub, ProviderGoogle, ProviderMagnitude, ProviderOpenAI:
		return true
	}
	return false
}

// IsDatabricksWorkspace reports providers backed by Databricks workspace hosts and OAuth/M2M credentials.
func (id ProviderID) IsDatabricksWorkspace() bool {
	return id == ProviderDatabricks || id == ProviderAIGateway
}

// String preserves the stored spelling, including invalid input.
func (id ProviderID) String() string { return string(id) }

// Login forms the credential key; callers validate the parts at their input boundary.
func (id ProviderID) Login(profile ProfileID) LoginID {
	return LoginID(string(id) + "·" + string(profile))
}

// ProfileID names one account using filename-safe ASCII letters, digits, dots, underscores and dashes.
type ProfileID string

// Valid excludes empty names, path separators and the special directory entries dot and dot-dot.
func (id ProfileID) Valid() bool {
	if id == "" || id == "." || id == ".." {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// String preserves the stored spelling, including invalid input.
func (id ProfileID) String() string { return string(id) }

// LoginID is "<provider>·<profile>" (U+00B7); one login may serve multiple agents and models.
type LoginID string

// Valid requires exactly one separator and valid provider and profile parts.
func (id LoginID) Valid() bool {
	provider, profile, ok := strings.Cut(string(id), "·")
	return ok && ProviderID(provider).Valid() && ProfileID(profile).Valid()
}

func (id LoginID) matches(provider ProviderID, profile ProfileID) bool {
	const sep = "·"
	wantLen := len(provider) + len(sep) + len(profile)
	s := string(id)
	return len(s) == wantLen && s[:len(provider)] == string(provider) &&
		s[len(provider):len(provider)+len(sep)] == sep && s[len(provider)+len(sep):] == string(profile)
}

// String preserves the stored spelling, including invalid input.
func (id LoginID) String() string { return string(id) }

// Provider returns the portion before the first middle dot; Valid checks the complete key.
func (id LoginID) Provider() ProviderID {
	provider, _, _ := strings.Cut(string(id), "·")
	return ProviderID(provider)
}

// Profile returns the portion after the first middle dot, or empty when the separator is absent.
func (id LoginID) Profile() ProfileID {
	_, profile, _ := strings.Cut(string(id), "·")
	return ProfileID(profile)
}

// Route forms a route key without changing the model's wire spelling.
func (id LoginID) Route(agent AgentID, model ModelID) RouteID {
	return RouteID(string(agent) + "@" + string(id) + "/" + string(model))
}

// ModelID is a plain wire model name, never a routing selector or a provider-qualified name.
type ModelID string

// Valid permits vendor model namespaces but rejects route prefixes and the client-only [1m] marker.
func (id ModelID) Valid() bool {
	if id == "" {
		return false
	}
	start := 0
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= utf8.RuneSelf:
			return id.validUnicode()
		case c <= ' ' || c == '\x7f' || c == ':' || c == '@' || c == '[' || c == ']' || c == '\\':
			return false
		case c == '/':
			if !id.validPart(start, i) {
				return false
			}
			start = i + 1
		}
	}
	return id[start:].validSegment()
}

func (id ModelID) validPart(start, end int) bool {
	part := id[start:end]
	return part.validSegment() && (start != 0 || !ProviderID(part).Valid())
}

func (id ModelID) validUnicode() bool {
	if !modelText(id).plain() {
		return false
	}
	start := 0
	for i, c := range id {
		switch c {
		case ':', '@', '·', '[', ']', '\\':
			return false
		case '/':
			if !id.validPart(start, i) {
				return false
			}
			start = i + 1
		}
	}
	return id[start:].validSegment()
}

func (id ModelID) validSegment() bool {
	return id != "" && id != "." && id != ".."
}

// String preserves the stored spelling, including invalid input.
func (id ModelID) String() string { return string(id) }

// Normalize trims whitespace and strips a client-only trailing [1m] context marker.
func (id ModelID) Normalize() ModelID {
	s := strings.TrimSpace(string(id))
	if len(s) > 4 && strings.EqualFold(s[len(s)-4:], "[1m]") {
		s = strings.TrimSpace(s[:len(s)-4])
	}
	return ModelID(s)
}

// Account names an external user or handle attached to a profile (e.g. "edotau" or "@edotau").
type Account string

// Normalize trims whitespace and strips an optional leading @ prefix.
func (a Account) Normalize() string {
	s := strings.TrimSpace(string(a))
	s = strings.TrimPrefix(s, "@")
	return strings.TrimSpace(s)
}

// Valid reports a non-empty plain handle after normalization.
func (a Account) Valid() bool {
	s := a.Normalize()
	return s != "" && modelText(s).plain()
}

// modelText isolates text encoding checks from the model's routing-prefix and namespace grammar.
type modelText string

// plain requires a non-empty UTF-8 token with no whitespace or control characters.
func (t modelText) plain() bool {
	if t == "" {
		return false
	}
	i := 0
	for ; i < len(t); i++ {
		if c := t[i]; c >= utf8.RuneSelf {
			break
		} else if c <= ' ' || c == '\x7f' {
			return false
		}
	}
	if i == len(t) {
		return true
	}
	if !utf8.ValidString(string(t[i:])) {
		return false
	}
	for _, c := range t[i:] {
		if c <= ' ' || c == '\x7f' || (c >= utf8.RuneSelf && (unicode.IsSpace(c) || unicode.IsControl(c))) {
			return false
		}
	}
	return true
}

// RouteID is "<agent>@<provider>·<profile>/<model>"; the model is everything after the first slash.
type RouteID string

// Valid checks the component types without discarding model namespace segments.
func (id RouteID) Valid() bool {
	agent, target, at := strings.Cut(string(id), "@")
	login, model, slash := strings.Cut(target, "/")
	return at && slash && AgentID(agent).Valid() && LoginID(login).Valid() && ModelID(model).Valid()
}

// String preserves the stored spelling, including invalid input.
func (id RouteID) String() string { return string(id) }

// Agent returns the portion before the first at sign; Valid checks the complete key.
func (id RouteID) Agent() AgentID {
	agent, _, _ := strings.Cut(string(id), "@")
	return AgentID(agent)
}

// Login returns the credential key between the at sign and the first slash.
func (id RouteID) Login() LoginID {
	_, target, _ := strings.Cut(string(id), "@")
	login, _, _ := strings.Cut(target, "/")
	return LoginID(login)
}

// Model returns everything after the target's first slash, preserving vendor namespaces.
func (id RouteID) Model() ModelID {
	_, target, _ := strings.Cut(string(id), "@")
	_, model, _ := strings.Cut(target, "/")
	return ModelID(model)
}

// Serves reports whether served names model on this provider; workspaces add a databricks- or system.ai. prefix.
func (id ProviderID) Serves(served, model ModelID) bool {
	if served == model {
		return true
	}
	if !id.IsDatabricksWorkspace() {
		return false
	}
	return strings.TrimPrefix(strings.TrimPrefix(string(served), "databricks-"), "system.ai.") == string(model)
}
