package reach

import (
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
)

func validCheck() Check {
	return Check{
		Schema: MatrixSchema,
		Cell: Cell{
			Provider: route.ProviderDatabricks, Profile: "user-dev", Host: "https://dev.example",
			Auth: AuthM2M, Group: GroupServing, Model: "claude-sonnet-5-5",
		},
		Served: "databricks-claude-sonnet-5-5", Wire: route.WireAnthropic,
		Endpoint: "https://dev.example/serving-endpoints", Status: CheckOK,
		HTTPStatus: 200, CheckedAt: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
	}
}

func TestCheckComplete(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*Check)
		wantErr string
	}{
		{name: "valid ok", mutate: func(*Check) {}},
		{name: "ok with 429", mutate: func(c *Check) { c.HTTPStatus = 429 }, wantErr: "status"},
		{name: "ok with error kind", mutate: func(c *Check) { c.ErrorKind = "err" }, wantErr: "status"},
		{name: "fail without error kind", mutate: func(c *Check) { c.Status, c.HTTPStatus = CheckFail, 500 }, wantErr: "status"},
		{name: "invalid response with 200", mutate: func(c *Check) { c.Status, c.HTTPStatus, c.ErrorKind = CheckFail, 200, "invalid_response" }},
		{name: "untested with call", mutate: func(c *Check) { c.Status, c.HTTPStatus, c.ErrorKind = CheckUntested, 200, "non_chat" }, wantErr: "status"},
		{name: "valid fail", mutate: func(c *Check) { c.Status, c.HTTPStatus, c.ErrorKind = CheckFail, 429, "http_429" }},
		{name: "valid untested", mutate: func(c *Check) { c.Status, c.HTTPStatus, c.ErrorKind = CheckUntested, 0, "non_chat" }},
		{name: "bad schema", mutate: func(c *Check) { c.Schema = 0 }, wantErr: "schema"},
		{name: "missing served", mutate: func(c *Check) { c.Served = "" }, wantErr: "served"},
		{name: "missing wire", mutate: func(c *Check) { c.Wire = "" }, wantErr: "wire"},
		{name: "missing endpoint", mutate: func(c *Check) { c.Endpoint = " " }, wantErr: "endpoint"},
		{name: "missing checked_at", mutate: func(c *Check) { c.CheckedAt = time.Time{} }, wantErr: "checked_at"},
		{name: "missing host", mutate: func(c *Check) { c.Cell.Host = "" }, wantErr: "host"},
		{name: "missing provider", mutate: func(c *Check) { c.Cell.Provider = "" }, wantErr: "provider"},
		{name: "missing profile", mutate: func(c *Check) { c.Cell.Profile = "" }, wantErr: "profile"},
		{name: "missing auth", mutate: func(c *Check) { c.Cell.Auth = "" }, wantErr: "auth"},
		{name: "bad group", mutate: func(c *Check) { c.Cell.Group = "other" }, wantErr: "group"},
		{name: "missing model", mutate: func(c *Check) { c.Cell.Model = "" }, wantErr: "model"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chk := validCheck()
			tc.mutate(&chk)
			err := chk.Complete()
			if tc.wantErr == "" && err != nil {
				t.Fatalf("Complete() = %v, want nil", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("Complete() = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestMatrixInputCompleteAndCells(t *testing.T) {
	p := ProfileRef{Provider: route.ProviderDatabricks, Profile: "user-dev", Host: "https://dev.example", Auth: AuthM2M}
	in := MatrixInput{
		Schema:   MatrixSchema,
		Profiles: []ProfileRef{p},
		Models:   []route.ModelID{"claude-sonnet-5-5", "system.ai.claude-fable-5-2-pre-efs-zdr"},
	}
	if err := in.Complete(); err != nil {
		t.Fatalf("Complete(valid) = %v", err)
	}
	cells := in.Cells()
	if len(cells) != 2 || cells[0].Group != GroupServing || cells[1].Group != GroupGateway || cells[1].Model != "claude-fable-5-2-pre-efs-zdr" {
		t.Fatalf("Cells() = %+v, want serving + stripped gateway", cells)
	}
	bad := []MatrixInput{
		{Schema: 2, Profiles: []ProfileRef{p}, Models: []route.ModelID{"claude-sonnet-5-5"}},
		{Schema: MatrixSchema, Profiles: []ProfileRef{{Provider: route.ProviderDatabricks, Profile: "dev", Auth: AuthOAuth}}, Models: []route.ModelID{"claude-sonnet-5-5"}},
		{Schema: MatrixSchema, Profiles: []ProfileRef{p}, Models: []route.ModelID{"claude-sonnet-5-5", "claude-sonnet-5-5"}},
		{Schema: MatrixSchema, Profiles: []ProfileRef{p}, Models: []route.ModelID{"system.ai.fable", "system.ai.fable"}},
	}
	for i, b := range bad {
		if err := b.Complete(); err == nil {
			t.Errorf("case %d: Complete() = nil, want error", i)
		}
	}
}

func TestSessionRouteComplete(t *testing.T) {
	r := route.Resolved{
		Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Profile: "user-dev",
		Login: route.ProviderDatabricks.Login("user-dev"), Model: "claude-sonnet-5-5",
		Served: "databricks-claude-sonnet-5-5", CLIModel: "databricks-claude-sonnet-5-5",
		Wire: route.WireAnthropic, Runner: route.RunnerCLI, Surface: route.SurfaceProxy,
		Exposure: string(ExposureProxy), Endpoint: "https://dev.example/serving-endpoints",
		EndpointSpec: &route.EndpointSpec{BaseURL: "https://dev.example/serving-endpoints"},
		AuthSpec:     &route.AuthSpec{Kind: "m2m"},
	}
	cell := Cell{
		Provider: route.ProviderDatabricks, Profile: "user-dev", Host: "https://dev.example",
		Auth: AuthM2M, Group: GroupServing, Model: "claude-sonnet-5-5",
	}.ID()
	if err := (SessionRoute{Schema: MatrixSchema, Route: r, Cells: []CellID{cell}}).Complete(); err != nil {
		t.Fatalf("Complete(valid) = %v", err)
	}
	for name, sr := range map[string]SessionRoute{
		"empty cells":     {Schema: MatrixSchema, Route: r},
		"duplicate cells": {Schema: MatrixSchema, Route: r, Cells: []CellID{cell, cell}},
		"bad schema":      {Schema: 0, Route: r, Cells: []CellID{cell}},
		"incomplete":      {Schema: MatrixSchema, Route: route.Resolved{Provider: route.ProviderDatabricks}, Cells: []CellID{cell}},
	} {
		if err := sr.Complete(); err == nil {
			t.Errorf("%s: Complete() = nil, want error", name)
		}
	}
}
