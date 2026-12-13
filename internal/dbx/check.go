package dbx

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	provdbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/verb"
)

const checkUsage = "claude-code databricks check [-p|--profile P] [--full] [--all] [--refresh] [--no-discover]\n" +
	"       [--no-import] [--stream] [--config <path>] [--format text|json]"

type checkFlags struct {
	profile    string
	cfgPath    string
	vaultPath  string
	format     string
	full       bool
	all        bool
	noDiscover bool
	noImport   bool
	stream     bool
	refresh    bool
}

func parseCheckFlags(args []string, streams verb.IO) (checkFlags, int) {
	fs := flag.NewFlagSet("databricks check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var f checkFlags
	fs.StringVar(&f.profile, "profile", "", "profile to check (omit to check all workspaces)")
	fs.StringVar(&f.profile, "p", "", "shorthand for --profile")
	fs.StringVar(&f.cfgPath, "config", "", "Databricks config path for auto-import (default ~/.databrickscfg)")
	fs.BoolVar(&f.full, "full", false, "verify all workspace endpoints, not only catalog models")
	fs.BoolVar(&f.all, "all", false, "re-probe every model cell even when reach.db is fresh")
	fs.BoolVar(&f.noDiscover, "no-discover", false, "skip model reachability discovery (check auth and listings only)")
	fs.BoolVar(&f.noImport, "no-import", false, "skip automatic ~/.databrickscfg import and cleanup")
	fs.BoolVar(&f.stream, "stream", false, "stream per-cell discovery progress to stderr")
	fs.BoolVar(&f.refresh, "refresh", false, "bypass 5m listing cache and retry cooling-down OAuth")
	fs.StringVar(&f.vaultPath, "vault", "", "vault database path")
	fs.StringVar(&f.format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(checkUsage))
	if code != -1 {
		return f, code
	}
	if code := verb.CheckTextJSON(streams, "databricks check", pos, f.format); code != -1 {
		return f, code
	}
	return f, -1
}

func withDatabricksConfigEnv(cfgPath string) func() {
	if cfgPath == "" {
		return func() {}
	}
	prev, had := os.LookupEnv("DATABRICKS_CONFIG_FILE")
	_ = os.Setenv("DATABRICKS_CONFIG_FILE", cfgPath)
	return func() {
		if had {
			_ = os.Setenv("DATABRICKS_CONFIG_FILE", prev)
		} else {
			_ = os.Unsetenv("DATABRICKS_CONFIG_FILE")
		}
	}
}

func runDbxCheck(ctx context.Context, args []string, streams verb.IO) int {
	f, code := parseCheckFlags(args, streams)
	if code != -1 {
		return code
	}
	restoreCfg := withDatabricksConfigEnv(f.cfgPath)
	defer restoreCfg()
	reg, importRep, imported, err := loadCheckRegistry(ctx, f, streams.Err)
	if err != nil {
		return verb.FailRuntime(streams, "databricks check", err)
	}
	gateway.PurgeLegacyDatabricksState(ctx, reg)
	// One Acquirer for the check and discovery: discovery reuses the tokens the check just minted or read.
	acq := gateway.NewVaultAcquirer(f.vaultPath)
	opts := provdbx.CheckOptions{ForceRefresh: f.refresh || f.all}
	checks, err := ExecCheckWith(ctx, Env{Reg: reg}, f.profile, acq, opts)
	if err != nil {
		return verb.FailRuntime(streams, "databricks check", err)
	}
	disc, discRan := runDbxCheckDiscovery(ctx, f, acq, checks, streams.Err)
	return renderDbxCheckOutput(streams, f.format, importRep, imported, checks, disc, discRan)
}

// loadCheckRegistry runs the optional auto-import and releases the exclusive vault lock before any check opens it.
func loadCheckRegistry(
	ctx context.Context, f checkFlags, errW io.Writer,
) (*registry.Registry, provdbx.ImportReport, bool, error) {
	env, err := OpenEnv(ctx, f.vaultPath, false)
	if err != nil {
		return nil, provdbx.ImportReport{}, false, err
	}
	defer func() { env.Close() }()
	if f.noImport {
		return env.Reg, provdbx.ImportReport{}, false, nil
	}
	importRep, imported, err := maybeAutoImportDbx(ctx, &env, f.cfgPath, f.vaultPath)
	if err != nil && f.cfgPath != "" {
		return nil, provdbx.ImportReport{}, false, err
	}
	if err != nil {
		fmt.Fprintf(errW, "warning: databricks auto-import skipped: %v\n", err)
	}
	return env.Reg, importRep, imported, nil
}

func runDbxCheckDiscovery(
	ctx context.Context, f checkFlags, acq *auth.Acquirer, checks []provdbx.ProfileCheck, errW io.Writer,
) (gateway.DatabricksDiscoverReport, bool) {
	if f.noDiscover {
		return gateway.DatabricksDiscoverReport{}, false
	}
	allowed := healthyDbxPrincipals(checks)
	if len(allowed) == 0 {
		return gateway.DatabricksDiscoverReport{}, false
	}
	req := gateway.DatabricksDiscoverRequest{
		Acq: acq, VaultPath: f.vaultPath, Profile: route.ProfileID(f.profile), Full: f.full, All: f.all,
		AllowedPrincipals: allowed, ErrWriter: errW,
	}
	if verb.StreamEnabled(f.stream) {
		req.Progress = errW
	}
	rep, err := gateway.DiscoverDatabricks(ctx, req)
	if err != nil {
		fmt.Fprintf(errW, "warning: model discovery skipped: %v\n", err)
		return gateway.DatabricksDiscoverReport{}, false
	}
	return rep, true
}

func maybeAutoImportDbx(
	ctx context.Context, env *Env, explicitCfgPath, vaultPath string,
) (provdbx.ImportReport, bool, error) {
	if env == nil || env.Store == nil {
		return provdbx.ImportReport{}, false, nil
	}
	cfgPath := explicitCfgPath
	if cfgPath == "" {
		var err error
		cfgPath, err = auth.DatabricksConfigPath()
		if err != nil {
			return provdbx.ImportReport{}, false, nil
		}
	}
	if _, err := os.Stat(cfgPath); err != nil {
		if explicitCfgPath != "" {
			return provdbx.ImportReport{}, false, err
		}
		return provdbx.ImportReport{}, false, nil
	}
	cfg, err := auth.LoadDatabricksConfig(cfgPath)
	if err != nil {
		return provdbx.ImportReport{}, false, err
	}
	preview, err := provdbx.ImportAndSeal(ctx, cfg, env.Store, env.Reg, false)
	if err != nil || !needsDbxAutoImport(cfg, preview, env.Store, env.Reg) {
		return preview, false, err
	}
	if err := promoteEnvWritable(ctx, env, vaultPath); err != nil {
		return provdbx.ImportReport{}, false, err
	}
	applied, err := provdbx.ImportAndSeal(ctx, cfg, env.Store, env.Reg, true)
	if err != nil {
		return provdbx.ImportReport{}, false, err
	}
	gateway.ResetOverlayCache()
	if reg, regErr := gateway.LoadProviderRegistry(env.Store); regErr == nil {
		env.Reg = reg
	}
	if vaultPath == "" {
		_ = os.RemoveAll(filepath.Join(paths.StateDir(), "databricks"))
	}
	return applied, true, nil
}

func promoteEnvWritable(ctx context.Context, env *Env, vaultPath string) error {
	if env.writable {
		return nil
	}
	env.Close()
	rwEnv, err := OpenEnv(ctx, vaultPath, true)
	if err != nil {
		return err
	}
	*env = rwEnv
	return nil
}

func needsDbxAutoImport(
	cfg auth.DBXConfig, preview provdbx.ImportReport, store *vault.Store, reg *registry.Registry,
) bool {
	if len(preview.Workspaces) == 0 {
		return false
	}
	if reg == nil || len(reg.DatabricksProfiles()) == 0 ||
		len(preview.PurgedProfiles) > 0 || len(preview.PurgedSecrets) > 0 {
		return true
	}
	secrets := map[string]bool{}
	if store != nil {
		if names, err := store.ListSecrets(); err == nil {
			for _, n := range names {
				secrets[n] = true
			}
		}
	}
	for _, ws := range preview.Workspaces {
		if ws.Action == provdbx.ActionAdd || workspaceNeedsSync(cfg, ws, reg, secrets) {
			return true
		}
	}
	return false
}

func workspaceNeedsSync(
	cfg auth.DBXConfig, ws provdbx.ImportWorkspace, reg *registry.Registry, secrets map[string]bool,
) bool {
	_, existing, ok := reg.Profile(route.ProviderDatabricks, ws.Profile)
	if !ok || provdbx.WorkspaceHost(existing, auth.DBXSection{}) != ws.Host {
		return true
	}
	if ws.ClientID != "" {
		if existing.AuthSpec.M2M == nil || strings.TrimSpace(existing.AuthSpec.M2M.ClientID) != ws.ClientID {
			return true
		}
		if configHasSecret(cfg, ws.Sections, true) && missingVaultSecret(ws.Spec.AuthSpec.M2M.ClientSecretRef, secrets) {
			return true
		}
	}
	if ws.Spec.AuthSpec.PAT != nil {
		if existing.AuthSpec.PAT == nil ||
			(configHasSecret(cfg, ws.Sections, false) && missingVaultSecret(ws.Spec.AuthSpec.PAT.SecretRef, secrets)) {
			return true
		}
	}
	return false
}

func configHasSecret(cfg auth.DBXConfig, sections []string, m2m bool) bool {
	for _, name := range sections {
		sec, ok := cfg.Section(name)
		if !ok {
			continue
		}
		if m2m && strings.TrimSpace(sec.ClientSecret) != "" {
			return true
		}
		if !m2m && strings.TrimSpace(sec.Token) != "" {
			return true
		}
	}
	return false
}

func missingVaultSecret(secretRef string, secrets map[string]bool) bool {
	name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(secretRef), "@secret:"))
	return name != "" && !secrets[name]
}

