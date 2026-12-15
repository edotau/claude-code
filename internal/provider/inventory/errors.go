package inventory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
)

// Error kinds this package adds beside core/status; upstream reuses transient so status.ErrorKind.IsValid holds.
const (
	// ErrUnserved means the model or endpoint is not served on this login; core/status has no value for it yet.
	ErrUnserved status.ErrorKind = "unserved"
	// ErrUpstream is a provider-side 5xx failure, an alias of status.ErrTransient.
	ErrUpstream = status.ErrTransient
)

// ReasonDeprecated labels the model mark of a login whose provider answered that the model is deprecated.
const ReasonDeprecated = "deprecated"

// maxRetryAfter caps a provider-supplied Retry-After so a bogus header cannot hold a route for days.
const maxRetryAfter = 24 * time.Hour

// ReachError is one classified provider failure; Message never carries credential material.
type ReachError struct {
	Kind       status.ErrorKind
	StatusCode int
	RetryAfter time.Duration
	Provider   route.ProviderID
	Profile    route.ProfileID
	Model      route.ModelID
	Message    string
	Cause      error
}

// Error renders the kind, coordinates, status and message on one line.
func (e *ReachError) Error() string {
	var b strings.Builder
	b.WriteString(string(e.Kind))
	switch {
	case e.Profile != "":
		b.WriteString(" " + string(e.Provider.Login(e.Profile)))
	case e.Provider != "": // a listing error knows no profile; Login would print a dangling "provider·"
		b.WriteString(" " + string(e.Provider))
	}
	if e.Model != "" {
		b.WriteString("/")
		b.WriteString(string(e.Model))
	}
	if e.StatusCode != 0 {
		fmt.Fprintf(&b, ": HTTP %d", e.StatusCode)
	}
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	if e.Cause != nil {
		b.WriteString(": ")
		b.WriteString(e.Cause.Error())
	}
	return b.String()
}

// Unwrap exposes the underlying cause to errors.Is and errors.As.
func (e *ReachError) Unwrap() error { return e.Cause }

// Response bodies refine classification only; public messages use fixed HTTP labels, never upstream text.
func NewHTTPError(statusCode int, body []byte, retryAfterHeader string, now time.Time) *ReachError {
	return &ReachError{
		Kind:       ClassifyHTTP(statusCode, body, retryAfterHeader),
		StatusCode: statusCode,
		RetryAfter: ParseRetryAfter(retryAfterHeader, now),
		Message:    http.StatusText(statusCode),
	}
}

// ClassifyTransport maps a failure that produced no HTTP response to an error kind.
func ClassifyTransport(err error) status.ErrorKind {
	switch {
	case errors.Is(err, context.Canceled):
		return status.ErrCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return status.ErrTimeout
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return status.ErrTimeout
	}
	return status.ErrTransient
}

// exactKinds maps status codes whose meaning does not depend on the body or headers.
var exactKinds = map[int]status.ErrorKind{
	http.StatusUnauthorized:          status.ErrAuth,
	http.StatusForbidden:             status.ErrAuth,
	http.StatusTooManyRequests:       status.ErrRateLimit,
	http.StatusNotFound:              ErrUnserved,
	http.StatusGone:                  ErrUnserved,
	http.StatusRequestTimeout:        status.ErrTimeout,
	http.StatusGatewayTimeout:        status.ErrTimeout,
	http.StatusRequestEntityTooLarge: status.ErrContext,
}

// ClassifyHTTP maps a provider response to an error kind; body text refines context, quota, token and unserved cases.
func ClassifyHTTP(statusCode int, body []byte, retryAfterHeader string) status.ErrorKind {
	if kind, ok := classifyBody(statusCode, bytes.ToLower(body)); ok {
		return kind
	}
	if kind, ok := exactKinds[statusCode]; ok {
		return kind
	}
	switch {
	case statusCode >= 500:
		return serverKind(statusCode, retryAfterHeader)
	case statusCode >= 400:
		return status.ErrUsage
	case statusCode >= 200:
		return status.ErrSchema
	}
	return status.ErrTransient
}

// serverKind treats an overloaded 503/529 that names a Retry-After as a hold, and other 5xx as an upstream failure.
func serverKind(statusCode int, retryAfterHeader string) status.ErrorKind {
	overloaded := statusCode == http.StatusServiceUnavailable || statusCode == 529
	if overloaded && strings.TrimSpace(retryAfterHeader) != "" {
		return status.ErrRateLimit
	}
	return ErrUpstream
}

// bodyRule refines a status code by body text; rules are tried in order and the first match wins.
type bodyRule struct {
	applies func(statusCode int) bool
	phrases []string
	kind    status.ErrorKind
}

// bodyRules phrases are lower-case and specific enough not to match ordinary error prose.
var bodyRules = []bodyRule{
	{
		applies: func(code int) bool { return code < 500 },
		phrases: []string{
			"context_length_exceeded", "context length", "context window", "maximum context",
			"prompt is too long", "too many tokens", "input is too long", "exceeds the maximum number of tokens",
			"exceed model maximum", "maximum model length",
		},
		kind: status.ErrContext,
	},
	{
		applies: func(code int) bool { return code != http.StatusUnauthorized },
		phrases: []string{
			"insufficient_quota", "quota exceeded", "exceeded your current quota", "quota_exceeded",
			"billing", "credit balance", "usage limit", "budget_exceeded", "reached its limit",
		},
		kind: status.ErrQuota,
	},
	{
		applies: func(code int) bool { return code == http.StatusBadRequest },
		phrases: []string{"invalid token", "invalid access token", "invalid api key", "invalid_api_key"},
		kind:    status.ErrAuth,
	},
	{
		applies: func(code int) bool { return code == http.StatusBadRequest || code == http.StatusNotFound },
		phrases: []string{
			"endpoint_not_found", "resource_does_not_exist", "model_not_found", "does not exist",
			"is not ready", "not_ready", "model not found", "no such model", "unknown model",
		},
		kind: ErrUnserved,
	},
}

// classifyBody returns a kind only when the body text names a cause more precise than the status code.
func classifyBody(statusCode int, text []byte) (status.ErrorKind, bool) {
	if statusCode < 400 || len(text) == 0 {
		return "", false
	}
	for _, rule := range bodyRules {
		if rule.applies(statusCode) && containsAny(text, rule.phrases) {
			return rule.kind, true
		}
	}
	return "", false
}

func containsAny(text []byte, phrases []string) bool {
	for _, phrase := range phrases {
		if bytes.Contains(text, []byte(phrase)) {
			return true
		}
	}
	return false
}

// ParseRetryAfter reads delta-seconds or an HTTP date relative to now; unparseable or past values are zero.
func ParseRetryAfter(header string, now time.Time) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	var wait time.Duration
	if seconds, err := strconv.ParseFloat(header, 64); err == nil {
		if seconds <= 0 || seconds > maxRetryAfter.Seconds() {
			return clampRetry(seconds)
		}
		wait = time.Duration(seconds * float64(time.Second))
	} else if at, err := http.ParseTime(header); err == nil {
		wait = at.Sub(now)
	}
	return min(max(wait, 0), maxRetryAfter)
}

func clampRetry(seconds float64) time.Duration {
	if seconds <= 0 {
		return 0
	}
	return maxRetryAfter
}
