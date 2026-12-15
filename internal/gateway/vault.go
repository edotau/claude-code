package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/observe/price"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/store/ledger"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/toolset"
	"github.com/edotau/claude-code/internal/verb"
)

// NewVaultVerb returns the top-level "vault" verb for managing sealed secrets, env, and JSON overlays.
func NewVaultVerb() verb.Verb {
	return verb.Verb{
		Name:    "vault",
		Summary: "manage sealed secrets, environment values, and JSON overlays",
		Run:     runVault,
	}
}

var vaultValueFlags = []string{"vault", "format", "from", "names", "to"}

func runVault(ctx context.Context, args []string, streams verb.IO) int {
	return verb.Dispatch(ctx, args, streams, vaultSpec())
}

func vaultSpec() verb.Spec {
	return verb.Spec{
		Name:       "vault",
		Synopsis:   []string{"[<subcommand>] [flags] [args]", "<subcommand> -h"},
		ValueFlags: vaultValueFlags,
		Commands: []verb.Command{
			{Name: "get", Group: "ENTRIES", Summary: "read a secret or --env value", Run: runVaultGet},
			{Name: "ls", Group: "ENTRIES", Summary: "list secrets, env, overlay and backups; the default", Run: runVaultLS},
			{Name: "rm", Group: "ENTRIES", Summary: "remove a secret or --env value", Run: runVaultRM},
			{Name: "set", Group: "ENTRIES", Summary: "seal a secret or set an --env value", Run: runVaultSet},
			{Name: "init", Group: "KEYS", Summary: "initialize the vault database and root key", Run: runVaultInit},
			{Name: "rotate-key", Group: "KEYS", Summary: "mint a new key generation and re-seal all secrets", Run: runVaultRotateKey},
			{Name: "rotate-secret", Group: "KEYS", Summary: "replace one secret's value", Run: runVaultRotateSecret},
			{Name: "overlay", Group: "OVERLAYS", Summary: "get, set or remove a named JSON overlay", Run: runVaultOverlay},
			{Name: "export", Group: "TRANSFER", Summary: "write entries to a new vault database that import accepts", Run: runVaultExport},
			{Name: "import", Group: "TRANSFER", Summary: "copy entries from another vault database", Run: runVaultImport},
			{Name: "pull", Group: "TRANSFER", Summary: "fetch named entries from another tailnet machine's vault", Run: runVaultPull},
			{Name: "push", Group: "TRANSFER", Summary: "seal named entries in other tailnet machines' vaults", Run: runVaultPush},
		},
		// Bare vault (or flags only, e.g. --format json) lists every bucket, as the old harness did.
		Fallback: runVaultLS,
	}
}

func DefaultVaultPath(flagPath string) string {
	if flagPath != "" {
		return flagPath
	}
	return paths.VaultPath()
}

func bindVaultFlag(fs *flag.FlagSet, dst *string, usage string) {
	fs.StringVar(dst, "vault", "", usage)
}

func OpenVaultStore(ctx context.Context, flagPath string) (*vault.Store, error) {
	return vault.Open(ctx, vault.Options{
		Path: DefaultVaultPath(flagPath), Timeout: vaultLockTimeout, KeyProvider: gatewayKeyProvider(flagPath),
	})
}

// OpenVaultReadOnly takes a shared file lock so concurrent dispatch planners never block each other on vault reads.
func OpenVaultReadOnly(ctx context.Context, flagPath string) (*vault.Store, error) {
	return vault.OpenReadOnly(ctx, vault.Options{
		Path: DefaultVaultPath(flagPath), Timeout: vaultLockTimeout, KeyProvider: gatewayKeyProvider(flagPath),
	})
}

