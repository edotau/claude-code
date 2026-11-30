// Package serving owns Databricks serving-endpoint URL derivation and the served-models disk cache.
package served

import (
	"net/url"
	"strings"
)

const (
	// ServingRoot is the Databricks workspace serving-endpoints path prefix.
	ServingRoot = "/serving-endpoints"
	// CatalogPath is the Databricks workspace serving-endpoints listing path.
	CatalogPath = "/api/2.0/serving-endpoints"
	// ProtocolAnthropic, ProtocolOpenAI, ProtocolResponses, ProtocolGemini, ProtocolInvocations name serving dialects.
	ProtocolAnthropic   = "anthropic"
	ProtocolOpenAI      = "openai"
	ProtocolResponses   = "responses"
	ProtocolGemini      = "gemini"
	ProtocolInvocations = "invocations"
)

// BaseURL derives the Databricks serving base URL for dialect from a workspace host, or "" when host is blank.
func BaseURL(host, dialect string) string {
	host = strings.TrimRight(strings.TrimSpace(host), "/")
	if host == "" {
		return ""
	}
	switch dialect {
	case ProtocolAnthropic:
		return host + ServingRoot + "/anthropic"
	case ProtocolGemini:
		return host + ServingRoot + "/gemini"
	case ProtocolOpenAI, ProtocolResponses, ProtocolInvocations:
		return host + ServingRoot
	}
	return ""
}

// IsGatewayPath is a URL or path with a decoded `ai-gateway` segment or `system.ai.` model segment, never called.
func IsGatewayPath(raw string) bool {
	path := raw
	if u, err := url.Parse(raw); err == nil && (u.Host != "" || u.Scheme != "") {
		path = u.EscapedPath() // a host or query never counts
	} else {
		path, _, _ = strings.Cut(path, "?")
		path, _, _ = strings.Cut(path, "#")
	}
	for range 4 { // percent-escapes (even tripled) must not hide a segment
		for seg := range strings.SplitSeq(strings.ToLower(path), "/") {
			if seg == "ai-gateway" || (seg != "system.ai" && IsGatewayModel(seg)) {
				return true
			}
		}
		dec := unescapeLax(path)
		if dec == path {
			return false
		}
		path = dec
	}
	return false
}

// unescapeLax decodes each segment on its own, keeping a malformed one as is so it cannot hide its neighbours.
func unescapeLax(path string) string {
	segs := strings.Split(path, "/")
	for i, seg := range segs {
		if dec, err := url.PathUnescape(seg); err == nil {
			segs[i] = dec
		}
	}
	return strings.Join(segs, "/")
}

// IsGatewayModel is a Unity Catalog system.ai model id (`system.ai.` or `system.ai-`); only AI Gateway serves it.
func IsGatewayModel(id string) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	return id == "system.ai" || strings.HasPrefix(id, "system.ai.") || strings.HasPrefix(id, "system.ai-")
}

// GatewayRefusal is the one message every refused gateway-only model, path or id carries.
func GatewayRefusal(what string) string {
	return what + " is served only via Unity AI Gateway, which the harness never routes to; use another model"
}

// ClientPath returns the serving request path under a dialect's base URL (including ?alt=sse for streamed Gemini).
func ClientPath(dialect, wireModel string, stream bool) string {
	switch dialect {
	case ProtocolAnthropic:
		return "/v1/messages"
	case ProtocolResponses:
		return "/responses"
	case ProtocolOpenAI:
		return "/chat/completions"
	case ProtocolGemini:
		if stream {
			return "/v1beta/models/" + wireModel + ":streamGenerateContent?alt=sse"
		}
		return "/v1beta/models/" + wireModel + ":generateContent"
	case ProtocolInvocations:
		return "/" + wireModel + "/invocations"
	}
	return ""
}

// EndpointURL joins base with dialect's serving client path; returns "" when base or path is empty.
func EndpointURL(base, dialect, wireModel string, stream bool) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	suffix := ClientPath(dialect, wireModel, stream)
	if base == "" || suffix == "" {
		return ""
	}
	return base + suffix
}

// DirectURL builds the full Databricks serving URL from a dynamic workspace host, dialect and wire model id.
func DirectURL(host, dialect, wireModel string, stream bool) string {
	return EndpointURL(BaseURL(host, dialect), dialect, wireModel, stream)
}
