package reach

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
)

// MatrixSchema is the version of MatrixInput, Check and SessionRoute documents.
const MatrixSchema = 1

// Group is the endpoint family a cell's calls go to on its workspace host.
type Group string

// Endpoint groups; the gateway is experimental and never part of rotation unless the model id asks for it.
const (
	GroupServing Group = "serving"
	GroupGateway Group = "gateway"
)

// CheckStatus is the result of one discovery call; only CheckOK makes a cell usable.
type CheckStatus string

// Check results; untested marks an endpoint discovery has no call for (not a chat model).
const (
	CheckOK       CheckStatus = "ok"
	CheckFail     CheckStatus = "fail"
	CheckUntested CheckStatus = "untested"
)

// ProfileRef names one sign-in to one workspace. Profiles that share Host are one workspace.
type ProfileRef struct {
	Provider route.ProviderID `json:"provider"`
	Profile  route.ProfileID  `json:"profile"`
	Host     string           `json:"host"`
	Auth     AuthKind         `json:"auth"`
}

// MatrixInput is the one input of discovery: every profile is checked against every model id.
type MatrixInput struct {
	Schema   int             `json:"schema"`
	Profiles []ProfileRef    `json:"profiles"`
	Models   []route.ModelID `json:"models"`
}

// CellID is a cell's stable key: provider·profile/group/model.
type CellID string

// Cell is one coordinate of the matrix: a sign-in, an endpoint group and a plain model id.
type Cell struct {
	Provider route.ProviderID `json:"provider"`
	Profile  route.ProfileID  `json:"profile"`
	Host     string           `json:"host"`
	Auth     AuthKind         `json:"auth"`
	Group    Group            `json:"group"`
	Model    route.ModelID    `json:"model"`
}

// Check is one stored row: a cell, what it is served as, and what one real call to it returned.
type Check struct {
	Schema     int           `json:"schema"`
	Cell       Cell          `json:"cell"`
	Served     route.ModelID `json:"served"`
	Wire       route.Wire    `json:"wire"`
	Endpoint   string        `json:"endpoint"`
	Status     CheckStatus   `json:"status"`
	HTTPStatus int           `json:"http_status"` // 0 when no call was made (untested, or the request never left)
	ErrorKind  string        `json:"error_kind"`  // "" only for ok; else the failure class or why it is untested
	CheckedAt  time.Time     `json:"checked_at"`
}

// SessionRoute is what a launched session runs on for its whole life: its complete route and the verified cells its
// proxy credential admits. A resume reuses exactly this set.
type SessionRoute struct {
	Schema int            `json:"schema"`
	Route  route.Resolved `json:"route"`
	Cells  []CellID       `json:"cells"`
}

// ID derives the cell's key from its coordinates.
func (c Cell) ID() CellID {
	return CellID(fmt.Sprintf("%s/%s/%s", c.Provider.Login(c.Profile), c.Group, c.Model))
}

// Complete refuses a cell with any coordinate unset or malformed.
func (c Cell) Complete() error {
	return fieldChecks{
		"provider": !c.Provider.Valid(), "profile": !c.Profile.Valid(), "host": strings.TrimSpace(c.Host) == "",
		"auth": !c.Auth.Valid(), "group": c.Group != GroupServing && c.Group != GroupGateway, "model": !c.Model.Valid(),
	}.err("cell " + string(c.ID()))
}

// Complete refuses an input with no profile, no model, a repeated entry or an incomplete profile.
func (in MatrixInput) Complete() error {
	if in.Schema != MatrixSchema || len(in.Profiles) == 0 || len(in.Models) == 0 {
		return fmt.Errorf("matrix input: want schema %d, at least one profile and one model", MatrixSchema)
	}
	seen := map[string]bool{}
	for _, c := range in.Cells() {
		if err := c.Complete(); err != nil {
			return err
		}
		if seen[string(c.ID())] {
			return fmt.Errorf("matrix input: %s is listed twice", c.ID())
		}
		seen[string(c.ID())] = true
	}
	return nil
}

// Cells expands the input into every profile x model coordinate; a system.ai. id is the gateway group.
func (in MatrixInput) Cells() []Cell {
	cells := make([]Cell, 0, len(in.Profiles)*len(in.Models))
	for _, p := range in.Profiles {
		for _, m := range in.Models {
			group := GroupServing
			if rest, ok := strings.CutPrefix(string(m), "system.ai."); ok {
				group, m = GroupGateway, route.ModelID(rest)
			}
			cells = append(cells, Cell{Provider: p.Provider, Profile: p.Profile, Host: p.Host, Auth: p.Auth, Group: group, Model: m})
		}
	}
	return cells
}

// Complete refuses a row with any field unset, and a status that disagrees with its HTTP status or error kind.
func (c Check) Complete() error {
	if err := c.Cell.Complete(); err != nil {
		return err
	}
	okCall := c.HTTPStatus >= 200 && c.HTTPStatus < 300
	consistent := map[CheckStatus]bool{
		CheckOK: okCall && c.ErrorKind == "", CheckFail: !okCall && c.ErrorKind != "",
		CheckUntested: c.HTTPStatus == 0 && c.ErrorKind != "",
	}
	return fieldChecks{
		"schema": c.Schema != MatrixSchema, "served": c.Served == "", "wire": !c.Wire.Valid(),
		"endpoint": strings.TrimSpace(c.Endpoint) == "", "checked_at": c.CheckedAt.IsZero(),
		"status": !consistent[c.Status],
	}.err("check " + string(c.Cell.ID()))
}

// Complete refuses a session route whose route is incomplete or whose cell set is empty or repeats a cell.
func (s SessionRoute) Complete() error {
	if err := s.Route.Complete(); err != nil {
		return err
	}
	cells := slices.Clone(s.Cells)
	slices.Sort(cells)
	return fieldChecks{
		"schema": s.Schema != MatrixSchema, "cells": len(cells) == 0 || len(slices.Compact(cells)) != len(s.Cells),
	}.err("session route " + string(s.Route.ID()))
}

// fieldChecks maps a field name to whether its check failed.
type fieldChecks map[string]bool

// err names every failed field of what; nil when none failed.
func (f fieldChecks) err(what string) error {
	var names []string
	for name, bad := range f {
		if bad {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	slices.Sort(names)
	return fmt.Errorf("%s: missing or invalid %s", what, strings.Join(names, ", "))
}
