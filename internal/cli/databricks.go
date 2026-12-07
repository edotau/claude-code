package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	dbx "github.com/edotau/claude-code/internal/ops/databricks"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/store/vault"
)

// NewDatabricksVerb returns the top-level "databricks" verb for profile listing, checks and sign-in.
func NewDatabricksVerb() Verb {
	return Verb{
		Name:    "databricks",
		Summary: "list, check and sign in to Databricks workspace profiles",
		Run:     runDatabricks,
	}
}

var dbxValueFlags = []string{"profile", "p", "format", "port", "vault", "config", "remote", "out", "auth"}

func runDatabricks(ctx context.Context, args []string, streams IO) int {
	spec := dbxSpec()
	// A first word that is no subcommand is the model of a launch: `databricks claude-opus-5-5`.
	sub, _, help := extractSubcommand(args, dbxValueFlags)
	if _, known := spec.find(sub); sub != "" && sub != "help" && !help && !known {
		return runDbxLaunch(ctx, args, streams)
	}
	return dispatchSubVerb(ctx, args, streams, spec)
}

func dbxSpec() subVerbSpec {
	return subVerbSpec{
		name:       "databricks",
		synopsis:   []string{"[MODEL] [flags] [-- claude args]", "<subcommand> [flags]", "<subcommand> -h"},
		valueFlags: dbxValueFlags,
		commands: []command{
			{name: "api", group: "WORKSPACE", args: "/api/<path>", summary: "GET a workspace /api/ path as JSON", run: runDbxAPI},
			{name: "check", group: "AUTH", summary: "probe credentials and serving endpoints", run: runDbxCheck},
			{name: "login", group: "AUTH", summary: "sign in: user OAuth or service-principal check", run: runDbxLogin},
			{name: "open-url", group: "AUTH", args: "<url>", summary: "open an https sign-in URL in this machine's browser", run: runDbxOpenURL},
			{name: "token", group: "AUTH", summary: "fetch a token, print its fingerprint and expiry", run: runDbxToken},
			{name: "export", group: "PROFILES", summary: "write known profiles as .databrickscfg text", run: runDbxExport},
			{name: "import", group: "PROFILES", args: "<file>", summary: "add the profiles of a .databrickscfg file", run: runDbxImport},
			{name: "profiles", group: "PROFILES", summary: "list profiles from ~/.databrickscfg and the registry", run: runDbxProfiles},
		},
		flags:    launchFlagRows(true),
		notes:    []string{"Bare, or with a MODEL, starts Claude Code on a Databricks profile."},
		fallback: runDbxLaunch,
	}
}

// dbxEnv is the vault (nil when unavailable and optional) and provider registry a subcommand needs.
type dbxEnv struct {
	store *vault.Store
	reg   *registry.Registry
}

func openDbxEnv(ctx context.Context, vaultPath string, needVault bool) (dbxEnv, error) {
	store, err := openVaultStore(ctx, vaultPath)
	if err != nil {
		if needVault {
			return dbxEnv{}, fmt.Errorf("open vault: %w", err)
		}
		store = nil
	}
	reg, err := loadProviderRegistry(store)
	if err != nil {
		if store != nil {
			_ = store.Close()
		}
		return dbxEnv{}, err
	}
	return dbxEnv{store: store, reg: reg}, nil
}

func (e dbxEnv) close() {
	if e.store != nil {
		_ = e.store.Close()
	}
}

func dbxServedCache() *inventory.ServedCache {
	return inventory.NewServedCache(filepath.Join(paths.StateDir(), "providers", "served-cache.json"), 0)
}

// servedAsIs is true when a login lists model under its own id and not under mapped: a workspace's own endpoint.
func servedAsIs(login string, model, mapped route.ModelID) bool {
	listing, ok, _ := dbxServedCache().Get(login, time.Now())
	if !ok {
		return false
	}
	asIs := false
	for _, m := range listing {
		if m.ID == mapped {
			return false
		}
		asIs = asIs || m.ID == model
	}
	return asIs
}

