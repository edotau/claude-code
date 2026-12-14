//go:build regression

package cli

import (
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestOrderDeadlineExtendsForRegressionTestsRegression(t *testing.T) {
	plainCases := []struct {
		name string
		ord  subagents.Order
	}{
		{name: "build_vet", ord: subagents.Order{Verify: "go build ./... && go vet ./..."}},
		{name: "workflow_eval", ord: subagents.Order{Verify: "claude-code workflow eval all --mode replay"}},
		{name: "prose_word", ord: subagents.Order{Brief: &subagents.Brief{Goal: "validate zero regression"}}},
	}
	for _, tc := range plainCases {
		if got := orderDeadline(tc.ord); got != defaultOrderDeadline {
			t.Fatalf("%s orderDeadline = %v, want %v", tc.name, got, defaultOrderDeadline)
		}
		if got := orderLandWait(tc.ord); got != defaultOrderLandWait {
			t.Fatalf("%s orderLandWait = %v, want %v", tc.name, got, defaultOrderLandWait)
		}
	}

	cases := []struct {
		name string
		ord  subagents.Order
	}{
		{name: "regression_file", ord: subagents.Order{Owns: []string{"internal/driver/pi/pool_regression_test.go"}}},
		{name: "regression_tag", ord: subagents.Order{Verify: "go test -tags=regression ./internal/cli"}},
		{name: "race_flag", ord: subagents.Order{Verify: "go test -race -count=1 ./internal/gateway"}},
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
