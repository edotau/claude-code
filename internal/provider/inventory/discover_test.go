package inventory

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

type stubCaller func(context.Context, reach.Cell) (CallResult, error)

func TestInvalidResponseRetainsHTTPWithoutVerification(t *testing.T) {
	cell := testMatrixInput().Cells()[0]
	row := buildCheck(cell, CallResult{Served: "databricks-" + cell.Model, Wire: route.WireAnthropic,
		Endpoint: cell.Host + "/serving-endpoints", HTTPStatus: 200, ErrorKind: "invalid_response"})
	if row.Status != reach.CheckFail || row.HTTPStatus != 200 || row.ErrorKind != "invalid_response" {
		t.Fatalf("invalid response became verified: %+v", row)
	}
	if err := row.Complete(); err != nil {
		t.Fatal(err)
	}
}

func (f stubCaller) Call(ctx context.Context, cell reach.Cell) (CallResult, error) {
	return f(ctx, cell)
}

func TestKeepNewest(t *testing.T) {
	in := []route.ModelID{
		"claude-opus-4-1", "claude-opus-5", "claude-opus-5-5",
		"gpt-5-mini", "gpt-5-4-mini", "gpt-4-mini",
		"gpt-oss-20b", "gpt-oss-120b", "gemini-3-8-flash",
		"claude-sonnet-4-5-20250929", "claude-sonnet-5", "claude-sonnet-5-5",
		"system.ai.claude-fable-5-1", "system.ai.claude-fable-5-2", "system.ai.claude-fable-4-0",
	}
	got := KeepNewest(in, 2)
	want := []route.ModelID{
		"claude-opus-5", "claude-opus-5-5",
		"gpt-5-mini", "gpt-5-4-mini",
		"gpt-oss-20b", "gpt-oss-120b", "gemini-3-8-flash",
		"claude-sonnet-5", "claude-sonnet-5-5",
		"system.ai.claude-fable-5-1", "system.ai.claude-fable-5-2",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("KeepNewest() = %v; want %v", got, want)
	}
}

func testMatrixInput() reach.MatrixInput {
	return reach.MatrixInput{
		Schema: reach.MatrixSchema,
		Profiles: []reach.ProfileRef{
			{Provider: route.ProviderDatabricks, Profile: "user-dev", Host: "https://dev.example", Auth: reach.AuthM2M},
			{Provider: route.ProviderDatabricks, Profile: "user-qa", Host: "https://qa.example", Auth: reach.AuthM2M},
		},
		Models: []route.ModelID{"claude-sonnet-5-5", "claude-haiku-5-5", "claude-opus-5-5", "gpt-5-4-mini"},
	}
}

func TestDiscoverConcurrencyAndStatusMapping(t *testing.T) {
	var mu sync.Mutex
	inFlight := map[string]*atomic.Int32{"https://dev.example": {}, "https://qa.example": {}}
	maxSeen := map[string]*atomic.Int32{"https://dev.example": {}, "https://qa.example": {}}
	var stored []reach.Check

	caller := stubCaller(func(_ context.Context, cell reach.Cell) (CallResult, error) {
		cur := inFlight[cell.Host].Add(1)
		defer inFlight[cell.Host].Add(-1)
		for {
			prev := maxSeen[cell.Host].Load()
			if cur <= prev || maxSeen[cell.Host].CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		res := CallResult{Served: "databricks-" + cell.Model, Wire: route.WireAnthropic, Endpoint: cell.Host + "/serving-endpoints"}
		switch cell.Model {
		case "claude-haiku-5-5":
			res.HTTPStatus = 429
		case "gpt-5-4-mini":
			res.Untested, res.ErrorKind, res.HTTPStatus = true, "non_chat", 200
		default:
			res.HTTPStatus = 200
		}
		return res, nil
	})
	err := Discover(context.Background(), testMatrixInput(), caller, Options{AllVersions: true}, func(c reach.Check) error {
		mu.Lock()
		stored = append(stored, c)
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	assertDiscoverResults(t, stored, maxSeen)
}

func assertDiscoverResults(t *testing.T, stored []reach.Check, maxSeen map[string]*atomic.Int32) {
	t.Helper()
	if len(stored) != 8 {
		t.Fatalf("stored %d rows, want 8", len(stored))
	}
	for host, m := range maxSeen {
		if m.Load() > hostCalls {
			t.Fatalf("host %s reached %d in-flight calls, cap is %d", host, m.Load(), hostCalls)
		}
	}
	for _, c := range stored {
		switch c.Cell.Model {
		case "claude-haiku-5-5":
			if c.Status != reach.CheckFail || c.ErrorKind != "http_429" {
				t.Fatalf("429 row = %+v, want fail/http_429", c)
			}
		case "gpt-5-4-mini":
			if c.Status != reach.CheckUntested || c.HTTPStatus != 0 {
				t.Fatalf("untested row = %+v, want untested with http_status=0", c)
			}
		default:
			if c.Status != reach.CheckOK || c.ErrorKind != "" {
				t.Fatalf("ok row = %+v, want ok", c)
			}
		}
	}
}

func TestDiscoverStopsOnErrors(t *testing.T) {
	base := reach.MatrixInput{
		Schema:   reach.MatrixSchema,
		Profiles: []reach.ProfileRef{{Provider: route.ProviderDatabricks, Profile: "user-dev", Host: "https://dev.example", Auth: reach.AuthM2M}},
		Models:   []route.ModelID{"claude-sonnet-5-5"},
	}
	okRes := CallResult{Served: "databricks-claude-sonnet-5-5", Wire: route.WireAnthropic, Endpoint: "https://dev.example/serving-endpoints", HTTPStatus: 200}
	cases := []struct {
		name string
		call stubCaller
		put  func(reach.Check) error
	}{
		{
			name: "caller error",
			call: func(context.Context, reach.Cell) (CallResult, error) { return CallResult{}, errors.New("boom") },
			put:  func(reach.Check) error { return nil },
		},
		{
			name: "incomplete result",
			call: func(context.Context, reach.Cell) (CallResult, error) {
				return CallResult{Served: "x", HTTPStatus: 200}, nil
			},
			put: func(reach.Check) error { return nil },
		},
		{
			name: "store error",
			call: func(context.Context, reach.Cell) (CallResult, error) { return okRes, nil },
			put:  func(reach.Check) error { return errors.New("disk full") },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := Discover(context.Background(), base, tc.call, Options{AllVersions: true}, tc.put); err == nil {
				t.Fatalf("Discover(%s) = nil, want error", tc.name)
			}
		})
	}
}
