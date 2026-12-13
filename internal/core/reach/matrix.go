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

// Surface maps the endpoint group to its route surface.
func (g Group) Surface() route.Surface {
	if g == GroupGateway {
		return route.SurfaceGateway
	}
	return route.SurfaceServing
}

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

// CellID is a cell's stable key: provider·profile/group/model (or provider·profile:auth/group/model via PrincipalID).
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

// ID derives the cell's profile-level key (provider·profile/group/model).
func (c Cell) ID() CellID {
	return CellID(string(c.Provider) + "·" + string(c.Profile) + "/" + string(c.Group) + "/" + string(c.Model))
}

// PrincipalID derives the principal-qualified cell key (provider·profile:auth/group/model) when Auth is set.
func (c Cell) PrincipalID() CellID {
	if c.Auth == "" {
		return c.ID()
	}
	return CellID(string(c.Provider) + "·" + string(c.Profile) + ":" + string(c.Auth) +
		"/" + string(c.Group) + "/" + string(c.Model))
}

// LegacyIDs returns profile-level and pre-unification gw-* fallback keys for verified-cell lookup.
func (c Cell) LegacyIDs() []CellID {
	base := c.ID()
	if c.Provider == route.ProviderDatabricks && c.Group == GroupGateway {
		gwProf := string(c.Profile)
		if !strings.HasPrefix(gwProf, "gw-") {
			gwProf = "gw-" + gwProf
		}
		return []CellID{base, CellID(string(route.ProviderAIGateway) + "·" + gwProf + "/" + string(GroupGateway) + "/" + string(c.Model))}
	}
	if c.Provider == route.ProviderAIGateway && (c.Group == "" || c.Group == GroupGateway) {
		if src, ok := strings.CutPrefix(string(c.Profile), "gw-"); ok && src != "" {
			return []CellID{base, CellID(string(route.ProviderDatabricks) + "·" + src + "/" + string(GroupGateway) + "/" + string(c.Model))}
		}
	}
	return []CellID{base}
}

// Complete refuses a cell with any coordinate unset or malformed.
func (c Cell) Complete() error {
	pOK := c.Provider.Valid()
	profOK := c.Profile.Valid()
	hostOK := strings.TrimSpace(c.Host) != ""
	authOK := c.Auth.Valid()
	grpOK := c.Group == GroupServing || c.Group == GroupGateway
	modOK := c.Model.Valid()
	if pOK && profOK && hostOK && authOK && grpOK && modOK {
		return nil
	}
	return fieldChecks{
		"provider": !pOK, "profile": !profOK, "host": !hostOK,
		"auth": !authOK, "group": !grpOK, "model": !modOK,
	}.err("cell " + string(c.ID()))
}

type cellModelNorm struct {
	group Group
	model route.ModelID
}

type profileKey struct {
	provider route.ProviderID
	profile  route.ProfileID
	auth     AuthKind
}

// Complete refuses an input with no profile, no model, a repeated entry or an incomplete profile.
func (in MatrixInput) Complete() error {
	if in.Schema != MatrixSchema || len(in.Profiles) == 0 || len(in.Models) == 0 {
		return fmt.Errorf("matrix input: want schema %d, at least one profile and one model", MatrixSchema)
	}
	var stackNorms [16]cellModelNorm
	norms := stackNorms[:0]
	if len(in.Models) > len(stackNorms) {
		norms = make([]cellModelNorm, 0, len(in.Models))
	}
	for _, m := range in.Models {
		group := GroupServing
		if rest, ok := strings.CutPrefix(string(m), "system.ai."); ok {
			group, m = GroupGateway, route.ModelID(rest)
		}
		norms = append(norms, cellModelNorm{group: group, model: m})
	}
	if err := in.checkFirstProfileModels(norms); err != nil {
		return err
	}
	return in.checkOtherProfiles(norms[0])
}

func (in MatrixInput) checkFirstProfileModels(norms []cellModelNorm) error {
	p0 := in.Profiles[0]
	var seenMap map[cellModelNorm]struct{}
	if len(norms) > 16 {
		seenMap = make(map[cellModelNorm]struct{}, len(norms))
	}
	for j, nm := range norms {
		c := Cell{Provider: p0.Provider, Profile: p0.Profile, Host: p0.Host, Auth: p0.Auth, Group: nm.group, Model: nm.model}
		if err := c.Complete(); err != nil {
			return err
		}
		if seenMap != nil {
			if _, dup := seenMap[nm]; dup {
				return fmt.Errorf("matrix input: %s is listed twice", c.ID())
			}
			seenMap[nm] = struct{}{}
			continue
		}
		for k := range j {
			if norms[k] == nm {
				return fmt.Errorf("matrix input: %s is listed twice", c.ID())
			}
		}
	}
	return nil
}

func (in MatrixInput) checkOtherProfiles(first cellModelNorm) error {
	if len(in.Profiles) <= 1 {
		return nil
	}
	var seenMap map[profileKey]struct{}
	if len(in.Profiles) > 16 {
		seenMap = make(map[profileKey]struct{}, len(in.Profiles))
		p0 := in.Profiles[0]
		seenMap[profileKey{p0.Provider, p0.Profile, p0.Auth}] = struct{}{}
	}
	for i := 1; i < len(in.Profiles); i++ {
		p := in.Profiles[i]
		c := Cell{Provider: p.Provider, Profile: p.Profile, Host: p.Host, Auth: p.Auth, Group: first.group, Model: first.model}
		if err := c.Complete(); err != nil {
			return err
		}
		key := profileKey{p.Provider, p.Profile, p.Auth}
		if seenMap != nil {
			if _, dup := seenMap[key]; dup {
				return fmt.Errorf("matrix input: %s is listed twice", c.PrincipalID())
			}
			seenMap[key] = struct{}{}
			continue
		}
		for k := range i {
			if in.Profiles[k].Provider == p.Provider && in.Profiles[k].Profile == p.Profile && in.Profiles[k].Auth == p.Auth {
				return fmt.Errorf("matrix input: %s is listed twice", c.PrincipalID())
			}
		}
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
	statusOK := false
	switch c.Status {
	case CheckOK:
		statusOK = okCall && c.ErrorKind == ""
	case CheckFail:
		statusOK = !okCall && c.ErrorKind != ""
	case CheckUntested:
		statusOK = c.HTTPStatus == 0 && c.ErrorKind != ""
	}
	schemaOK := c.Schema == MatrixSchema
	servedOK := c.Served != ""
	wireOK := c.Wire.Valid()
	epOK := strings.TrimSpace(c.Endpoint) != ""
	atOK := !c.CheckedAt.IsZero()
	if schemaOK && servedOK && wireOK && epOK && atOK && statusOK {
		return nil
	}
	return fieldChecks{
		"schema": !schemaOK, "served": !servedOK, "wire": !wireOK,
		"endpoint": !epOK, "checked_at": !atOK, "status": !statusOK,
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
