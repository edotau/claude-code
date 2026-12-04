package ladder

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/proxy/dialect"
	"github.com/edotau/claude-code/internal/proxy/upstream"
)

const (
	// upstreamDetail stands for provider error text, which must never reach the client.
	upstreamDetail = "upstream-private-detail-778899"
	streamHead     = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_fixture\",\"model\":\"fixture-sonnet\",\"usage\":{\"input_tokens\":11,\"output_tokens\":1}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n"
	streamTail = "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":7}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	buffered = `{"id":"msg_fixture","type":"message","role":"assistant","model":"fixture-sonnet",` +
		`"content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":11,"output_tokens":7}}`
)

// fails answers with an HTTP error before any body the client could use.
func fails(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, upstreamDetail, code) }
}

// sends writes body and flushes; hold then keeps the stream open until the caller goes away.
func sends(contentType, body string, hold bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
		_ = http.NewResponseController(w).Flush()
		if hold {
			<-r.Context().Done()
		}
	}
}

type fixedCredential struct{}

func (fixedCredential) Acquire(context.Context, registry.ProviderSpec, registry.ProfileSpec) (auth.Token, error) {
	return auth.Token{Value: "opaque-access-fixture-112233"}, nil
}

type anyProfile struct{}

func (anyProfile) Profile(p route.ProviderID, id route.ProfileID) (registry.ProviderSpec, registry.ProfileSpec, bool) {
	return registry.ProviderSpec{ID: p}, registry.ProfileSpec{ID: id, Provider: p}, true
}

type ledgerRows struct{ rows []meter.UsageRow }

func (l *ledgerRows) AppendAndIndex(_ context.Context, row meter.UsageRow) error {
	l.rows = append(l.rows, row)
	return nil
}

// cancelOnFirstByte is a client that hangs up as soon as it has received part of the answer.
type cancelOnFirstByte struct {
	http.ResponseWriter
	cancel context.CancelFunc
}

func (c cancelOnFirstByte) Write(p []byte) (int, error) {
	c.cancel()
	return c.ResponseWriter.Write(p)
}

type walkCase struct {
	name          string
	first, second http.HandlerFunc
	buffered      bool
	clientCancels bool
	status        int
	served        route.ProfileID // empty: no hop answered in full
	tries         []int           // upstream status per try
	errKind       status.ErrorKind
	requests      int64  // lower bound on the ledger row
	inputTokens   int64  // lower bound on the ledger row
	body          string // substring the client must have received
}

var (
	fullStream = sends("text/event-stream", streamHead+streamTail, false)
	walkCases  = []walkCase{
		{name: "500 before any byte moves to the next hop", first: fails(500), second: fullStream,
			status: 200, served: "beta", tries: []int{500, 200}, requests: 1, inputTokens: 11, body: "message_stop"},
		{name: "429 before any byte moves to the next hop", first: fails(429), second: fullStream,
			status: 200, served: "beta", tries: []int{429, 200}, requests: 1, inputTokens: 11, body: "message_stop"},
		{name: "buffered 500 moves on and usage comes from the JSON reply", first: fails(500),
			second: sends("application/json", buffered, false), buffered: true,
			status: 200, served: "beta", tries: []int{500, 200}, requests: 1, inputTokens: 11, body: buffered},
		{name: "400 is the caller's error and stops the walk", first: fails(400), second: fullStream,
			status: 400, tries: []int{400}, errKind: upstream.ErrUsage, body: `"type":"error"`},
		{name: "every hop failing answers with the last status", first: fails(500), second: fails(503),
			status: 503, tries: []int{500, 503}, errKind: upstream.ErrUpstream, body: `"type":"error"`},
		{name: "stream cut after its first bytes is never retried",
			first: sends("text/event-stream", streamHead, false), second: fullStream,
			status: 200, tries: []int{200}, errKind: status.ErrTransient, requests: 1, inputTokens: 11, body: "content_block_delta"},
		{name: "client cancel mid-stream keeps 200 and counts the request",
			first: sends("text/event-stream", streamHead, true), second: fullStream, clientCancels: true,
			status: 200, tries: []int{200}, errKind: upstream.ErrCanceled, requests: 1, body: "message_start"},
	}
)

