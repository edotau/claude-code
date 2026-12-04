package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/store/vault"
)

// NewVaultVerb returns the top-level "vault" verb for managing sealed secrets, env, and JSON overlays.
func NewVaultVerb() Verb {
	return Verb{
		Name:    "vault",
		Summary: "manage sealed secrets, environment values, and JSON overlays",
		Run:     runVault,
	}
}

var vaultValueFlags = []string{"path", "format", "from", "names"}

type vaultSubHandler func(ctx context.Context, args []string, streams IO) int

var vaultSubcommands = map[string]vaultSubHandler{
	"init":          runVaultInit,
	"set":           runVaultSet,
	"get":           runVaultGet,
	"rm":            runVaultRM,
	"ls":            runVaultLS,
	"overlay":       runVaultOverlay,
	"rotate-key":    runVaultRotateKey,
	"import":        runVaultImport,
	"export":        runVaultExport,
	"rotate-secret": runVaultRotateSecret,
}

func runVault(ctx context.Context, args []string, streams IO) int {
	sub, rest, help := extractSubcommand(args, vaultValueFlags)
	if sub == "" {
		if help {
			paintUsage(streams.Out, printVaultUsage)
			return ExitOK
		}
		// Bare vault (or flags only, e.g. --format json) lists every bucket, as the old harness did.
		return runVaultLS(ctx, rest, streams)
	}
	if sub == "help" {
		paintUsage(streams.Out, printVaultUsage)
		return ExitOK
	}
	fn, ok := vaultSubcommands[sub]
	if !ok {
		fmt.Fprintf(streams.Err, "claude-code vault: unknown subcommand %q\n\n", sub)
		paintUsage(streams.Err, printVaultUsage)
		return ExitUsage
	}
	return fn(ctx, rest, streams)
}

func defaultVaultPath(flagPath string) string {
	if flagPath != "" {
		return flagPath
	}
	return paths.VaultPath()
}

func openVaultStore(ctx context.Context, flagPath string) (*vault.Store, error) {
	return vault.Open(ctx, vault.Options{Path: defaultVaultPath(flagPath)})
}

func runVaultInit(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("vault init", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath, format string
	fs.StringVar(&dbPath, "path", "", "vault database path")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := parseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "Usage: claude-code vault init [--path <db>] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code vault init: unexpected arguments or invalid --format")
		return ExitUsage
	}
	store, minted, source, err := vault.Init(ctx, vault.Options{Path: defaultVaultPath(dbPath)})
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault init: %v\n", err)
		return ExitRuntime
	}
	defer func() { _ = store.Close() }()
	defer clear(minted)
	return renderVaultInit(streams, store.Meta(), source, minted, format)
}

func renderVaultInit(streams IO, meta vault.Meta, source vault.KeySource, minted []byte, format string) int {
	if format == "json" {
		out := map[string]any{
			"vault_id":   meta.VaultID,
			"kid":        meta.KID,
			"key_source": string(source),
		}
		return writeJSONExit(streams, out)
	}
	fmt.Fprintf(streams.Out, "vault_id:   %s\n", meta.VaultID)
	fmt.Fprintf(streams.Out, "kid:        %s\n", meta.KID)
	fmt.Fprintf(streams.Out, "key_source: %s\n", source)
	if source == vault.KeyGenerated && len(minted) > 0 {
		encoded := base64.StdEncoding.EncodeToString(minted)
		if err := textx.PrintSecrets(streams.Out, "key", encoded); err != nil {
			fmt.Fprintf(streams.Err, "claude-code vault init: %v\n", err)
			return ExitRuntime
		}
	}
	return ExitOK
}

func runVaultSet(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("vault set", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath string
	var envBucket bool
	fs.StringVar(&dbPath, "path", "", "vault database path")
	fs.BoolVar(&envBucket, "env", false, "store in non-secret env bucket")

	pos, code := parseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "Usage: claude-code vault set <NAME> [VALUE] [--env] [--path <db>]")
	})
	if code != -1 {
		return code
	}
	if len(pos) < 1 || len(pos) > 2 {
		fmt.Fprintln(streams.Err, "claude-code vault set: require <NAME> [VALUE]")
		return ExitUsage
	}
	val, err := resolveValueArg(pos, streams.In)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault set: %v\n", err)
		return ExitRuntime
	}
	return execVaultSet(ctx, dbPath, pos[0], val, envBucket, streams)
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

