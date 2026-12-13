package upstream

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/provider/inventory"
)

// Error kinds the walker branches on; they alias the shared vocabularies so ledger rows stay comparable.
const (
	ErrAuth      = status.ErrAuth
	ErrRateLimit = status.ErrRateLimit
	ErrQuota     = status.ErrQuota
	ErrUnserved  = inventory.ErrUnserved
	ErrTimeout   = status.ErrTimeout
	ErrUpstream  = inventory.ErrUpstream
	ErrContext   = status.ErrContext
	ErrUsage     = status.ErrUsage
	ErrFatal     = status.ErrFatal
	ErrCanceled  = status.ErrCanceled
)

// Reasons refine a kind; they are labels, never upstream text.
const (
	ReasonTPM            = "tpm"
	ReasonGatewayOnly    = "gateway_only"
	ReasonDeprecated     = inventory.ReasonDeprecated
	ReasonShouldNotRetry = "should_not_retry"
	ReasonTransport      = "transport"
	ReasonInvalidToken   = "invalid_token"
)

// CallError is one classified upstream failure; Message is a bounded summary and never holds credentials.
type CallError struct {
	Kind       status.ErrorKind
	Reason     string
	StatusCode int
	RetryAfter time.Duration
	Login      route.LoginID
	Model      route.ModelID
	Message    string
	Header     http.Header
	Gateway    meter.GatewayLimits // set only on a route.ProviderAIGateway hop
	Cause      error
}

// Error renders kind, reason, coordinates and status on one line.
func (e *CallError) Error() string {
	var b strings.Builder
	b.WriteString("upstream ")
	b.WriteString(string(e.Kind))
	if e.Reason != "" {
		b.WriteString("/")
		b.WriteString(e.Reason)
	}
	if e.Login != "" {
		b.WriteString(" ")
		b.WriteString(string(e.Login))
	}
	if e.Model != "" {
		b.WriteString(" ")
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

// Unwrap exposes the transport cause.
func (e *CallError) Unwrap() error { return e.Cause }

// MovesOn reports whether the walker may try the next target; only auth, rate_limit, quota and transient do.
func (e *CallError) MovesOn() bool {
	if e == nil || e.Reason == ReasonShouldNotRetry {
		return false
	}
	switch e.Kind {
	case ErrAuth, ErrRateLimit, ErrQuota, ErrUpstream, ErrTimeout:
		return true
	}
	return false
}

// Holds reports whether this failure writes a hold; the non-tripping class never does.
func (e *CallError) Holds() bool {
	return e != nil && (e.Kind == ErrRateLimit || e.Kind == ErrQuota)
}

// AsCallError unwraps err into a CallError, classifying any other error as a transport failure.
func AsCallError(err error) *CallError {
	if err == nil {
		return nil
	}
	if ce, ok := errors.AsType[*CallError](err); ok {
		return ce
	}
	return ClassifyTransport(err)
}

// ClassifyTransport maps a failure with no HTTP response: cancellation, timeout, dial or TLS error.
func ClassifyTransport(err error) *CallError {
	kind := inventory.ClassifyTransport(err)
	reason := ReasonTransport
	if kind == ErrCanceled {
		reason = ""
	}
	return &CallError{Kind: kind, Reason: reason, Cause: err}
}

// Classify maps an HTTP failure to a CallError using inventory.ClassifyHTTP plus the proxy-only reasons.
func Classify(statusCode int, body []byte, hdr http.Header, now time.Time) *CallError {
	if hdr == nil {
		hdr = http.Header{}
	}
	retryHeader := hdr.Get("Retry-After")
	e := &CallError{
		Kind:       inventory.ClassifyHTTP(statusCode, body, retryHeader),
		StatusCode: statusCode,
		RetryAfter: inventory.ParseRetryAfter(retryHeader, now),
		Header:     hdr.Clone(),
	}
	if src := inventory.NewHTTPError(statusCode, body, retryHeader, now); src != nil {
		e.Message = src.Message
	}
	if msg := upstreamMessage(body); msg != "" {
		e.Message = msg
	}
	refine(e, bytes.ToLower(body))
	if strings.EqualFold(strings.TrimSpace(hdr.Get("x-should-retry")), "false") {
		e.Reason = ReasonShouldNotRetry
	}
	return e
}

// ReadGateway reads the AI Gateway limit headers; a hop of any other provider reads as unseen, whatever it carries.
func ReadGateway(provider route.ProviderID, h http.Header, now time.Time) meter.GatewayLimits {
	if provider != route.ProviderAIGateway {
		return meter.GatewayLimits{}
	}
	limits := meter.GatewayLimits{
		Schema: meter.GatewaySchema, ObservedAt: now,
		RetryAfter: inventory.ParseRetryAfter(h.Get(meter.HeaderGatewayRetryAfter), now),
	}
	for _, name := range HeaderNames(h) {
		if strings.HasPrefix(name, meter.HeaderGatewayPrefix) {
			limits.HeaderNames = append(limits.HeaderNames, name)
		}
	}
	return limits
}

// maxUpstreamMessage bounds the provider text kept on an error; some bodies echo the request back.
const maxUpstreamMessage = 500

// upstreamMessage reads the provider's own error text (error.message, a string error, or message), token-scrubbed.
func upstreamMessage(body []byte) string {
	var doc struct {
		Message string          `json:"message"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return ""
	}
	msg := doc.Message
	var nested struct {
		Message string `json:"message"`
	}
	var flat string
	switch {
	case json.Unmarshal(doc.Error, &nested) == nil && nested.Message != "":
		msg = nested.Message
	case json.Unmarshal(doc.Error, &flat) == nil && flat != "":
		msg = flat
	}
	msg = strings.Join(strings.Fields(msg), " ")
	return textx.Truncate(redact.NewScrubber().String(msg), maxUpstreamMessage)
}

// refineRule sets kind and reason when status and lower-cased body text both match.
type refineRule struct {
	status int
	phrase string
	kind   status.ErrorKind
	reason string
}

var refineRules = []refineRule{
	{http.StatusTooManyRequests, "tokens per minute", ErrRateLimit, ReasonTPM},
	{http.StatusForbidden, "ai gateway", ErrFatal, ReasonGatewayOnly},
	{http.StatusForbidden, "unity gateway", ErrFatal, ReasonGatewayOnly},
	{http.StatusBadRequest, "is deprecated", ErrUnserved, ReasonDeprecated},
}

// refine adds the reasons inventory does not know: per-minute tokens, gateway-only and deprecated endpoints.
func refine(e *CallError, text []byte) {
	for _, r := range refineRules {
		if e.StatusCode == r.status && bytes.Contains(text, []byte(r.phrase)) {
			e.Kind, e.Reason = r.kind, r.reason
			return
		}
	}
	switch {
	case e.Kind == ErrAuth && e.StatusCode == http.StatusBadRequest:
		e.Reason = ReasonInvalidToken
	case e.StatusCode != 0:
		e.Reason = fmt.Sprintf("http_%d", e.StatusCode)
	}
}