func healthyDbxPrincipals(checks []provdbx.ProfileCheck) map[route.ProfileID]map[reach.AuthKind]bool {
	allowed := map[route.ProfileID]map[reach.AuthKind]bool{}
	for _, c := range checks {
		if c.Health != reach.HealthOK ||
			(len(c.Models) == 0 && len(c.GatewayModels) == 0 && c.ReadyEndpoints == 0 && c.GatewayReady == 0) {
			continue
		}
		lanes := allowed[c.Profile]
		if lanes == nil {
			lanes = map[reach.AuthKind]bool{}
			allowed[c.Profile] = lanes
		}
		if c.SP.Health == reach.HealthOK {
			lanes[reach.AuthM2M] = true
		}
		if c.UserOAuth.Health == reach.HealthOK {
			lanes[reach.AuthOAuth] = true
		}
		if c.Account.Auth.Health == reach.HealthOK && c.Account.Auth.Kind != "" {
			lanes[c.Account.Auth.Kind] = true
		}
	}
	return allowed
}

func renderDbxCheckOutput(
	streams verb.IO, format string, importRep provdbx.ImportReport, imported bool,
	checks []provdbx.ProfileCheck, disc gateway.DatabricksDiscoverReport, discRan bool,
) int {
	if format == "json" {
		data, err := provdbx.FormatCheckJSON(checks)
		if err != nil {
			return verb.FailRuntime(streams, "databricks check", err)
		}
		_, _ = streams.Out.Write(data)
		return verb.ExitOK
	}
	theme := ansi.ThemeFor(streams.Out)
	if imported {
		verb.WriteLine(streams.Out, theme.Dim(formatAutoImportNote(importRep)))
	}
	verb.WriteLine(streams.Out, provdbx.FormatCheckTableWithTheme(checks, theme))
	if discRan {
		renderDbxDiscoverNote(streams.Out, theme, disc)
	}
	return verb.ExitOK
}

