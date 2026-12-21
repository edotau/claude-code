package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/eval"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/verb"
)

func runCodingCollect(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("workflow eval coding collect", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts eval.CodingOptions
	fs.StringVar(&opts.Dir, "workdir", ".", "repository with historical regression commits")
	fs.StringVar(&opts.Out, "out", "", "required checkpoint/artifact directory")
	models := fs.String("models", "all-verified", "all-verified or comma-separated exact Databricks model IDs")
	runners := fs.String("runners", "pi,serve", "comma-separated pi,serve")
	cases := fs.String("cases", "script,cursor,index", "comma-separated script,cursor,index")
	fs.IntVar(&opts.Concurrency, "concurrency", 2, "maximum simultaneous calls (1 or 2)")
	fs.DurationVar(&opts.Timeout, "timeout", 60*time.Second, "per-call timeout including route preparation")
	fs.BoolVar(&opts.Repair, "repair", true, "allow one repair after behavioral/apply feedback")
	fs.BoolVar(&opts.Resume, "resume", false, "resume compatible checkpoints without repeating finished calls")
	fs.BoolVar(&opts.Tools, "tools", false, "enable real workspace file/edit/shell tools (coding-tools-v1)")
	format := fs.String("format", "text", "text or json")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "workflow eval coding collect", pos, *format); code != -1 {
		return code
	}
	if opts.Out == "" || opts.Concurrency < 1 || opts.Concurrency > 2 || opts.Timeout <= 0 {
		fmt.Fprintln(streams.Err, "collect requires --out, concurrency 1 or 2, and a positive timeout")
		return verb.ExitUsage
	}
	opts.Runners, opts.Cases = strings.Split(*runners, ","), strings.Split(*cases, ",")
	var err error
	opts.Models, err = codingModels(ctx, *models, opts.Out, opts.Resume)
	if err != nil {
		return verb.FailRuntime(streams, "coding model selection", err)
	}
	return executeCodingCollection(ctx, opts, *format, streams)
}

func executeCodingCollection(ctx context.Context, opts eval.CodingOptions, format string, streams verb.IO) int {
	var err error
	opts.Collector, err = codingBinaryHash()
	if err != nil {
		return verb.FailRuntime(streams, "coding collector identity", err)
	}
	reg, closeReg, err := agents.NewDriverRegistry()
	if err != nil {
		return verb.FailRuntime(streams, "coding drivers", errors.New("driver initialization failed"))
	}
	defer closeReg()
	opts.Run = func(ctx context.Context, req eval.CodingRequest) eval.CodingResponse {
		return dispatchCoding(ctx, reg, req)
	}
	report, err := eval.CollectCoding(ctx, opts)
	if err != nil {
		return verb.FailRuntime(streams, "coding collection", err)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, report)
	}
	report.Render(streams.Out)
	return verb.ExitOK
}

func codingModels(ctx context.Context, selection, out string, resume bool) ([]string, error) {
	if selection != "all-verified" {
		var models []string
		for _, v := range strings.Split(selection, ",") {
			id := route.ModelID(strings.TrimSpace(v)).Normalize()
			if !id.Valid() || id == "" {
				return nil, errors.New("models require exact plain model IDs")
			}
			if !slices.Contains(models, string(id)) {
				models = append(models, string(id))
			}
		}
		return models, nil
	}
	if resume {
		models, err := eval.CodingFrozenModels(out)
		if err == nil || !errors.Is(err, os.ErrNotExist) {
			return models, err
		}
	}
	in, err := gateway.LoadPickInput(ctx, "opencode", gateway.ResolveFlags{Provider: "databricks", Pool: "databricks"})
	if err != nil {
		return nil, errors.New("could not load verified Databricks inventory")
	}
	models := codingChatModels(in.Inventory)
	if len(models) == 0 {
		return nil, errors.New("no verified Databricks chat models; run gateway models --discover first")
	}
	return models, nil
}

func codingChatModels(inv reach.Inventory) []string {
	var models []string
	for _, e := range inv.Entries {
		if e.Provider != route.ProviderDatabricks || e.Surface != route.SurfaceServing ||
			!e.Verified || !gateway.ChatWireEligible(e.Provider, e.Wire) {
			continue
		}
		listed := inv.Served[e.Provider.Login(e.Profile)]
		nonchat := slices.ContainsFunc(listed, func(m reach.ServedModel) bool { return m.ID == e.Model && !m.Chat() })
		if !nonchat && !slices.Contains(models, string(e.Model)) {
			models = append(models, string(e.Model))
		}
	}
	slices.Sort(models)
	return models
}

func codingBinaryHash() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