func TestWalkerServe(t *testing.T) {
	caller, err := upstream.NewCaller(upstream.Options{HTTP: &http.Client{}, Creds: fixedCredential{}, Profiles: anyProfile{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range walkCases {
		t.Run(tc.name, func(t *testing.T) {
			var hits [2]atomic.Int32
			var hops []route.Hop
			for i, handler := range []http.HandlerFunc{tc.first, tc.second} {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits[i].Add(1)
					handler(w, r)
				}))
				t.Cleanup(srv.Close)
				profile := []route.ProfileID{"alpha", "beta"}[i]
				hops = append(hops, route.Hop{N: i + 1, Route: route.Resolved{
					Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Profile: profile,
					Login: route.ProviderDatabricks.Login(profile), Model: "fixture-sonnet", Wire: route.WireAnthropic,
					Runner: route.RunnerHTTP, Surface: route.SurfaceServing, Endpoint: srv.URL}})
			}
			ledger := &ledgerRows{}
			walker, err := NewWalker(Config{Codecs: dialect.DefaultRegistry(), Sender: caller, Ledger: ledger})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			rec := httptest.NewRecorder()
			var client http.ResponseWriter = rec
			if tc.clientCancels {
				client = cancelOnFirstByte{ResponseWriter: rec, cancel: cancel}
			}
			res := walker.Serve(ctx, Call{
				ID: "call-fixture", Wire: route.WireAnthropic, Stream: !tc.buffered, Agent: route.AgentClaude,
				Body: []byte(`{"model":"fixture-sonnet","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`),
				Plan: route.RoutePlan{Schema: 1, Hops: hops},
			}, client)
			checkWalk(t, tc, walkOutcome{res: res, rec: rec, ledger: ledger, secondHits: int(hits[1].Load())})
		})
	}
}

// walkOutcome is everything one Serve call left behind.
type walkOutcome struct {
	res        Result
	rec        *httptest.ResponseRecorder
	ledger     *ledgerRows
	secondHits int
}

// checkWalk asserts the tries, the client reply, and the single ledger row one call must leave.
func checkWalk(t *testing.T, tc walkCase, got walkOutcome) {
	t.Helper()
	var tries []int
	for _, try := range got.res.Tries {
		tries = append(tries, try.StatusCode)
	}
	if !slices.Equal(tries, tc.tries) || got.secondHits != len(tc.tries)-1 {
		t.Fatalf("tries = %v with %d sends to the second hop, want %v", tries, got.secondHits, tc.tries)
	}
	var served route.ProfileID
	if got.res.Served != nil {
		served = got.res.Served.Profile
	}
	var kind status.ErrorKind
	if got.res.Err != nil {
		kind = got.res.Err.Kind
	}
	if served != tc.served || kind != tc.errKind {
		t.Fatalf("served = %q, error kind = %q; want %q, %q (%v)", served, kind, tc.served, tc.errKind, got.res.Err)
	}
	checkReply(t, tc, got)
}

// checkReply covers what leaves the proxy: status, body without upstream text, and usage on one ledger row.
func checkReply(t *testing.T, tc walkCase, got walkOutcome) {
	t.Helper()
	body := got.rec.Body.String()
	if got.res.Status != tc.status || got.rec.Code != tc.status {
		t.Fatalf("client got %d (result %d), want %d", got.rec.Code, got.res.Status, tc.status)
	}
	if !strings.Contains(body, tc.body) || strings.Contains(body, upstreamDetail) {
		t.Fatalf("client body lacks %q or carries upstream text:\n%s", tc.body, body)
	}
	rows := got.ledger.rows
	if len(rows) != 1 || rows[0].ID != "proxy:call-fixture" {
		t.Fatalf("ledger rows = %+v, want exactly one for the call", rows)
	}
	if usage := rows[0].Usage; usage.Requests < tc.requests || usage.InputTokens < tc.inputTokens {
		t.Fatalf("ledger usage = %+v, want at least %d requests and %d input tokens", usage, tc.requests, tc.inputTokens)
	}
}