func formatAutoImportNote(rep provdbx.ImportReport) string {
	names := make([]string, 0, len(rep.Workspaces))
	for _, ws := range rep.Workspaces {
		names = append(names, string(ws.Profile))
	}
	msg := fmt.Sprintf("imported %d workspace profile(s) (%s)", len(rep.Workspaces), strings.Join(names, ", "))
	if len(rep.PurgedProfiles) > 0 {
		msg += fmt.Sprintf("; purged %d legacy profile(s)", len(rep.PurgedProfiles))
	}
	if len(rep.PurgedSecrets) > 0 {
		msg += fmt.Sprintf("; purged %d duplicate secret(s)", len(rep.PurgedSecrets))
	}
	return msg
}

func renderDbxDiscoverNote(w io.Writer, theme ansi.Theme, disc gateway.DatabricksDiscoverReport) {
	if disc.Called > 0 {
		verb.WriteLine(w, disc.Summary)
		return
	}
	okCount := 0
	for _, r := range disc.Rows {
		if r.Status == reach.CheckOK {
			okCount++
		}
	}
	if disc.Skipped > 0 || okCount > 0 {
		verb.WriteLine(w, theme.Dim(fmt.Sprintf(
			"models: %d verified cells fresh (%d skipped; pass --all to re-probe, --full for all endpoints)",
			okCount, disc.Skipped,
		)))
	}
}
