package meter

import "time"

// GatewaySchema versions GatewayLimits and GatewayAnswer records.
const GatewaySchema = 1

// AI Gateway limit headers. Only Retry-After is confirmed; the plan names the x-databricks-gateway-* family and no
// member of it has been seen on the wire, so a reading keeps the names under the prefix and parses none of them.
const (
	HeaderGatewayRetryAfter = "Retry-After"
	HeaderGatewayPrefix     = "x-databricks-gateway-" // unverified family; compared lower-cased
)

// GatewayLimits is the limit reading of one AI Gateway answer; the zero value means the hop was not a gateway hop.
type GatewayLimits struct {
	Schema      int           `json:"schema"`
	ObservedAt  time.Time     `json:"observed_at"`
	RetryAfter  time.Duration `json:"retry_after_ns,omitempty"` // zero when the answer stated none
	HeaderNames []string      `json:"header_names,omitempty"`   // lower-cased names under the prefix; never values
}

// Seen reports that the reading came from an AI Gateway hop at all.
func (l GatewayLimits) Seen() bool { return l.Schema != 0 }

// GatewayAnswer is what the proxy saw of one refused answer from an AI Gateway login.
type GatewayAnswer struct {
	Limits   GatewayLimits
	Quota    bool // the refusal classified as quota, not rate limit
	PerModel bool // a per-minute-token limit: the hold is the model's, not the login's
}