func execVaultSet(ctx context.Context, dbPath, name, val string, envBucket bool, streams IO) int {
	store, err := openVaultStore(ctx, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault set: %v\n", err)
		return ExitRuntime
	}
	defer func() { _ = store.Close() }()

	if envBucket {
		if err := store.SetEnv(name, val); err != nil {
			fmt.Fprintf(streams.Err, "claude-code vault set: %v\n", err)
			return ExitRuntime
		}
		fmt.Fprintf(streams.Out, "set env %s\n", name)
		return ExitOK
	}
	if err := store.SetSecret(ctx, name, val); err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault set: %v\n", err)
		return ExitRuntime
	}
	fmt.Fprintf(streams.Out, "set secret %s\n", name)
	return ExitOK
}

func runVaultGet(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("vault get", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath string
	var envBucket bool
	fs.StringVar(&dbPath, "path", "", "vault database path")
	fs.BoolVar(&envBucket, "env", false, "read from non-secret env bucket")

	pos, code := parseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "Usage: claude-code vault get <NAME> [--env] [--path <db>]")
	})
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "claude-code vault get: require <NAME>")
		return ExitUsage
	}
	return execVaultGet(ctx, dbPath, pos[0], envBucket, streams)
}

func execVaultGet(ctx context.Context, dbPath, name string, envBucket bool, streams IO) int {
	store, err := openVaultStore(ctx, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault get: %v\n", err)
		return ExitRuntime
	}
	defer func() { _ = store.Close() }()

	if envBucket {
		val, ok, err := store.GetEnv(name)
		if err != nil {
			fmt.Fprintf(streams.Err, "claude-code vault get: %v\n", err)
			return ExitRuntime
		}
		if !ok {
			fmt.Fprintf(streams.Err, "claude-code vault get: env %q: %v\n", name, vault.ErrNotFound)
			return ExitRuntime
		}
		fmt.Fprintln(streams.Out, val)
		return ExitOK
	}
	val, err := store.GetSecret(ctx, name)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault get: %v\n", err)
		return ExitRuntime
	}
	if err := textx.PrintSecrets(streams.Out, "", val); err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault get: %v\n", err)
		return ExitRuntime
	}
	return ExitOK
}

func runVaultRM(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("vault rm", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath string
	var envBucket bool
	fs.StringVar(&dbPath, "path", "", "vault database path")
	fs.BoolVar(&envBucket, "env", false, "remove from non-secret env bucket")

	pos, code := parseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "Usage: claude-code vault rm <NAME> [--env] [--path <db>]")
	})
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "claude-code vault rm: require <NAME>")
		return ExitUsage
	}
	store, err := openVaultStore(ctx, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault rm: %v\n", err)
		return ExitRuntime
	}
	defer func() { _ = store.Close() }()

	if envBucket {
		err = store.DeleteEnv(pos[0])
	} else {
		err = store.DeleteSecret(ctx, pos[0])
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault rm: %v\n", err)
		return ExitRuntime
	}
	fmt.Fprintf(streams.Out, "removed %s\n", pos[0])
	return ExitOK
}

