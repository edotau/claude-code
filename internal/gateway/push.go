package gateway

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/remote"
	"github.com/edotau/claude-code/internal/verb"
)

// runVaultPush seals named local entries in each --to machine's vault; values travel only on ssh's stdin.
func runVaultPush(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("vault push", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dbPath, toRaw, format string
	fs.StringVar(&dbPath, "path", "", "source vault database path")
	fs.StringVar(&toRaw, "to", "", "comma-separated tailnet machines to seal the entries on")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, func(w io.Writer) {
		fmt.Fprintln(w, "usage: claude-code vault push <NAME>... --to <host,host> [--path <db>] [--format text|json]")
	})
	if code != -1 {
		return code
	}
	hosts := verb.SplitCSV(toRaw)
	if len(pos) == 0 || len(hosts) == 0 || (format != "text" && format != "json") {
		fmt.Fprintln(streams.Err, "claude-code vault push: require <NAME>... and --to <host,host>")
		return verb.ExitUsage
	}
	entries, err := vaultPushEntries(ctx, dbPath, pos)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault push: %v\n", err)
		return verb.ExitRuntime
	}
	rep, err := remote.PushVaultEntries(ctx, remote.New(remote.Options{}), hosts, entries)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code vault push: %v\n", err)
		return verb.ExitRuntime
	}
	if format == "json" {
		if code := verb.WriteJSONExit(streams, rep); code != verb.ExitOK {
			return code
		}
	} else {
		writeVaultPushText(streams.Out, rep)
	}
	if rep.Failed() > 0 {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

// vaultPushEntries reads each name from the local secrets, else the env bucket, keeping the bucket it came from.
func vaultPushEntries(ctx context.Context, dbPath string, names []string) ([]remote.VaultEntry, error) {
	store, err := OpenVaultReadOnly(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = store.Close() }()
	entries := make([]remote.VaultEntry, 0, len(names))
	for _, name := range names {
		val, err := store.GetSecret(ctx, name)
		if err == nil {
			entries = append(entries, remote.VaultEntry{Name: name, Value: []byte(val)})
			continue
		}
		if !errors.Is(err, vault.ErrNotFound) {
			return nil, err
		}
		env, ok, err := store.GetEnv(name)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("%q is in neither the secrets nor the env bucket", name)
		}
		entries = append(entries, remote.VaultEntry{Name: name, Value: []byte(env), Env: true})
	}
	return entries, nil
}

// writeVaultPushText prints one line per machine: the names sealed there, why it was skipped, or its error.
func writeVaultPushText(w io.Writer, rep remote.PushReport) {
	for _, h := range rep.Hosts {
		switch {
		case h.Error != "":
			fmt.Fprintf(w, "%s: error: %s\n", h.Host, h.Error)
		case h.Skipped != "":
			fmt.Fprintf(w, "%s: skipped (%s)\n", h.Host, h.Skipped)
		default:
			fmt.Fprintf(w, "%s: pushed %s\n", h.Host, strings.Join(h.Pushed, ", "))
		}
	}
}