func runVaultInit(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("vault init", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath, format string
	bindVaultFlag(fs, &dbPath, "vault database path")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "usage: claude-code vault init [--vault <db>] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code vault init: unexpected arguments or invalid --format")
		return verb.ExitUsage
	}
	store, minted, source, err := vault.Init(ctx, vault.Options{
		Path: DefaultVaultPath(dbPath), KeyProvider: gatewayKeyProvider(dbPath),
	})
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault init: %v\n", err)
		return verb.ExitRuntime
	}
	defer func() { _ = store.Close() }()
	defer clear(minted)
	return renderVaultInit(streams, store.Meta(), source, minted, format)
}

func renderVaultInit(streams verb.IO, meta vault.Meta, source vault.KeySource, minted []byte, format string) int {
	if format == "json" {
		out := map[string]any{
			"vault_id":   meta.VaultID,
			"kid":        meta.KID,
			"key_source": string(source),
		}
		return verb.WriteJSONExit(streams, out)
	}
	fmt.Fprintf(streams.Out, "vault_id:   %s\n", meta.VaultID)
	fmt.Fprintf(streams.Out, "kid:        %s\n", meta.KID)
	fmt.Fprintf(streams.Out, "key_source: %s\n", source)
	if source == vault.KeyGenerated && len(minted) > 0 {
		encoded := base64.StdEncoding.EncodeToString(minted)
		if err := textx.PrintSecrets(streams.Out, "key", encoded); err != nil {
			fmt.Fprintf(streams.Err, "claude-code vault init: %v\n", err)
			return verb.ExitRuntime
		}
	}
	return verb.ExitOK
}

func runVaultSet(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("vault set", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath string
	var envBucket bool
	bindVaultFlag(fs, &dbPath, "vault database path")
	fs.BoolVar(&envBucket, "env", false, "store in non-secret env bucket")

	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "usage: claude-code vault set <NAME> [VALUE] [--env] [--vault <db>]")
	})
	if code != -1 {
		return code
	}
	if len(pos) < 1 || len(pos) > 2 {
		fmt.Fprintln(streams.Err, "claude-code vault set: require <NAME> [VALUE]")
		return verb.ExitUsage
	}
	val, err := resolveSecretArg(pos, streams)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault set: %v\n", err)
		return verb.ExitRuntime
	}
	return execVaultSet(ctx, dbPath, pos[0], val, envBucket, streams)
}

// resolveSecretArg takes the VALUE argument, else a hidden one-line prompt on a terminal, else stdin to EOF.
func resolveSecretArg(pos []string, streams verb.IO) (string, error) {
	f, ok := streams.In.(*os.File)
	if len(pos) == 2 || !ok || !textx.IsTerminal(f.Fd()) {
		return resolveValueArg(pos, streams.In)
	}
	val, err := textx.ReadSecretLine(f, streams.Err, fmt.Sprintf("value for %s (input hidden): ", pos[0]))
	if err != nil {
		return "", err
	}
	if val == "" {
		return "", errors.New("no value entered")
	}
	return val, nil
}

func resolveValueArg(pos []string, in io.Reader) (string, error) {
	if len(pos) == 2 {
		return pos[1], nil
	}
	raw, err := io.ReadAll(in)
	if err != nil {
		return "", fmt.Errorf("read stdin: %w", err)
	}
	return strings.TrimRight(string(raw), "\r\n"), nil
}

func execVaultSet(ctx context.Context, dbPath, name, val string, envBucket bool, streams verb.IO) int {
	if !envBucket {
		if err := setVaultSecret(ctx, dbPath, name, val); err != nil {
			fmt.Fprintf(streams.Err, "claude-code vault set: %v\n", err)
			return verb.ExitRuntime
		}
		fmt.Fprintf(streams.Out, "set secret %s\n", name)
		return verb.ExitOK
	}
	store, err := OpenVaultStore(ctx, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault set: %v\n", err)
		return verb.ExitRuntime
	}
	defer func() { _ = store.Close() }()
	if err := store.SetEnv(name, val); err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault set: %v\n", err)
		return verb.ExitRuntime
	}
	fmt.Fprintf(streams.Out, "set env %s\n", name)
	return verb.ExitOK
}

