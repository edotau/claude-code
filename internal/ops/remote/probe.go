package remote

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
)

// ProbeResult says whether ssh answered on one machine; Reason is set only on failure.
type ProbeResult struct {
	Machine string        `json:"machine"`
	OK      bool          `json:"ok"`
	Reason  string        `json:"reason,omitempty"`
	Elapsed time.Duration `json:"elapsed"`
}

// Probe runs `true` on m, bounded by twice the connect timeout so an auth step that waits cannot hang it.
func (c *Client) Probe(ctx context.Context, m Machine) ProbeResult {
	limit := 2 * c.opts.ConnectTimeout
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var stderr bytes.Buffer
	res, err := c.Run(ctx, m, []string{"true"}, Streams{Stderr: &stderr})
	out := ProbeResult{Machine: m.DNSName, Elapsed: res.Elapsed}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		out.Reason = "no answer within " + limit.String()
	case err != nil:
		out.Reason = err.Error()
	case res.ExitCode == 0:
		out.OK = true
	default:
		out.Reason = lastLine(stderr.String(), "exit "+strconv.Itoa(res.ExitCode))
	}
	return out
}

// lastLine returns ssh's final stderr line, which carries its reason, or fallback when there is none.
func lastLine(s, fallback string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if last := strings.TrimSpace(lines[len(lines)-1]); last != "" {
		return last
	}
	return fallback
}
