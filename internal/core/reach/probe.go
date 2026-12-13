package reach

import (
	"time"

	"github.com/edotau/claude-code/internal/core/route"
)

// ProbeSchema is the version of ProbeReport documents.
const ProbeSchema = 1

// ProbeReport is one model called once on each of its cells, side by side; it is printed and never stored.
type ProbeReport struct {
	Schema    int           `json:"schema"`
	Model     route.ModelID `json:"model"`
	Sides     []ProbeSide   `json:"sides"`
	CheckedAt time.Time     `json:"checked_at"`
}

// ProbeSide is what one tiny request to one cell returned; Reachable means the cell answered 2xx.
type ProbeSide struct {
	Cell       Cell          `json:"cell"`
	Served     route.ModelID `json:"served"`
	Wire       route.Wire    `json:"wire"`
	Endpoint   string        `json:"endpoint"`
	Reachable  bool          `json:"reachable"`
	HTTPStatus int           `json:"http_status"` // 0 when no request left or the transport failed
	ErrorKind  string        `json:"error_kind"`  // "" only when reachable
	ConnectMs  int64         `json:"connect_ms"`  // dial start to TLS done; 0 on a reused connection
	TTFBMs     int64         `json:"ttfb_ms"`     // ready connection to first response byte
	TotalMs    int64         `json:"total_ms"`    // ready connection to the end of the body
	ConnReused bool          `json:"conn_reused"` // the request rode a connection an earlier side opened
	Decodes    bool          `json:"decodes"`     // the 2xx body decoded with the wire's own codec
	DecodeErr  string        `json:"decode_error,omitempty"`
}