func runVaultGet(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("vault get", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath string
	var envBucket, export bool
	bindVaultFlag(fs, &dbPath, "vault database path")
	fs.BoolVar(&envBucket, "env", false, "read from non-secret env bucket")
	fs.BoolVar(&export, "export", false, "print NAME=value for a program to read; the value is shown even off a terminal")

	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "usage: claude-code vault get <NAME> [--env] [--export] [--vault <db>]")
	})
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "claude-code vault get: require <NAME>")
		return verb.ExitUsage
	}
	return execVaultGet(ctx, dbPath, pos[0], envBucket, export, streams)
}

func execVaultGet(ctx context.Context, dbPath, name string, envBucket, export bool, streams verb.IO) int {
	store, err := OpenVaultStore(ctx, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault get: %v\n", err)
		return verb.ExitRuntime
	}
	defer func() { _ = store.Close() }()

	if envBucket {
		val, ok, err := store.GetEnv(name)
		if err != nil {
			fmt.Fprintf(streams.Err, "claude-code vault get: %v\n", err)
			return verb.ExitRuntime
		}
		if !ok {
			fmt.Fprintf(streams.Err, "claude-code vault get: env %q: %v\n", name, vault.ErrNotFound)
			return verb.ExitRuntime
		}
		fmt.Fprintln(streams.Out, val)
		return verb.ExitOK
	}
	val, err := store.GetSecret(ctx, name)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault get: %v\n", err)
		return verb.ExitRuntime
	}
	if export { // owner exception to R14 (2026-12-08): a program such as the VS Code task board reads its token this way
		fmt.Fprintf(streams.Out, "%s=%s\n", name, val)
		return verb.ExitOK
	}
	if err := textx.PrintSecrets(streams.Out, "", val); err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault get: %v\n", err)
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

func runVaultRM(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("vault rm", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath string
	var envBucket bool
	bindVaultFlag(fs, &dbPath, "vault database path")
	fs.BoolVar(&envBucket, "env", false, "remove from non-secret env bucket")

	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "usage: claude-code vault rm <NAME> [--env] [--vault <db>]")
	})
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "claude-code vault rm: require <NAME>")
		return verb.ExitUsage
	}
	store, err := OpenVaultStore(ctx, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault rm: %v\n", err)
		return verb.ExitRuntime
	}
	defer func() { _ = store.Close() }()

	if envBucket {
		err = store.DeleteEnv(pos[0])
	} else {
		err = store.DeleteSecret(ctx, pos[0])
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault rm: %v\n", err)
		return verb.ExitRuntime
	}
	fmt.Fprintf(streams.Out, "removed %s\n", pos[0])
	return verb.ExitOK
}

