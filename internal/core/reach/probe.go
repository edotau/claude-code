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

// ProbeSide is one tiny request's result for a cell; Reachable means 2xx, and timings are in milliseconds.
type ProbeSide struct {
	Cell       Cell          `json:"cell"`
	Served     route.ModelID `json:"served"`
	Wire       route.Wire    `json:"wire"`
	Endpoint   string        `json:"endpoint"`
	Reachable  bool          `json:"reachable"`
	HTTPStatus int           `json:"http_status"`
	ErrorKind  string        `json:"error_kind"`
	ConnectMs  int64         `json:"connect_ms"`
	TTFBMs     int64         `json:"ttfb_ms"`
	TotalMs    int64         `json:"total_ms"`
	ConnReused bool          `json:"conn_reused"`
	Decodes    bool          `json:"decodes"`
	DecodeErr  string        `json:"decode_error,omitempty"`
}
