package gateway

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/host"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	dbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/browser"
	"github.com/edotau/claude-code/internal/verb"
)

// NewDatabricksVerb returns the top-level "databricks" verb for profile listing, checks and sign-in.
func NewDatabricksVerb() verb.Verb {
	return verb.Verb{
		Name:    "databricks",
		Summary: "list, check and sign in to Databricks workspace profiles",
		Run:     runDatabricks,
	}
}

var dbxValueFlags = []string{"profile", "p", "format", "port", "vault", "config", "remote", "out", "auth", "native", "host"}

func runDatabricks(ctx context.Context, args []string, streams verb.IO) int {
	spec := dbxSpec()
	// A first word that is no subcommand is the model of a launch: `databricks claude-opus-5-5`.
	sub, _, help := verb.ExtractSubcommand(args, dbxValueFlags)
	if _, known := spec.Find(sub); sub != "" && sub != "help" && !help && !known {
		return runDbxLaunch(ctx, args, streams)
	}
	return verb.Dispatch(ctx, args, streams, spec)
}

func dbxSpec() verb.Spec {
	return verb.Spec{
		Name:       "databricks",
		Synopsis:   []string{"[MODEL] [flags] [-- claude args]", "<subcommand> [flags]", "<subcommand> -h"},
		ValueFlags: dbxValueFlags,
		Commands: []verb.Command{
			{Name: "api", Group: "WORKSPACE", Args: "/api/<path>", Summary: "GET a workspace /api/ path as JSON", Run: runDbxAPI},
			{Name: "check", Group: "AUTH", Summary: "probe credentials, serving and AI Gateway endpoints", Run: runDbxCheck},
			{Name: "credential", Group: "AUTH", Summary: "mint a Bearer JSON credential for a workspace host or profile", Run: runDbxCredential},
			{Name: "env", Group: "AUTH", Summary: "resolve or exec with in-memory DATABRICKS_HOST and DATABRICKS_TOKEN", Run: runDbxEnv},
			{Name: "login", Group: "AUTH", Summary: "sign in all workspaces (or --profile) with U2M OAuth + M2M", Run: runDbxLogin},
			{Name: "open-url", Group: "AUTH", Args: "<url>", Summary: "open an https sign-in URL in this machine's browser", Run: runDbxOpenURL},
			{Name: "token", Group: "AUTH", Summary: "fetch a token, print its fingerprint and expiry", Run: runDbxToken},
			{Name: "export", Group: "PROFILES", Summary: "write known profiles as .databrickscfg text", Run: runDbxExport},
			{Name: "import", Group: "PROFILES", Args: "[<file>]", Summary: "group and seal ~/.databrickscfg into 3 workspace profiles", Run: runDbxImport},
			{Name: "profiles", Group: "PROFILES", Summary: "list profiles from ~/.databrickscfg and the registry", Run: runDbxProfiles},
		},
		Flags:    launchFlagRows(true),
		Notes:    []string{"Bare, or with a MODEL, starts Claude Code on a Databricks profile."},
		Fallback: runDbxLaunch,
	}
}

// DbxEnv is the vault (nil when unavailable and optional) and provider registry a subcommand needs.
type DbxEnv struct {
	Store *vault.Store
	Reg   *registry.Registry
}

func OpenDbxEnv(ctx context.Context, vaultPath string, needVault bool) (DbxEnv, error) {
	store, err := OpenVaultStore(ctx, vaultPath)
	if err != nil {
		if needVault {
			return DbxEnv{}, fmt.Errorf("open vault: %w", err)
		}
		store = nil
	}
	reg, err := LoadProviderRegistry(store)
	if err != nil {
		if store != nil {
			_ = store.Close()
		}
		return DbxEnv{}, err
	}
	return DbxEnv{Store: store, Reg: reg}, nil
}

func (e DbxEnv) Close() {
	if e.Store != nil {
		_ = e.Store.Close()
	}
}