func runVaultLS(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("vault ls", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath, format string
	fs.StringVar(&dbPath, "path", "", "vault database path")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := parseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "Usage: claude-code vault ls [secrets|env|overlay|backups] [--path <db>] [--format text|json]")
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
		return ExitUsage
	}
	store, err := openVaultStore(ctx, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault ls: %v\n", err)
		return ExitRuntime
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

func renderVaultLS(store *vault.Store, bucket, format string, streams IO) int {
	listing, err := collectVaultListing(store, bucket)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault ls: %v\n", err)
		return ExitRuntime
	}
	if format == "json" {
		return writeVaultLSJSON(streams, listing, bucket)
	}
	formatVaultLSText(streams.Out, listing, bucket)
	return ExitOK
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

func writeVaultLSJSON(streams IO, l vaultListing, bucket string) int {
	switch bucket {
	case "secrets":
		return writeJSONExit(streams, nonNilStrings(l.Secrets))
	case "env":
		return writeJSONExit(streams, l.Env)
	case "overlay":
		return writeJSONExit(streams, nonNilStrings(l.Overlay))
	case "backups":
		return writeJSONExit(streams, nonNilStrings(l.Backups))
	default:
		return writeJSONExit(streams, l)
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
		keys := sortedMapKeys(l.Env)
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
	keys := sortedMapKeys(env)
	fmt.Fprintf(w, "env (%d):\n", len(keys))
	for _, k := range keys {
		fmt.Fprintf(w, "  %s=%s\n", k, env[k])
	}
}

func sortedMapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func runVaultOverlay(ctx context.Context, args []string, streams IO) int {
	action, rest, help := extractSubcommand(args, []string{"path", "format"})
	if action == "" {
		if help {
			paintUsage(streams.Out, printVaultOverlayUsage)
			return ExitOK
		}
		paintUsage(streams.Err, printVaultOverlayUsage)
		return ExitUsage
	}
	fs := flag.NewFlagSet("vault overlay "+action, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath string
	fs.StringVar(&dbPath, "path", "", "vault database path")

	pos, code := parseFlags(fs, rest, streams, printVaultOverlayUsage)
	if code != -1 {
		return code
	}
	return dispatchVaultOverlay(ctx, action, dbPath, pos, streams)
}

func dispatchVaultOverlay(ctx context.Context, action, dbPath string, pos []string, streams IO) int {
	if len(pos) < 1 || (action != "set" && len(pos) > 1) || len(pos) > 2 {
		paintUsage(streams.Err, printVaultOverlayUsage)
		return ExitUsage
	}
	store, err := openVaultStore(ctx, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault overlay: %v\n", err)
		return ExitRuntime
	}
	defer func() { _ = store.Close() }()

	switch action {
	case "get":
		return execOverlayGet(store, pos[0], streams)
	case "set":
		return execOverlaySet(store, pos, streams)
	case "rm":
		if err := store.DeleteOverlay(pos[0]); err != nil {
			fmt.Fprintf(streams.Err, "claude-code vault overlay rm: %v\n", err)
			return ExitRuntime
		}
		fmt.Fprintf(streams.Out, "removed overlay %s\n", pos[0])
		return ExitOK
	default:
		fmt.Fprintf(streams.Err, "claude-code vault overlay: unknown action %q\n", action)
		return ExitUsage
	}
}

func execOverlayGet(store *vault.Store, name string, streams IO) int {
	raw, ok, err := store.GetOverlay(name)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault overlay get: %v\n", err)
		return ExitRuntime
	}
	if !ok {
		fmt.Fprintf(streams.Err, "claude-code vault overlay get: %q: %v\n", name, vault.ErrNotFound)
		return ExitRuntime
	}
	writeLine(streams.Out, string(raw))
	return ExitOK
}

func execOverlaySet(store *vault.Store, pos []string, streams IO) int {
	val, err := resolveValueArg(pos, streams.In)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault overlay set: %v\n", err)
		return ExitRuntime
	}
	raw := []byte(strings.TrimSpace(val))
	if !json.Valid(raw) {
		fmt.Fprintf(streams.Err, "claude-code vault overlay set: overlay %q is not valid JSON\n", pos[0])
		return ExitUsage
	}
	if err := store.SetOverlay(pos[0], raw); err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault overlay set: %v\n", err)
		return ExitRuntime
	}
	fmt.Fprintf(streams.Out, "set overlay %s\n", pos[0])
	return ExitOK
}

func runVaultRotateKey(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("vault rotate-key", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath, format string
	fs.StringVar(&dbPath, "path", "", "vault database path")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := parseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "Usage: claude-code vault rotate-key [--path <db>] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code vault rotate-key: unexpected arguments or invalid --format")
		return ExitUsage
	}
	store, err := openVaultStore(ctx, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault rotate-key: %v\n", err)
		return ExitRuntime
	}
	defer func() { _ = store.Close() }()
	return execVaultRotate(ctx, store, format, streams)
}