func runDbxProfiles(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("databricks profiles", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfgPath := fs.String("config", "", "Databricks config path (default ~/.databrickscfg)")
	vaultPath := fs.String("vault", "", "vault database path")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(
		"claude-code databricks profiles [--config <path>] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "databricks profiles", pos, *format); code != -1 {
		return code
	}
	env, err := openDbxEnv(ctx, *vaultPath, false)
	if err != nil {
		return failRuntime(streams, "databricks profiles", err)
	}
	defer env.close()
	infos, err := dbx.ProfilesWith(*cfgPath, env.reg)
	if err != nil {
		return failRuntime(streams, "databricks profiles", err)
	}
	if *format == "json" {
		return writeJSONExit(streams, map[string]any{"schema": 1, "profiles": nonNilSlice(infos)})
	}
	writeLine(streams.Out, formatDbxProfiles(infos, ansi.ThemeFor(streams.Out)))
	return ExitOK
}

func formatDbxProfiles(infos []dbx.ProfileInfo, theme ansi.Theme) string {
	if len(infos) == 0 {
		return "no Databricks profiles (add one to ~/.databrickscfg)"
	}
	rows := make([][]string, 0, len(infos))
	for _, p := range infos {
		state := "on"
		if p.Disabled {
			state = "off"
		}
		rows = append(rows, []string{
			p.Name, dbxOrDash(p.Host), dbxOrDash(string(p.Auth)), dbxOrDash(string(p.Billing)),
			dbxProfileSource(p), state,
		})
	}
	tbl := ansi.Table{
		Columns:  []string{"PROFILE", "HOST", "AUTH", "BILLING", "SOURCE", "STATE"},
		Rows:     rows,
		MaxWidth: 80,
		Keep:     []int{0},
		Theme:    theme,
	}
	return tbl.Render()
}

func dbxProfileSource(p dbx.ProfileInfo) string {
	switch {
	case p.InConfig && p.InRegistry:
		return "both"
	case p.InRegistry:
		return "registry"
	}
	return "config"
}

func dbxOrDash(s string) string {
	s = strings.TrimSpace(strings.TrimPrefix(s, "https://"))
	if s == "" {
		return "-"
	}
	return s
}

func runDbxCheck(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("databricks check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var profile string
	fs.StringVar(&profile, "profile", "", "check only this profile")
	fs.StringVar(&profile, "p", "", "shorthand for --profile")
	all := fs.Bool("all", false, "check every configured profile (default)")
	vaultPath := fs.String("vault", "", "vault database path")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(
		"claude-code databricks check [-p|--profile P | --all] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "databricks check", pos, *format); code != -1 {
		return code
	}
	if *all && profile != "" {
		fmt.Fprintln(streams.Err, "claude-code databricks check: --profile and --all are mutually exclusive")
		return ExitUsage
	}
	env, err := openDbxEnv(ctx, *vaultPath, false)
	if err != nil {
		return failRuntime(streams, "databricks check", err)
	}
	defer env.close()
	checks, err := execDbxCheck(ctx, env, profile)
	if err != nil {
		return failRuntime(streams, "databricks check", err)
	}
	if *format == "json" {
		data, err := dbx.FormatCheckJSON(checks)
		if err != nil {
			return failRuntime(streams, "databricks check", err)
		}
		_, _ = streams.Out.Write(data)
		return ExitOK
	}
	writeLine(streams.Out, dbx.FormatCheckTableWithTheme(checks, ansi.ThemeFor(streams.Out)))
	return ExitOK
}

func execDbxCheck(ctx context.Context, env dbxEnv, profile string) ([]dbx.ProfileCheck, error) {
	acq := auth.NewAcquirer(env.store, nil)
	cache := dbxServedCache()
	if profile == "" {
		return dbx.CheckAll(ctx, env.reg, acq, cache)
	}
	prov, prof, err := dbx.ResolveProfile(env.reg, route.ProfileID(profile))
	if err != nil {
		return nil, err
	}
	return []dbx.ProfileCheck{dbx.CheckProfile(ctx, prov, prof, acq, cache)}, nil
}

func runDbxLogin(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("databricks login", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts dbx.LoginOpts
	fs.StringVar(&opts.Profile, "profile", "", "profile to sign in (required when several exist)")
	fs.StringVar(&opts.Profile, "p", "", "shorthand for --profile")
	fs.BoolVar(&opts.User, "user", false, "force the user OAuth (PKCE) flow")
	fs.BoolVar(&opts.NoBrowser, "no-browser", false, "print the sign-in URL instead of opening a browser")
	fs.IntVar(&opts.Port, "port", 0, "local OAuth redirect port")
	paste := fs.Bool("paste", false, "also accept the redirected URL or code pasted on stdin")
	remote := fs.String("remote", "", "open the sign-in URL in this ssh host's browser (default: REMOTE_HOST)")
	vaultPath := fs.String("vault", "", "vault database path")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(
		"claude-code databricks login [--profile P] [--user] [--port N] [--format text|json]\n"+
			"       [--no-browser | --paste | --remote HOST]"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "databricks login", pos, *format); code != -1 {
		return code
	}
	if opts.Port < 0 || opts.Port > 65535 {
		fmt.Fprintf(streams.Err, "claude-code databricks login: invalid --port %d\n", opts.Port)
		return ExitUsage
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	host := loginRemote(ctx, *remote, opts.NoBrowser || *paste, *vaultPath)
	mode := dbxLoginMode{noBrowser: opts.NoBrowser, paste: *paste, remote: host, port: dbxLoginPort(opts.Port)}
	if opts.OpenURL = mode.opener(ctx, streams); opts.OpenURL != nil {
		opts.Port = mode.port
	}
	if *paste {
		opts.Paste = streams.In
	}
	env, err := openDbxEnv(ctx, *vaultPath, true)
	if err != nil {
		return failRuntime(streams, "databricks login", err)
	}
	defer env.close()
	res, err := dbx.Login(ctx, env.reg, auth.NewAcquirer(env.store, nil), opts)
	if err != nil {
		return failRuntime(streams, "databricks login", err)
	}
	return renderDbxLogin(streams, res, *format)
}

func renderDbxLogin(streams IO, res dbx.LoginResult, format string) int {
	if format == "json" {
		data, err := dbx.FormatLoginJSON(res)
		if err != nil {
			return failRuntime(streams, "databricks login", err)
		}
		_, _ = streams.Out.Write(data)
		return ExitOK
	}
	fmt.Fprintf(streams.Out, "signed in: %s (%s)  auth: %s\n", res.Profile, dbxOrDash(res.Host), res.Auth)
	fmt.Fprintf(streams.Out, "identity: %s  source: %s\n", dbxOrDash(res.Identity), dbxOrDash(res.Source))
	if !res.ExpiresAt.IsZero() {
		fmt.Fprintf(streams.Out, "expires: %s\n", res.ExpiresAt.Local().Format("2006-01-02 15:04"))
	}
	if res.Fingerprint != "" {
		fmt.Fprintf(streams.Out, "fingerprint: %s\n", res.Fingerprint)
	}
	return ExitOK
}