func dbxServedCache() *inventory.ServedCache {
	return inventory.NewServedCache(filepath.Join(paths.StateDir(), "providers", "served-cache.json"), 0)
}

// listedModels is a login's cached listing; nil when nothing is cached, which proves nothing about its models.
func listedModels(login string) []reach.ServedModel {
	listing, _, _ := dbxServedCache().Get(login, time.Now())
	return listing
}

func runDbxProfiles(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("databricks profiles", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfgPath := fs.String("config", "", "Databricks config path (default ~/.databrickscfg)")
	vaultPath := fs.String("vault", "", "vault database path")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code databricks profiles [--config <path>] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "databricks profiles", pos, *format); code != -1 {
		return code
	}
	env, err := OpenDbxEnv(ctx, *vaultPath, false)
	if err != nil {
		return verb.FailRuntime(streams, "databricks profiles", err)
	}
	defer env.Close()
	infos, err := dbx.ProfilesWith(*cfgPath, env.Reg)
	if err != nil {
		return verb.FailRuntime(streams, "databricks profiles", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"schema": 1, "profiles": verb.NonNilSlice(infos)})
	}
	verb.WriteLine(streams.Out, FormatDbxProfiles(infos, ansi.ThemeFor(streams.Out)))
	return verb.ExitOK
}