func execVaultRotate(ctx context.Context, store *vault.Store, format string, streams IO) int {
	newKID, rotated, newKey, err := store.RotateKey(ctx)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault rotate-key: %v\n", err)
		return ExitRuntime
	}
	defer clear(newKey)
	if format == "json" {
		return writeJSONExit(streams, map[string]any{"kid": newKID, "rotated": rotated})
	}
	fmt.Fprintf(streams.Out, "kid:     %s\n", newKID)
	fmt.Fprintf(streams.Out, "rotated: %d\n", rotated)
	if len(newKey) > 0 {
		encoded := base64.StdEncoding.EncodeToString(newKey)
		if err := textx.PrintSecrets(streams.Out, "key", encoded); err != nil {
			fmt.Fprintf(streams.Err, "claude-code vault rotate-key: %v\n", err)
			return ExitRuntime
		}
	}
	return ExitOK
}

func runVaultImport(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("vault import", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath, fromPath, namesRaw, format string
	fs.StringVar(&dbPath, "path", "", "destination vault database path")
	fs.StringVar(&fromPath, "from", "", "source vault database path")
	fs.StringVar(&namesRaw, "names", "", "comma-separated entry names to import")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	var envFile string
	fs.StringVar(&envFile, "env-file", "", "seal every NAME=value line of a .env file as a secret")

	pos, code := parseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "Usage: claude-code vault import --from <src-vault.db> [--names a,b] [--path <db>] [--format text|json]")
		fmt.Fprintln(w, "       claude-code vault import --env-file <.env> [--path <db>]")
	})
	if code != -1 {
		return code
	}
	if envFile != "" && fromPath == "" && len(pos) == 0 {
		return execVaultImportEnv(ctx, defaultVaultPath(dbPath), envFile, streams)
	}
	if fromPath == "" || len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code vault import: require --from <src-vault.db>")
		return ExitUsage
	}
	return execVaultImport(ctx, defaultVaultPath(dbPath), fromPath, splitCSV(namesRaw), format, streams)
}

// execVaultImportEnv seals each NAME=value line of a .env file (the old harness's `vault export` output) as a secret;
// blank lines, # comments and an "export " prefix are skipped, and one pair of surrounding quotes is removed.
func execVaultImportEnv(ctx context.Context, dstPath, envFile string, streams IO) int {
	raw, err := os.ReadFile(envFile)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault import: %v\n", err)
		return ExitRuntime
	}
	store, err := openVaultStore(ctx, dstPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault import: %v\n", err)
		return ExitRuntime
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
			return ExitRuntime
		}
		n++
	}
	fmt.Fprintf(streams.Out, "imported %d secret(s) from %s\n", n, envFile)
	return ExitOK
}

func execVaultImport(ctx context.Context, dstPath, srcPath string, names []string, format string, streams IO) int {
	srcKey, discovered, err := inspectImportSource(ctx, srcPath, len(names) == 0)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault import: %v\n", err)
		return ExitRuntime
	}
	defer clear(srcKey)
	if len(names) == 0 {
		names = discovered
	}
	dst, _, _, err := vault.Init(ctx, vault.Options{Path: dstPath})
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault import: %v\n", err)
		return ExitRuntime
	}
	defer func() { _ = dst.Close() }()

	rep, err := vault.ImportFrom(ctx, dst, srcPath, srcKey, names)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault import: %v\n", err)
		return ExitRuntime
	}
	if format == "json" {
		return writeJSONExit(streams, rep)
	}
	fmt.Fprintf(streams.Out, "secrets: %d  overlays: %d  env: %d  skipped: %d\n",
		len(rep.Secrets), len(rep.Overlays), len(rep.Env), len(rep.Skipped))
	return ExitOK
}

func inspectImportSource(ctx context.Context, srcPath string, discoverNames bool) ([]byte, []string, error) {
	src, err := vault.Open(ctx, vault.Options{Path: srcPath})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = src.Close() }()

	meta := src.Meta()
	srcKey, _, _ := vault.DefaultKeyProvider("").Get(ctx, meta.VaultID, meta.KID)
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
	names = append(names, sortedMapKeys(listing.Env)...)
	return srcKey, names, nil
}