func runVaultLS(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("vault ls", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath, format string
	bindVaultFlag(fs, &dbPath, "vault database path")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "usage: claude-code vault ls [secrets|env|overlay|backups] [--vault <db>] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	bucket := ""
	if len(pos) == 1 {
		bucket = pos[0]
	}
	if len(pos) > 1 || (format != "text" && format != "json") || !validVaultBucket(bucket) {
		fmt.Fprintln(streams.Err, "claude-code vault ls: invalid bucket or --format (want secrets|env|overlay|backups)")
		return verb.ExitUsage
	}
	store, err := OpenVaultStore(ctx, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault ls: %v\n", err)
		return verb.ExitRuntime
	}
	defer func() { _ = store.Close() }()
	return renderVaultLS(store, bucket, format, streams)
}

func validVaultBucket(b string) bool {
	return slices.Contains([]string{"", "secrets", "env", "overlay", "backups"}, b)
}

type vaultListing struct {
	Secrets []string          `json:"secrets,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Overlay []string          `json:"overlay,omitempty"`
	Backups []string          `json:"backups,omitempty"`
}

func renderVaultLS(store *vault.Store, bucket, format string, streams verb.IO) int {
	listing, err := collectVaultListing(store, bucket)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault ls: %v\n", err)
		return verb.ExitRuntime
	}
	if format == "json" {
		return writeVaultLSJSON(streams, listing, bucket)
	}
	formatVaultLSText(streams.Out, listing, bucket)
	return verb.ExitOK
}

func collectVaultListing(store *vault.Store, bucket string) (vaultListing, error) {
	var out vaultListing
	var err error
	if bucket == "" || bucket == "secrets" {
		if out.Secrets, err = store.ListSecrets(); err != nil {
			return out, err
		}
	}
	if bucket == "" || bucket == "env" {
		if out.Env, err = store.AllEnv(); err != nil {
			return out, err
		}
	}
	if bucket == "" || bucket == "overlay" {
		if out.Overlay, err = store.ListOverlays(); err != nil {
			return out, err
		}
	}
	if bucket == "" || bucket == "backups" {
		if out.Backups, err = store.ListSettingsBackups(); err != nil {
			return out, err
		}
	}
	return out, nil
}

func writeVaultLSJSON(streams verb.IO, l vaultListing, bucket string) int {
	switch bucket {
	case "secrets":
		return verb.WriteJSONExit(streams, verb.NonNilSlice(l.Secrets))
	case "env":
		return verb.WriteJSONExit(streams, l.Env)
	case "overlay":
		return verb.WriteJSONExit(streams, verb.NonNilSlice(l.Overlay))
	case "backups":
		return verb.WriteJSONExit(streams, verb.NonNilSlice(l.Backups))
	default:
		return verb.WriteJSONExit(streams, l)
	}
}

func formatVaultLSText(w io.Writer, l vaultListing, bucket string) {
	if bucket != "" {
		formatSingleBucketText(w, l, bucket)
		return
	}
	printNamedList(w, "secrets", l.Secrets)
	printEnvMap(w, l.Env)
	printNamedList(w, "overlay", l.Overlay)
	printNamedList(w, "backups", l.Backups)
}

func formatSingleBucketText(w io.Writer, l vaultListing, bucket string) {
	switch bucket {
	case "secrets":
		printBareLines(w, l.Secrets)
	case "overlay":
		printBareLines(w, l.Overlay)
	case "backups":
		printBareLines(w, l.Backups)
	case "env":
		keys := slices.Sorted(maps.Keys(l.Env))
		if len(keys) == 0 {
			fmt.Fprintln(w, "none")
			return
		}
		for _, k := range keys {
			fmt.Fprintf(w, "%s=%s\n", k, l.Env[k])
		}
	}
}

func printBareLines(w io.Writer, items []string) {
	if len(items) == 0 {
		fmt.Fprintln(w, "none")
		return
	}
	for _, item := range items {
		fmt.Fprintln(w, item)
	}
}

func printNamedList(w io.Writer, title string, items []string) {
	fmt.Fprintf(w, "%s (%d):\n", title, len(items))
	for _, item := range items {
		fmt.Fprintf(w, "  %s\n", item)
	}
}

func printEnvMap(w io.Writer, env map[string]string) {
	keys := slices.Sorted(maps.Keys(env))
	fmt.Fprintf(w, "env (%d):\n", len(keys))
	for _, k := range keys {
		fmt.Fprintf(w, "  %s=%s\n", k, env[k])
	}
}

func runVaultOverlay(ctx context.Context, args []string, streams verb.IO) int {
	return verb.Dispatch(ctx, args, streams, overlaySpec())
}

func overlaySpec() verb.Spec {
	return verb.Spec{
		Name:       "vault overlay",
		Modes:      true,
		ValueFlags: []string{"vault", "format"},
		Commands: []verb.Command{
			{Name: "get", Group: "ACTIONS", Args: "<NAME>", Summary: "print a named overlay's JSON", Run: overlayAction("get")},
			{Name: "rm", Group: "ACTIONS", Args: "<NAME>", Summary: "remove a named overlay", Run: overlayAction("rm")},
			{Name: "set", Group: "ACTIONS", Args: "<NAME> [JSON]", Summary: "store a named overlay from JSON or stdin", Run: overlayAction("set")},
		},
	}
}

func overlayAction(action string) verb.Handler {
	return func(ctx context.Context, args []string, streams verb.IO) int {
		fs := flag.NewFlagSet("vault overlay --"+action, flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		var dbPath string
		bindVaultFlag(fs, &dbPath, "vault database path")
		pos, code := verb.ParseFlags(fs, args, streams, overlaySpec().Usage(action))
		if code != -1 {
			return code
		}
		return dispatchVaultOverlay(ctx, action, dbPath, pos, streams)
	}
}

func dispatchVaultOverlay(ctx context.Context, action, dbPath string, pos []string, streams verb.IO) int {
	if len(pos) < 1 || (action != "set" && len(pos) > 1) || len(pos) > 2 {
		verb.PaintUsage(streams.Err, overlaySpec().Usage(action))
		return verb.ExitUsage
	}
	store, err := OpenVaultStore(ctx, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault overlay: %v\n", err)
		return verb.ExitRuntime
	}
	defer func() { _ = store.Close() }()

	switch action {
	case "get":
		return execOverlayGet(store, pos[0], streams)
	case "set":
		return execOverlaySet(store, pos, streams)
	case "rm":
		if err := store.DeleteOverlay(pos[0]); err != nil {
			fmt.Fprintf(streams.Err, "claude-code vault overlay --rm: %v\n", err)
			return verb.ExitRuntime
		}
		fmt.Fprintf(streams.Out, "removed overlay %s\n", pos[0])
		return verb.ExitOK
	default:
		fmt.Fprintf(streams.Err, "claude-code vault overlay: unknown action %q\n", action)
		return verb.ExitUsage
	}
}

func execOverlayGet(store *vault.Store, name string, streams verb.IO) int {
	raw, ok, err := store.GetOverlay(name)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault overlay get: %v\n", err)
		return verb.ExitRuntime
	}
	if !ok {
		fmt.Fprintf(streams.Err, "claude-code vault overlay get: %q: %v\n", name, vault.ErrNotFound)
		return verb.ExitRuntime
	}
	verb.WriteLine(streams.Out, string(raw))
	return verb.ExitOK
}

func execOverlaySet(store *vault.Store, pos []string, streams verb.IO) int {
	val, err := resolveValueArg(pos, streams.In)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault overlay set: %v\n", err)
		return verb.ExitRuntime
	}
	raw := []byte(strings.TrimSpace(val))
	if !json.Valid(raw) {
		fmt.Fprintf(streams.Err, "claude-code vault overlay set: overlay %q is not valid JSON\n", pos[0])
		return verb.ExitUsage
	}
	// The reader falls back to shipped defaults on a document its loader rejects, so refuse it before the write.
	if err := checkOverlay(pos[0], raw); err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault overlay set: overlay %q not stored: %v\n", pos[0], err)
		return verb.ExitUsage
	}
	if err := store.SetOverlay(pos[0], raw); err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault overlay set: %v\n", err)
		return verb.ExitRuntime
	}
	fmt.Fprintf(streams.Out, "set overlay %s\n", pos[0])
	return verb.ExitOK
}

func runVaultRotateKey(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("vault rotate-key", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath, format string
	bindVaultFlag(fs, &dbPath, "vault database path")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "usage: claude-code vault rotate-key [--vault <db>] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code vault rotate-key: unexpected arguments or invalid --format")
		return verb.ExitUsage
	}
	store, err := OpenVaultStore(ctx, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault rotate-key: %v\n", err)
		return verb.ExitRuntime
	}
	defer func() { _ = store.Close() }()
	return execVaultRotate(ctx, store, format, streams)
}

func execVaultRotate(ctx context.Context, store *vault.Store, format string, streams verb.IO) int {
	newKID, rotated, newKey, err := store.RotateKey(ctx)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault rotate-key: %v\n", err)
		return verb.ExitRuntime
	}
	defer clear(newKey)
	if format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"kid": newKID, "rotated": rotated})
	}
	fmt.Fprintf(streams.Out, "kid:     %s\n", newKID)
	fmt.Fprintf(streams.Out, "rotated: %d\n", rotated)
	if len(newKey) > 0 {
		encoded := base64.StdEncoding.EncodeToString(newKey)
		if err := textx.PrintSecrets(streams.Out, "key", encoded); err != nil {
			fmt.Fprintf(streams.Err, "claude-code vault rotate-key: %v\n", err)
			return verb.ExitRuntime
		}
	}
	return verb.ExitOK
}

func runVaultImport(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("vault import", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath, fromPath, namesRaw, format string
	bindVaultFlag(fs, &dbPath, "destination vault database path")
	fs.StringVar(&fromPath, "from", "", "source vault database path")
	fs.StringVar(&namesRaw, "names", "", "comma-separated entry names to import")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	var envFile string
	fs.StringVar(&envFile, "env-file", "", "seal every NAME=value line of a .env file as a secret")

	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "usage: claude-code vault import --from <src-vault.db> [--names a,b] [--vault <db>] [--format text|json]")
		fmt.Fprintln(w, "       claude-code vault import --env-file <.env> [--vault <db>]")
	})
	if code != -1 {
		return code
	}
	if envFile != "" && fromPath == "" && len(pos) == 0 {
		return execVaultImportEnv(ctx, DefaultVaultPath(dbPath), envFile, streams)
	}
	if fromPath == "" || len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code vault import: require --from <src-vault.db>")
		return verb.ExitUsage
	}
	return execVaultImport(ctx, DefaultVaultPath(dbPath), fromPath, verb.SplitCSV(namesRaw), format, streams)
}

// execVaultImportEnv seals each NAME=value line of a .env file (the old harness's `vault export` output) as a secret;
// blank lines, # comments and an "export " prefix are skipped, and one pair of surrounding quotes is removed.
func execVaultImportEnv(ctx context.Context, dstPath, envFile string, streams verb.IO) int {
	raw, err := os.ReadFile(envFile)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault import: %v\n", err)
		return verb.ExitRuntime
	}
	store, err := OpenVaultStore(ctx, dstPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault import: %v\n", err)
		return verb.ExitRuntime
	}
	defer func() { _ = store.Close() }()
	n := 0
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimPrefix(strings.TrimSpace(line), "export ")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, val, ok := strings.Cut(line, "=")
		if name = strings.TrimSpace(name); !ok || name == "" {
			fmt.Fprintf(streams.Err, "claude-code vault import: %s:%d: not NAME=value, skipped\n", envFile, i+1)
			continue
		}
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
			val = val[1 : len(val)-1]
		}
		if err := store.SetSecret(ctx, name, val); err != nil {
			fmt.Fprintf(streams.Err, "claude-code vault import: %s: %v\n", name, err)
			return verb.ExitRuntime
		}
		n++
	}
	fmt.Fprintf(streams.Out, "imported %d secret(s) from %s\n", n, envFile)
	return verb.ExitOK
}

func execVaultImport(ctx context.Context, dstPath, srcPath string, names []string, format string, streams verb.IO) int {
	srcKey, discovered, err := inspectImportSource(ctx, srcPath, len(names) == 0)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault import: %v\n", err)
		return verb.ExitRuntime
	}
	defer clear(srcKey)
	if len(names) == 0 {
		names = discovered
	}
	dst, _, _, err := vault.Init(ctx, vault.Options{Path: dstPath, KeyProvider: gatewayKeyProvider(dstPath)})
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault import: %v\n", err)
		return verb.ExitRuntime
	}
	defer func() { _ = dst.Close() }()

	rep, err := vault.ImportFrom(ctx, dst, srcPath, srcKey, names)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault import: %v\n", err)
		return verb.ExitRuntime
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	fmt.Fprintf(streams.Out, "secrets: %d  overlays: %d  env: %d  skipped: %d\n",
		len(rep.Secrets), len(rep.Overlays), len(rep.Env), len(rep.Skipped))
	return verb.ExitOK
}

func inspectImportSource(ctx context.Context, srcPath string, discoverNames bool) ([]byte, []string, error) {
	kp := gatewayKeyProvider(srcPath)
	src, err := vault.Open(ctx, vault.Options{Path: srcPath, KeyProvider: kp})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = src.Close() }()

	meta := src.Meta()
	srcKey, _, _ := kp.Get(ctx, meta.VaultID, meta.KID)
	if !discoverNames {
		return srcKey, nil, nil
	}
	listing, err := collectVaultListing(src, "")
	if err != nil {
		clear(srcKey)
		return nil, nil, err
	}
	names := append([]string{}, listing.Secrets...)
	names = append(names, listing.Overlay...)
	names = append(names, slices.Sorted(maps.Keys(listing.Env))...)
	return srcKey, names, nil
}

func runVaultExport(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("vault export", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath, outPath, namesRaw, format string
	bindVaultFlag(fs, &dbPath, "source vault database path")
	fs.StringVar(&outPath, "out", "", "new vault database file to write")
	fs.StringVar(&namesRaw, "names", "", "comma-separated entry names to export")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "usage: claude-code vault export --out <new-vault.db> [--names a,b] [--vault <db>] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	if outPath == "" || len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code vault export: require --out <new-vault.db>")
		return verb.ExitUsage
	}
	src, err := OpenVaultReadOnly(ctx, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault export: %v\n", err)
		return verb.ExitRuntime
	}
	defer func() { _ = src.Close() }()
	names, err := exportNames(src, namesRaw)
	var rep vault.ImportReport
	if err == nil {
		rep, err = vault.ExportTo(src, outPath, names)
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault export: %v\n", err)
		return verb.ExitRuntime
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	fmt.Fprintf(streams.Out, "secrets: %d  overlays: %d  env: %d  skipped: %d\n",
		len(rep.Secrets), len(rep.Overlays), len(rep.Env), len(rep.Skipped))
	return verb.ExitOK
}

// exportNames returns the --names list, or every secret, overlay and env name when none is given.
func exportNames(src *vault.Store, namesRaw string) ([]string, error) {
	if names := verb.SplitCSV(namesRaw); len(names) > 0 {
		return names, nil
	}
	listing, err := collectVaultListing(src, "")
	if err != nil {
		return nil, err
	}
	return slices.Concat(listing.Secrets, listing.Overlay, slices.Sorted(maps.Keys(listing.Env))), nil
}

func runVaultRotateSecret(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("vault rotate-secret", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath string
	bindVaultFlag(fs, &dbPath, "vault database path")

	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "usage: claude-code vault rotate-secret <NAME> [VALUE] [--vault <db>]")
	})
	if code != -1 {
		return code
	}
	if len(pos) < 1 || len(pos) > 2 {
		fmt.Fprintln(streams.Err, "claude-code vault rotate-secret: require <NAME> [VALUE]")
		return verb.ExitUsage
	}
	val, err := resolveSecretArg(pos, streams)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault rotate-secret: %v\n", err)
		return verb.ExitRuntime
	}
	store, err := OpenVaultStore(ctx, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault rotate-secret: %v\n", err)
		return verb.ExitRuntime
	}
	names, listErr := store.ListSecrets()
	kid := store.Meta().KID
	if listErr != nil || !slices.Contains(names, pos[0]) {
		_ = store.Close()
		fmt.Fprintf(streams.Err, "claude-code vault rotate-secret: secret %q: %v\n", pos[0], vault.ErrNotFound)
		return verb.ExitRuntime
	}
	setErr := store.SetSecret(ctx, pos[0], val)
	_ = store.Close()
	if setErr != nil && (inProxyDaemon.Load() || !isDefaultVaultPath(dbPath) || sealViaMaskSock(ctx, pos[0], val) != nil) {
		fmt.Fprintf(streams.Err, "claude-code vault rotate-secret: %v\n", setErr)
		return verb.ExitRuntime
	}
	fmt.Fprintf(streams.Out, "rotated %s  bytes: %d  generation: %s\n", pos[0], len(val), kid)
	return verb.ExitOK
}

// OptionalVault returns a nil store when the vault cannot be opened, so read-only pages show built-in defaults.
func OptionalVault(ctx context.Context) (*vault.Store, func()) {
	store, err := OpenVaultStore(ctx, "")
	if err != nil {
		return nil, func() {}
	}
	return store, func() { _ = store.Close() }
}

// capabilityEnv resolves the vault secrets the applicable capabilities declare for a launch of agent on runner.
func capabilityEnv(ctx context.Context, agent route.AgentID, runner route.Runner, vaultPath string) ([]string, error) {
	store, err := OpenVaultReadOnly(ctx, vaultPath)
	if err != nil {
		if !errors.Is(err, vault.ErrNotInitialized) && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("open vault: %w", err)
		}
		store = nil
	} else {
		defer func() { _ = store.Close() }()
	}
	var overlays toolset.OverlayReader
	var secrets launch.SecretReader
	if store != nil {
		overlays, secrets = store, store
	}
	set, err := toolset.LoadFromVault(toolset.DefaultCapabilities(), overlays)
	if err != nil {
		return nil, err
	}
	return launch.CapEnv(ctx, set, agent, runner, secrets)
}

// LoadCapabilities merges the built-ins with the vault overlay; a vault that will not open means no overlay.
func LoadCapabilities(ctx context.Context) (capability.Set, error) {
	store, closeStore := OptionalVault(ctx)
	defer closeStore()
	var overlays toolset.OverlayReader // a typed nil *vault.Store must not reach the interface
	if store != nil {
		overlays = store
	}
	return toolset.LoadFromVault(toolset.DefaultCapabilities(), overlays)
}

// DeclaredCapabilities is the set the doctor MCP check compares vendor files against; nil when it cannot load.
func DeclaredCapabilities() *capability.Set {
	set, err := LoadCapabilities(context.Background())
	if err != nil {
		return nil
	}
	return &set
}

// OpenUsageLedger opens (or creates) the usage ledger under <StateDir>/usage/.
func OpenUsageLedger(ctx context.Context) (*ledger.Store, error) {
	dir := filepath.Join(paths.StateDir(), "usage")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create usage directory %q: %w", dir, err)
	}
	return ledger.Open(ctx, filepath.Join(dir, "ledger.db"), filepath.Join(dir, "ledger.jsonl"))
}

// UsagePriceTable is the embedded list-price table, or the built-in one when the embedded file does not load.
func UsagePriceTable() *price.Table {
	table, err := price.LoadJSON(assets.PriceDefaults())
	if err != nil {
		return price.DefaultTable()
	}
	return table
}

// usageSettler stamps the embedded list price on each proxy row before it reaches the ledger.
func usageSettler(sink price.Sink) price.Settler {
	return price.Settler{Next: sink, Table: UsagePriceTable()}
}

// profileBilling reads a login's billing from the registry's profile row, which inherits its provider's default.
func profileBilling(reg *registry.Registry) func(route.LoginID) meter.Billing {
	return func(l route.LoginID) meter.Billing {
		if _, prof, ok := reg.Profile(l.Provider(), l.Profile()); ok && prof.Billing.Valid() {
			return prof.Billing
		}
		return meter.BillingUnknown
	}
}
