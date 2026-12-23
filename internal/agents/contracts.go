package agents

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/contract"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/verb"
)

const agentsContractsUsage = "claude-code agents contracts [--close <id>] [--summary TEXT] [--dir D] [--format text|json]"

// ContractsDir returns the default directory holding dispatch file-ownership contracts.
func ContractsDir() string { return filepath.Join(paths.StateDir(), "contracts") }

func openDispatchContract(
	run DispatchRun, id ids.DispatchID, hop route.Resolved,
) (*contract.Store, ids.ContractID, error) {
	if len(run.Owns) == 0 {
		return nil, "", nil
	}
	store, err := contract.NewStore(cmp.Or(strings.TrimSpace(run.ContractDir), ContractsDir()))
	if err != nil {
		return nil, "", err
	}
	cid := id.Contract()
	ag := contract.Contract{
		ID:    cid,
		Trace: subagents.Trace{Dispatch: id, Parent: run.parent, TaskKey: run.taskKey, Owner: run.Owner},
		Scope: contract.Scope{
			Unit: cmp.Or(run.taskKey, string(id)), Kind: contract.KindTask, Own: slices.Clone(run.Owns),
		},
		Owner:  contract.Party{Role: contract.RoleOwner, Route: hop, Tier: hop.Tier},
		Terms:  []contract.Term{contract.TermHandback},
		Limits: meter.BudgetSpec{Deadline: run.timeout},
	}
	if _, err := store.Open(ag); err != nil {
		return nil, "", err
	}
	if _, err := store.Start(cid); err != nil {
		return nil, "", err
	}
	return store, cid, nil
}

func settleDispatchContract(
	store *contract.Store, cid ids.ContractID, res dispatchexec.Result, runErr error,
) error {
	if store == nil || cid == "" {
		return nil
	}
	if runErr == nil && res.Completion.Status == status.DispatchOK {
		hb := subagents.Handback{Status: status.HandbackDone, Summary: textx.Truncate(res.Completion.Answer, 200)}
		if res.Completion.Handback != nil && res.Completion.Handback.Status.IsValid() {
			hb = *res.Completion.Handback
		}
		_, err := store.Verify(cid, hb, nil)
		return err
	}
	_, err := store.Fail(cid, contractFailReason(res, runErr))
	return err
}

// reportUnsettled names a contract whose final state was not saved, since its record still reads as working.
func reportUnsettled(cid ids.ContractID, err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "dispatch contract %s not settled: %v\n", cid, err)
	}
}

func contractFailReason(res dispatchexec.Result, runErr error) contract.FailReason {
	if errors.Is(runErr, context.Canceled) || res.Completion.Status == status.DispatchCanceled {
		return contract.FailCanceled
	}
	if errors.Is(runErr, context.DeadlineExceeded) {
		return contract.FailDeadline
	}
	return contract.FailTerm
}

func runAgentsContracts(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents contracts", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	closeID := fs.String("close", "", "owner-accept and close a verified contract ID")
	summary := fs.String("summary", "accepted by owner", "owner close summary")
	dir := fs.String("dir", ContractsDir(), "contracts directory")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(agentsContractsUsage))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "agents contracts", pos, *format); code != -1 {
		return code
	}
	if strings.TrimSpace(*closeID) != "" {
		return closeContractVerb(streams, *dir, ids.ContractID(strings.TrimSpace(*closeID)), *summary, *format)
	}
	return listContractsVerb(streams, *dir, *format)
}

func closeContractVerb(streams verb.IO, dir string, cid ids.ContractID, summary, format string) int {
	store, err := contract.NewStore(dir)
	if err != nil {
		return verb.FailRuntime(streams, "agents contracts", err)
	}
	c, err := store.Close(cid, subagents.Handback{Status: status.HandbackDone, Summary: summary})
	if err != nil {
		return verb.FailRuntime(streams, "agents contracts", err)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, c)
	}
	fmt.Fprintf(streams.Out, "closed %s (%s)\n", c.ID, c.State)
	return verb.ExitOK
}

func listContractsVerb(streams verb.IO, dir, format string) int {
	list, err := ListContracts(dir)
	if err != nil {
		return verb.FailRuntime(streams, "agents contracts", err)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, verb.NonNilSlice(list))
	}
	if len(list) == 0 {
		fmt.Fprintln(streams.Out, "no contracts recorded")
		return verb.ExitOK
	}
	for _, c := range list {
		fmt.Fprintln(streams.Out, textx.Truncate(fmt.Sprintf("%-28s %-10s %s", c.ID, c.State, strings.Join(c.Scope.Own, ",")), 80))
	}
	return verb.ExitOK
}

// ListContracts loads every contract record in dir in sorted order; a missing directory yields nil, nil.
func ListContracts(dir string) ([]contract.Contract, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	store, err := contract.NewStore(dir)
	if err != nil {
		return nil, err
	}
	var out []contract.Contract
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		cid := ids.ContractID(strings.TrimSuffix(e.Name(), ".json"))
		if c, err := store.Get(cid); err == nil {
			out = append(out, c)
		}
	}
	return out, nil
}