func runVaultExport(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("vault export", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath, outPath, namesRaw, format string
	fs.StringVar(&dbPath, "path", "", "source vault database path")
	fs.StringVar(&outPath, "out", "", "new vault database file to write")
	fs.StringVar(&namesRaw, "names", "", "comma-separated entry names to export")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := parseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "Usage: claude-code vault export --out <new-vault.db> [--names a,b] [--path <db>] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	if outPath == "" || len(pos) > 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code vault export: require --out <new-vault.db>")
		return ExitUsage
	}
	src, err := vault.OpenReadOnly(ctx, vault.Options{Path: defaultVaultPath(dbPath)})
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault export: %v\n", err)
		return ExitRuntime
	}
	defer func() { _ = src.Close() }()
	names, err := exportNames(src, namesRaw)
	var rep vault.ImportReport
	if err == nil {
		rep, err = vault.ExportTo(src, outPath, names)
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault export: %v\n", err)
		return ExitRuntime
	}
	if format == "json" {
		return writeJSONExit(streams, rep)
	}
	fmt.Fprintf(streams.Out, "secrets: %d  overlays: %d  env: %d  skipped: %d\n",
		len(rep.Secrets), len(rep.Overlays), len(rep.Env), len(rep.Skipped))
	return ExitOK
}

// exportNames returns the --names list, or every secret, overlay and env name when none is given.
func exportNames(src *vault.Store, namesRaw string) ([]string, error) {
	if names := splitCSV(namesRaw); len(names) > 0 {
		return names, nil
	}
	listing, err := collectVaultListing(src, "")
	if err != nil {
		return nil, err
	}
	return slices.Concat(listing.Secrets, listing.Overlay, sortedMapKeys(listing.Env)), nil
}

func runVaultRotateSecret(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("vault rotate-secret", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath string
	fs.StringVar(&dbPath, "path", "", "vault database path")

	pos, code := parseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "Usage: claude-code vault rotate-secret <NAME> [VALUE] [--path <db>]")
	})
	if code != -1 {
		return code
	}
	if len(pos) < 1 || len(pos) > 2 {
		fmt.Fprintln(streams.Err, "claude-code vault rotate-secret: require <NAME> [VALUE]")
		return ExitUsage
	}
	val, err := resolveValueArg(pos, streams.In)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault rotate-secret: %v\n", err)
		return ExitRuntime
	}
	store, err := openVaultStore(ctx, dbPath)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault rotate-secret: %v\n", err)
		return ExitRuntime
	}
	defer func() { _ = store.Close() }()
	if names, err := store.ListSecrets(); err != nil || !slices.Contains(names, pos[0]) {
		fmt.Fprintf(streams.Err, "claude-code vault rotate-secret: secret %q: %v\n", pos[0], vault.ErrNotFound)
		return ExitRuntime
	}
	if err := store.SetSecret(ctx, pos[0], val); err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault rotate-secret: %v\n", err)
		return ExitRuntime
	}
	fmt.Fprintf(streams.Out, "rotated %s  bytes: %d  generation: %s\n", pos[0], len(val), store.Meta().KID)
	return ExitOK
}

func splitCSV(raw string) []string {
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func printVaultUsage(w io.Writer) {
	writeVerbHelp(w, "claude-code vault", []string{
		"[<subcommand>] [flags] [args]",
	}, []helpSection{{"Subcommands", []helpRow{
		{"ls", "list secrets, env, overlay, backups (default with no subcommand)"},
		{"init", "initialize vault database and root key"},
		{"set", "seal a secret or set an --env value"},
		{"get", "read a secret or --env value"},
		{"rm", "remove a secret or --env value"},
		{"overlay", "get, set, or rm a named JSON overlay"},
		{"rotate-key", "mint a new key generation and re-seal all secrets"},
		{"rotate-secret", "replace one secret's value"},
		{"import", "copy entries from another vault database"},
		{"export", "write entries to a new vault database that import accepts"},
	}}}, []string{
		"Run 'claude-code vault <subcommand> -h' for subcommand flags.",
	})
}

func printVaultOverlayUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code vault overlay <get|set|rm> <NAME> [JSON] [--path <db>]")
}
