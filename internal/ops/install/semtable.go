package install

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/semroute"
)

// The semantic gate's table comes from one pinned upstream revision (minishlab/potion-base-8M, MIT); each file is
// checked against its sha256 before it is converted, so a moved branch or a proxy rewrite never reaches the hooks.
const (
	semTableRevision = "bf8b056651a2c21b8d2565580b8569da283cab23"
	semTableBase     = "https://huggingface.co/minishlab/potion-base-8M/resolve/" + semTableRevision + "/"
	semTableTimeout  = 2 * time.Minute
	semTableMaxBytes = 64 << 20
)

var semTableFiles = []struct{ name, sha256 string }{
	{"model.safetensors", "f65d0f325faadc1e121c319e2faa41170d3fa07d8c89abd48ca5358d9a223de2"},
	{"vocab.txt", "1394523a67ddd404a825428018c0582a6998bcfa044ecbcbf1f4d71adb94c61c"},
}

// planSemanticTable is the table step when the run asks for it; a table already in place is left as it is.
func planSemanticTable(o Options) []Step {
	if !o.SemanticTable {
		return nil
	}
	s := Step{Kind: KindIndex, Name: "semantic", Path: semroute.DefaultPath(filepath.Join(o.ConfigDir, "state")), Status: Install}
	if _, err := semroute.Load(s.Path); err == nil {
		s.Status, s.Reason = Unchanged, "table present"
	}
	return []Step{s}
}

// buildSemanticTable fetches, checks and converts the pinned files; no network leaves the gate off (R40: the step
// is skipped with a note, never failed, and the hooks keep their Jev path).
func buildSemanticTable(ctx context.Context, s *Step) error {
	client := httpx.NewClient(httpx.Options{Timeout: semTableTimeout})
	client.CheckRedirect = hubRedirect
	got := make(map[string][]byte, len(semTableFiles))
	for _, f := range semTableFiles {
		raw, err := fetchPinned(ctx, client, f.name, f.sha256)
		if err != nil {
			s.Status, s.Reason = Skipped, "semantic gate stays off: "+err.Error()
			return nil
		}
		got[f.name] = raw
	}
	var vocab []string
	sc := bufio.NewScanner(bytes.NewReader(got["vocab.txt"]))
	for sc.Scan() {
		vocab = append(vocab, sc.Text())
	}
	table, err := semroute.Convert(got["model.safetensors"], vocab)
	if err != nil {
		return err
	}
	if err := fsx.WriteAtomic(s.Path, table, 0o600); err != nil {
		return err
	}
	s.Bytes, s.Reason = int64(len(table)), fmt.Sprintf("potion-base-8M %s, %d tokens", semTableRevision[:12], len(vocab))
	return nil
}

// hubRedirect lets a download follow the hub's redirect to its CDN (https, *.huggingface.co or *.hf.co) and nowhere
// else; the sha256 pin is what proves the bytes, the host list only keeps the request on the hub's own servers.
func hubRedirect(req *http.Request, via []*http.Request) error {
	host := req.URL.Hostname()
	hub := host == "huggingface.co" || strings.HasSuffix(host, ".huggingface.co") || host == "hf.co" ||
		strings.HasSuffix(host, ".hf.co")
	if req.URL.Scheme != "https" || !hub || len(via) >= 5 {
		return fmt.Errorf("redirect to %s refused", host)
	}
	return nil
}

func fetchPinned(ctx context.Context, client *http.Client, name, want string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, semTableBase+name, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: HTTP %d", name, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, semTableMaxBytes))
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", name, err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != want {
		return nil, fmt.Errorf("%s sha256 %s, want %s", name, got[:12], want[:12])
	}
	return raw, nil
}
