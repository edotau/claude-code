package remote

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
)

// ProbeKind tells an unauthorized account and an absent ssh server apart from an unexplained failure.
type ProbeKind string

const (
	ProbeAnswered ProbeKind = "answered"
	ProbeDenied   ProbeKind = "denied"    // sshd answered and refused this account
	ProbeNoServer ProbeKind = "no_server" // port 22 refused or dropped on a peer the tailnet shows online
	ProbeFailed   ProbeKind = "failed"
)

// ProbeResult says whether ssh answered on one machine; Reason is set only on failure.
type ProbeResult struct {
	Machine string        `json:"machine"`
	OK      bool          `json:"ok"`
	Kind    ProbeKind     `json:"kind"`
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
	out := ProbeResult{Machine: m.DNSName, Kind: ProbeFailed, Elapsed: res.Elapsed}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		out.Reason = "no answer within " + limit.String()
	case err != nil:
		out.Reason = err.Error()
	case res.ExitCode == 0:
		out.OK, out.Kind = true, ProbeAnswered
	default:
		out.Reason = lastLine(stderr.String(), "exit "+strconv.Itoa(res.ExitCode))
		out.Kind = probeKind(out.Reason)
	}
	return out
}

// probeKind reads ssh's own reason line; the deadline above stays `failed` because a waiting auth step also hits it.
func probeKind(reason string) ProbeKind {
	switch {
	case strings.Contains(reason, "Permission denied"):
		return ProbeDenied
	case strings.HasPrefix(reason, "ssh: connect to host") &&
		(strings.HasSuffix(reason, "Connection refused") || strings.HasSuffix(reason, "timed out")):
		return ProbeNoServer
	}
	return ProbeFailed
}

// lastLine returns ssh's final stderr line, which carries its reason, or fallback when there is none.
func lastLine(s, fallback string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if last := strings.TrimSpace(lines[len(lines)-1]); last != "" {
		return last
	}
	return fallback
}
