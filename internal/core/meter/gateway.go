package meter

import "time"

// GatewaySchema versions GatewayLimits and GatewayAnswer records.
const GatewaySchema = 1

// AI Gateway limit headers; only Retry-After is confirmed, the x-databricks-gateway-* names are unverified.
const (
	HeaderGatewayRetryAfter = "Retry-After"
	HeaderGatewayPrefix     = "x-databricks-gateway-"
)

// GatewayLimits is the limit reading of one AI Gateway answer; the zero value means the hop was not a gateway hop.
type GatewayLimits struct {
	Schema      int           `json:"schema"`
	ObservedAt  time.Time     `json:"observed_at"`
	RetryAfter  time.Duration `json:"retry_after_ns,omitempty"`
	HeaderNames []string      `json:"header_names,omitempty"`
}

// Seen reports that the reading came from an AI Gateway hop at all.
func (l GatewayLimits) Seen() bool { return l.Schema != 0 }

// GatewayAnswer is what the proxy saw of one refused answer from an AI Gateway login.
type GatewayAnswer struct {
	Limits   GatewayLimits
	Quota    bool
	PerModel bool
}
