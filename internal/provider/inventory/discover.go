package inventory

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

// hostCalls caps in-flight calls per workspace host; the owner measured rate limits near ten on one workspace.
const hostCalls = 2

// newestPerLine is how many versions of one model line discovery keeps.
const newestPerLine = 2

// CallResult is what one real call to a cell returned.
type CallResult struct {
	Served     route.ModelID
	Wire       route.Wire
	Endpoint   string
	HTTPStatus int
	ErrorKind  string
	Untested   bool
}

// Caller makes one real call for a cell; the proxy wiring supplies the implementation. Every result names the served
// id, wire and endpoint it targeted, also for a failed or untested call; an error means the target itself could not
// be worked out, which stops discovery rather than storing a guessed row.
type Caller interface {
	Call(ctx context.Context, cell reach.Cell) (CallResult, error)
}

// discovery is one run's shared state: the first error stops every other call.
type discovery struct {
	mu     sync.Mutex
	first  error
	cancel context.CancelFunc
	put    func(reach.Check) error
}

// fail records the first error and cancels the calls still waiting or in flight.
func (d *discovery) fail(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.first == nil && err != nil {
		d.first = err
		d.cancel()
	}
}

// store hands one complete row to put, one at a time; an incomplete row stops the run instead of being stored.
func (d *discovery) store(c reach.Check) {
	if err := c.Complete(); err != nil {
		d.fail(err)
		return
	}
	d.mu.Lock()
	var err error
	if d.first == nil {
		err = d.put(c)
	}
	d.mu.Unlock()
	d.fail(err)
}

// Options shapes one run: AllVersions keeps every model id of the input, otherwise the newest two per line; Skip,
// when set, names the cells whose stored row stays as it is; OnStart receives the exact count of cells to probe.
type Options struct {
	AllVersions bool
	Skip        func(reach.Cell) bool
	OnStart     func(total int)
}

// Discover calls the cells of the input and hands each complete Check to put; Options picks versions and skips.
func Discover(ctx context.Context, in reach.MatrixInput, call Caller, opt Options, put func(reach.Check) error) error {
	cells := selectDiscoverCells(in, opt)
	if opt.OnStart != nil {
		opt.OnStart(len(cells))
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	run := &discovery{cancel: cancel, put: put}
	sems := map[string]chan struct{}{}
	var wg sync.WaitGroup
	for _, cell := range cells {
		if sems[cell.Host] == nil {
			sems[cell.Host] = make(chan struct{}, hostCalls)
		}
		wg.Add(1)
		go func(cell reach.Cell, sem chan struct{}) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			res, err := call.Call(ctx, cell)
			switch {
			case ctx.Err() != nil:
			case err != nil:
				run.fail(fmt.Errorf("discover %s: %w", cell.ID(), err))
			default:
				run.store(buildCheck(cell, res))
			}
		}(cell, sems[cell.Host])
	}
	wg.Wait()
	if run.first != nil {
		return run.first
	}
	return ctx.Err()
}

func selectDiscoverCells(in reach.MatrixInput, opt Options) []reach.Cell {
	if !opt.AllVersions {
		in.Models = KeepNewest(in.Models, newestPerLine)
	}
	var cells []reach.Cell
	for _, cell := range in.Cells() {
		if opt.Skip != nil && opt.Skip(cell) {
			continue
		}
		cells = append(cells, cell)
	}
	return cells
}

// buildCheck turns one call outcome into a row; no field is filled in for the caller, so an incomplete result fails
// Check.Complete and stops the run.
func buildCheck(cell reach.Cell, res CallResult) reach.Check {
	chk := reach.Check{
		Schema: reach.MatrixSchema, Cell: cell, Served: res.Served, Wire: res.Wire, Endpoint: res.Endpoint,
		HTTPStatus: res.HTTPStatus, ErrorKind: res.ErrorKind, CheckedAt: time.Now().UTC(),
	}
	switch {
	case res.Untested:
		chk.Status, chk.HTTPStatus = reach.CheckUntested, 0
	case res.HTTPStatus >= 200 && res.HTTPStatus < 300:
		chk.Status, chk.ErrorKind = reach.CheckOK, ""
	default:
		chk.Status = reach.CheckFail
		if chk.ErrorKind == "" && res.HTTPStatus != 0 {
			chk.ErrorKind = fmt.Sprintf("http_%d", res.HTTPStatus)
		}
	}
	return chk
}

// modelLine is one id split into its line (version removed) and numeric version.
type modelLine struct {
	id      route.ModelID
	line    string
	version []int
}

// splitModel takes the first run of dash-separated numbers as the version; an id with none is its own line.
func splitModel(id route.ModelID) modelLine {
	parts := strings.Split(string(id), "-")
	start, end := -1, -1
	var ver []int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			if start >= 0 {
				break
			}
			continue
		}
		if start < 0 {
			start = i
		}
		end = i + 1
		ver = append(ver, n)
	}
	if start < 0 {
		return modelLine{id: id, line: string(id)}
	}
	rest := append(slices.Clone(parts[:start]), parts[end:]...)
	return modelLine{id: id, line: strings.Join(rest, "-"), version: ver}
}

// KeepNewest keeps at most perLine of the newest versions of each model line, in the input order.
func KeepNewest(ids []route.ModelID, perLine int) []route.ModelID {
	groups := map[string][]modelLine{}
	for _, id := range ids {
		m := splitModel(id)
		groups[m.line] = append(groups[m.line], m)
	}
	keep := map[route.ModelID]bool{}
	for _, g := range groups {
		slices.SortStableFunc(g, func(a, b modelLine) int { return slices.Compare(b.version, a.version) })
		for _, m := range g[:min(perLine, len(g))] {
			keep[m.id] = true
		}
	}
	out := make([]route.ModelID, 0, len(keep))
	for _, id := range ids {
		if keep[id] {
			out = append(out, id)
			delete(keep, id)
		}
	}
	return out
}