func FormatDbxProfiles(infos []dbx.ProfileInfo, theme ansi.Theme) string {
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
			p.Name, DbxOrDash(p.Host), DbxOrDash(string(p.Auth)), DbxOrDash(string(p.Billing)),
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

func DbxOrDash(s string) string {
	s = strings.TrimSpace(strings.TrimPrefix(s, "https://"))
	if s == "" {
		return "-"
	}
	return s
}

func runDbxCheck(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("databricks check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var profile string
	fs.StringVar(&profile, "profile", "", "profile to check (omit to check all accounts)")
	fs.StringVar(&profile, "p", "", "shorthand for --profile")
	vaultPath := fs.String("vault", "", "vault database path")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code databricks check [-p|--profile P] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "databricks check", pos, *format); code != -1 {
		return code
	}
	env, err := OpenDbxEnv(ctx, *vaultPath, false)
	if err != nil {
		return verb.FailRuntime(streams, "databricks check", err)
	}
	defer env.Close()
	checks, err := ExecDbxCheck(ctx, env, profile)
	if err != nil {
		return verb.FailRuntime(streams, "databricks check", err)
	}
	if *format == "json" {
		data, err := dbx.FormatCheckJSON(checks)
		if err != nil {
			return verb.FailRuntime(streams, "databricks check", err)
		}
		_, _ = streams.Out.Write(data)
		return verb.ExitOK
	}
	verb.WriteLine(streams.Out, dbx.FormatCheckTableWithTheme(checks, ansi.ThemeFor(streams.Out)))
	return verb.ExitOK
}

func ExecDbxCheck(ctx context.Context, env DbxEnv, profile string) ([]dbx.ProfileCheck, error) {
	acq := auth.NewAcquirer(env.Store, nil)
	cache := dbxServedCache()
	if profile == "" {
		return dbx.CheckAll(ctx, env.Reg, acq, cache)
	}
	prov, prof, err := dbx.ResolveProfile(env.Reg, route.ProfileID(profile))
	if err != nil {
		return nil, err
	}
	return []dbx.ProfileCheck{dbx.CheckProfile(ctx, prov, prof, acq, cache)}, nil
}

func runDbxLogin(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("databricks login", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts dbx.LoginOpts
	fs.StringVar(&opts.Profile, "profile", "", "profile to sign in (omit to sign in all workspaces)")
	fs.StringVar(&opts.Profile, "p", "", "shorthand for --profile")
	fs.BoolVar(&opts.User, "user", false, "force the user OAuth (PKCE) flow")
	fs.BoolVar(&opts.NoBrowser, "no-browser", false, "print the sign-in URL instead of opening a browser")
	fs.IntVar(&opts.Port, "port", 0, "local OAuth redirect port")
	paste := fs.Bool("paste", false, "also accept the redirected URL or code pasted on stdin")
	remote := fs.String("remote", "", "open the sign-in URL in this ssh host's browser (default: REMOTE_HOST)")
	vaultPath := fs.String("vault", "", "vault database path")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code databricks login [--profile P] [--user] [--port N] [--format text|json]\n"+
			"       [--no-browser | --paste | --remote HOST]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "databricks login", pos, *format); code != -1 {
		return code
	}
	if opts.Port < 0 || opts.Port > 65535 {
		fmt.Fprintf(streams.Err, "claude-code databricks login: invalid --port %d\n", opts.Port)
		return verb.ExitUsage
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	closeOpener := configureDbxLoginOpener(ctx, &opts, *paste, *remote, *vaultPath, streams)
	defer closeOpener()
	env, err := OpenDbxEnv(ctx, *vaultPath, true)
	if err != nil {
		return verb.FailRuntime(streams, "databricks login", err)
	}
	defer env.Close()
	results, err := dbx.LoginAll(ctx, env.Reg, auth.NewAcquirer(env.Store, nil), opts)
	if err != nil {
		return verb.FailRuntime(streams, "databricks login", err)
	}
	return renderDbxLoginResults(streams, results, *format)
}

func renderDbxLoginResults(streams verb.IO, results []dbx.LoginResult, format string) int {
	if format == "json" {
		data, err := dbx.FormatLoginResultsJSON(results)
		if err != nil {
			return verb.FailRuntime(streams, "databricks login", err)
		}
		_, _ = streams.Out.Write(data)
		return verb.ExitOK
	}
	for i, res := range results {
		if i > 0 {
			fmt.Fprintln(streams.Out)
		}
		renderOneDbxLogin(streams.Out, res)
	}
	return verb.ExitOK
}

func renderOneDbxLogin(w io.Writer, res dbx.LoginResult) {
	fmt.Fprintf(w, "signed in: %s (%s)  u2m: %s (%s)\n",
		res.Profile, DbxOrDash(res.Host), DbxOrDash(res.Identity), DbxOrDash(res.Source))
	if !res.ExpiresAt.IsZero() {
		fmt.Fprintf(w, "u2m expires: %s  fingerprint: %s\n",
			res.ExpiresAt.Local().Format("2006-01-02 15:04"), DbxOrDash(res.Fingerprint))
	} else if res.Fingerprint != "" {
		fmt.Fprintf(w, "u2m fingerprint: %s\n", res.Fingerprint)
	}
	if res.M2MStatus == "ok" {
		fmt.Fprintf(w, "m2m: ok (%s)  fingerprint: %s\n", res.M2MProfile, DbxOrDash(res.M2MFingerprint))
	}
}

// runDbxOpenURL opens an https sign-in URL in this machine's browser; it is what login --remote runs on the host.
func runDbxOpenURL(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("databricks open-url", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pos, code := verb.ParseFlags(fs, args, streams,
		verb.UsageLine("claude-code databricks open-url <https-url>"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "claude-code databricks open-url: want exactly one https URL")
		return verb.ExitUsage
	}
	if !strings.HasPrefix(strings.ToLower(pos[0]), "https://") {
		return verb.FailRuntime(streams, "databricks open-url", errors.New("only https:// URLs are opened"))
	}
	if err := browser.OpenURL(ctx, pos[0], ""); err != nil {
		return verb.FailRuntime(streams, "databricks open-url", err)
	}
	return verb.ExitOK
}

// dbxLoginPort is the callback port the browser will be sent to: the flag, else the vendor client's fixed port.
func dbxLoginPort(flagPort int) int {
	if flagPort > 0 {
		return flagPort
	}
	return auth.DatabricksCLIPort
}

// dbxExitAuth is the api verb's exit code for a 401 or 403 answer.
const dbxExitAuth = 3

func runDbxAPI(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("databricks api", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var profile string
	fs.StringVar(&profile, "profile", "", "Databricks profile (default: the only one)")
	fs.StringVar(&profile, "p", "", "shorthand for --profile")
	vaultPath := fs.String("vault", "", "vault database path")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine("claude-code databricks api /api/<path> [-p|--profile P]"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "claude-code databricks api: want exactly one /api/<path> argument")
		return verb.ExitUsage
	}
	if err := dbx.ValidateAPIPath(pos[0]); err != nil {
		fmt.Fprintf(streams.Err, "claude-code databricks api: %v\n", err)
		return verb.ExitUsage
	}
	env, err := OpenDbxEnv(ctx, *vaultPath, false)
	if err != nil {
		return verb.FailRuntime(streams, "databricks api", err)
	}
	defer env.Close()
	res, err := dbx.APIGet(ctx, env.Reg, auth.NewAcquirer(env.Store, nil), profile, pos[0])
	if err != nil {
		return verb.FailRuntime(streams, "databricks api", err)
	}
	if res.Status >= http.StatusOK && res.Status < http.StatusMultipleChoices {
		_, _ = streams.Out.Write(res.Body)
		return verb.ExitOK
	}
	fmt.Fprintf(streams.Err, "claude-code databricks api: HTTP %d\n", res.Status)
	if res.Status == http.StatusUnauthorized || res.Status == http.StatusForbidden {
		return dbxExitAuth
	}
	return verb.ExitRuntime
}

func runDbxToken(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("databricks token", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var profile string
	fs.StringVar(&profile, "profile", "", "Databricks profile (default: the only one)")
	fs.StringVar(&profile, "p", "", "shorthand for --profile")
	kind := fs.String("auth", "", "credential kind: oauth|m2m|pat (default: the profile's own)")
	doCopy := fs.Bool("copy", false, "put the token on the clipboard")
	vaultPath := fs.String("vault", "", "vault database path")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code databricks token [-p|--profile P] [--auth oauth|m2m|pat] [--copy] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "databricks token", pos, *format); code != -1 {
		return code
	}
	env, err := OpenDbxEnv(ctx, *vaultPath, false)
	if err != nil {
		return verb.FailRuntime(streams, "databricks token", err)
	}
	defer env.Close()
	rep, value, err := dbx.FetchToken(ctx, env.Reg, auth.NewAcquirer(env.Store, nil), profile, reach.AuthKind(*kind))
	if err != nil {
		return verb.FailRuntime(streams, "databricks token", err)
	}
	if *doCopy {
		if err := host.Copy(ctx, value); err != nil {
			return verb.FailRuntime(streams, "databricks token", err)
		}
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	fmt.Fprintf(streams.Out, "profile: %s (%s)  auth: %s\n", rep.Profile, DbxOrDash(rep.Host), rep.Auth)
	if !rep.ExpiresAt.IsZero() {
		fmt.Fprintf(streams.Out, "expires: %s\n", rep.ExpiresAt.Local().Format("2006-01-02 15:04"))
	}
	fmt.Fprintf(streams.Out, "fingerprint: %s  length: %d\n", rep.Fingerprint, rep.Length)
	if *doCopy {
		fmt.Fprintln(streams.Out, "copied to the clipboard")
	}
	return verb.ExitOK
}

func runDbxExport(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("databricks export", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfgPath := fs.String("config", "", "Databricks config path (default ~/.databrickscfg)")
	out := fs.String("out", "", "write to FILE (0600) instead of stdout")
	vaultPath := fs.String("vault", "", "vault database path")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine("claude-code databricks export [--out FILE] [--config <path>]"))
	if code != -1 {
		return code
	}
	if len(pos) > 0 {
		fmt.Fprintf(streams.Err, "claude-code databricks export: unexpected arguments %q\n", pos)
		return verb.ExitUsage
	}
	env, err := OpenDbxEnv(ctx, *vaultPath, false)
	if err != nil {
		return verb.FailRuntime(streams, "databricks export", err)
	}
	defer env.Close()
	infos, err := dbx.ProfilesWith(*cfgPath, env.Reg)
	if err != nil {
		return verb.FailRuntime(streams, "databricks export", err)
	}
	text := dbx.ExportConfig(infos)
	if *out == "" {
		_, _ = io.WriteString(streams.Out, text)
		return verb.ExitOK
	}
	if err := os.WriteFile(*out, []byte(text), 0o600); err != nil {
		return verb.FailRuntime(streams, "databricks export", err)
	}
	fmt.Fprintf(streams.Out, "wrote %d profiles to %s\n", len(infos), *out)
	return verb.ExitOK
}

func runDbxImport(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("databricks import", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	apply := fs.Bool("apply", false, "write the profiles and seal secrets (default: print the plan)")
	vaultPath := fs.String("vault", "", "vault database path")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code databricks import [<file>] [--apply] [--format text|json]"))
	if code != -1 {
		return code
	}
	if len(pos) > 1 {
		fmt.Fprintln(streams.Err, "claude-code databricks import: want at most one config file argument")
		return verb.ExitUsage
	}
	if *format != "text" && *format != "json" {
		fmt.Fprintf(streams.Err, "claude-code databricks import: invalid --format %q (want text|json)\n", *format)
		return verb.ExitUsage
	}
	cfgPath := ""
	if len(pos) == 1 {
		cfgPath = pos[0]
	} else {
		var err error
		cfgPath, err = auth.DatabricksConfigPath()
		if err != nil {
			return verb.FailRuntime(streams, "databricks import", err)
		}
	}
	if _, err := os.Stat(cfgPath); err != nil {
		return verb.FailRuntime(streams, "databricks import", err)
	}
	cfg, err := auth.LoadDatabricksConfig(cfgPath)
	if err != nil {
		return verb.FailRuntime(streams, "databricks import", err)
	}
	env, err := OpenDbxEnv(ctx, *vaultPath, *apply)
	if err != nil {
		return verb.FailRuntime(streams, "databricks import", err)
	}
	defer env.Close()
	rep, err := dbx.ImportAndSeal(ctx, cfg, env.Store, env.Reg, *apply)
	if err != nil {
		return verb.FailRuntime(streams, "databricks import", err)
	}
	return renderDbxImportReport(streams, rep, *format)
}

func renderDbxImportReport(streams verb.IO, rep dbx.ImportReport, format string) int {
	if format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	for _, ws := range rep.Workspaces {
		cid := ws.ClientID
		if cid == "" {
			cid = "-"
		}
		refs := strings.Join(ws.SecretRefs, ", ")
		if refs == "" {
			refs = "-"
		}
		fmt.Fprintf(streams.Out, "%-7s %-6s  %s  sections=%s  client_id=%s  secrets=[%s]\n",
			ws.Action, ws.Profile, DbxOrDash(ws.Host), strings.Join(ws.Sections, ","), cid, refs)
	}
	for _, sk := range rep.Skipped {
		note := ""
		if sk.Reason != "" {
			note = "  (" + sk.Reason + ")"
		}
		fmt.Fprintf(streams.Out, "%-7s %s  %s%s\n", sk.Action, sk.Name, DbxOrDash(sk.Host), note)
	}
	if len(rep.PurgedSecrets) > 0 {
		verbWord := "would purge"
		if rep.Applied {
			verbWord = "purged"
		}
		fmt.Fprintf(streams.Out, "%s %d duplicate secrets: %s\n", verbWord, len(rep.PurgedSecrets), strings.Join(rep.PurgedSecrets, ", "))
	}
	if rep.Applied {
		fmt.Fprintf(streams.Out, "sealed %d workspace profiles\n", len(rep.Workspaces))
	} else {
		fmt.Fprintf(streams.Out, "would configure %d workspace profiles; rerun with --apply to seal and write\n", len(rep.Workspaces))
	}
	return verb.ExitOK
}
