package cli

import (
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestOrderDeadlineExtendsForRegressionTestsRegression(t *testing.T) {
	plain := subagents.Order{Verify: "go build ./... && go vet ./..."}
	if got := orderDeadline(plain); got != defaultOrderDeadline {
		t.Fatalf("plain orderDeadline = %v, want %v", got, defaultOrderDeadline)
	}
	if got := orderLandWait(plain); got != defaultOrderLandWait {
		t.Fatalf("plain orderLandWait = %v, want %v", got, defaultOrderLandWait)
	}

	cases := []struct {
		name string
		ord  subagents.Order
	}{
		{name: "regression_file", ord: subagents.Order{Owns: []string{"internal/driver/pi/pool_regression_test.go"}}},
		{name: "regression_flag", ord: subagents.Order{Verify: "go test ./internal/cli -run TestOrderDeadlineRegression"}},
		{name: "race_flag", ord: subagents.Order{Verify: "go test -race -count=1 ./internal/gateway"}},
		{name: "workflow_eval", ord: subagents.Order{Verify: "claude-code workflow eval all --mode replay"}},
	}
	for _, tc := range cases {
		if got := orderDeadline(tc.ord); got != regressionOrderDeadline {
			t.Fatalf("%s orderDeadline = %v, want %v", tc.name, got, regressionOrderDeadline)
		}
		if got := orderLandWait(tc.ord); got != regressionOrderLandWait {
			t.Fatalf("%s orderLandWait = %v, want %v", tc.name, got, regressionOrderLandWait)
		}
	}

	explicit := subagents.Order{Verify: "go test -race ./..."}
	explicit.Budget.Deadline = time.Hour
	if got := orderDeadline(explicit); got != time.Hour {
		t.Fatalf("explicit budget deadline = %v, want %v", got, time.Hour)
	}
}
