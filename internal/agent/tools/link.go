package tools

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/cli/ui/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/routing/agentid"
)

// Link points BinDir/<bin> at each agent's PATH copy (names empty = all); never fatal, errors print.
func Link(w io.Writer, names []string, dryRun bool) {
	on := ansi.Enabled(w)
	for _, r := range LinkResults(names, dryRun) {
		detail := r.Detail
		if r.Link != "" { // a symlink's target in ls's default link color (LS_COLORS ln=01;36)
			detail = ansi.Style(on, ansi.Bold+ansi.Cyan, r.Link) + strings.TrimPrefix(detail, r.Link)
		}
		fmt.Fprintf(w, "  %-8s %s\n", r.Status, detail)
	}
}

// LinkResult is one agent's bin/ outcome; Link is the symlink target leading Detail when bin/<Bin> is a link.
type LinkResult struct {
	Bin, Status, Detail, Link string
}

// LinkResults computes Link's per-agent outcomes (side effects on a real run), for callers rendering a compact summary.
func LinkResults(names []string, dryRun bool) []LinkResult {
	var out []LinkResult
	for _, t := range tools {
		if t.Name == "claude" {
			continue // bin/claude is the harness launcher (setup.writeClaudeLauncher)
		}
		bin, ok := paths.AgentName(t.Name)
		if !ok || (len(names) > 0 && !slices.Contains(names, t.Name)) {
			continue
		}
		r := linkOne(t, bin, dryRun)
		r.Bin = bin
		out = append(out, r)
	}
	return out
}

// linkOne applies the bin/ rule to one agent: keep a regular file, else link the PATH entry, else drop the link.
func linkOne(t tool, bin string, dryRun bool) LinkResult {
	dst := filepath.Join(paths.BinDir(), bin)
	c := linkCandidate(t)
	missing := fmt.Sprintf("%s not installed (claude-code install --tools=%s)", bin, t.Name)
	fi, err := os.Lstat(dst)
	switch {
	case err == nil:
		return linkExisting(t, dst, c, missing, fi, dryRun)
	case !os.IsNotExist(err):
		return LinkResult{Status: "error", Detail: err.Error()}
	case c != "":
		return linkNew(dst, c, dryRun)
	}
	return LinkResult{Status: "missing", Detail: missing}
}

// linkExisting keeps a regular file or matching link, else relinks or drops; details name the binary that runs.
func linkExisting(t tool, dst, c, missing string, fi os.FileInfo, dryRun bool) LinkResult {
	switch {
	case fi.Mode().IsRegular():
		return LinkResult{Status: "keep", Detail: dst + " (installed here)"}
	case fi.Mode()&os.ModeSymlink == 0:
		return LinkResult{Status: "skip", Detail: dst + " (not a file or link)"}
	case c != "" && readlink(dst) == c:
		return LinkResult{Status: "ok", Detail: c, Link: c}
	case c != "":
		return linkNew(dst, c, dryRun)
	}
	return dropLink(t, dst, missing, dryRun)
}

// linkNew links dst to the PATH candidate c (dry run: reports it only).
func linkNew(dst, c string, dryRun bool) LinkResult {
	suffix := ""
	if npmPrefixFromBinary(c) != "" {
		suffix = " (npm-global)"
	}
	linked := LinkResult{Status: "link", Detail: c + suffix, Link: c}
	if dryRun {
		return linked
	}
	switch kept, err := replaceLink(dst, c); {
	case err != nil:
		return LinkResult{Status: "error", Detail: err.Error()}
	case kept:
		// dst became a regular file between the check above and the rename: keep it, not the link.
		return LinkResult{Status: "keep", Detail: dst + " (installed here)"}
	default:
		return linked
	}
}

// dropLink handles a link with no PATH/local-bin candidate.
func dropLink(t tool, dst, missing string, dryRun bool) LinkResult {
	// A symlink to a real, executable, non-shim target is the user's own link, kept; a dangling or shim link is removed.
	if _, err := paths.AgentBin(t.Name); err == nil {
		target := readlink(dst)
		return LinkResult{Status: "keep", Detail: target + " (existing link)", Link: target}
	}
	removed := LinkResult{Status: "remove", Detail: dst + "; " + missing}
	if dryRun {
		return removed
	}
	switch kept, err := removeUnlessFile(dst); {
	case err != nil:
		return LinkResult{Status: "error", Detail: err.Error()}
	case kept:
		return LinkResult{Status: "keep", Detail: dst + " (installed here)"}
	}
	return removed
}

// removeUnlessFile removes dst under the bin lock; kept=true when a direct install now occupies dst.
func removeUnlessFile(dst string) (kept bool, err error) {
	err = withBinLock(filepath.Dir(dst), func() error {
		if fi, lerr := os.Lstat(dst); lerr == nil && fi.Mode().IsRegular() {
			kept = true
			return nil
		}
		return os.Remove(dst)
	})
	return kept, err
}

// linkCandidate is the agent's PATH entry made absolute (unresolved, so updaters follow), else ~/.local/bin, else "".
func linkCandidate(t tool) string {
	if t.Name == agentid.Pi { // Pi's own pinned install, never a stray PATH copy
		own := filepath.Join(piPrefix(), "node_modules", ".bin", "pi")
		if _, err := os.Stat(own); err != nil {
			return ""
		}
		return own
	}
	if c, err := paths.LookPathReal(t.Binary); err == nil {
		abs, aerr := filepath.Abs(c) // a relative PATH entry would make the symlink target resolve from bin/
		if aerr != nil {
			return ""
		}
		return abs
	}
	local := localBinDir()
	if local == "" {
		return ""
	}
	c := filepath.Join(local, t.Binary)
	if fi, err := os.Stat(c); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
		return c
	}
	return ""
}

func readlink(p string) string {
	target, _ := os.Readlink(p)
	return target
}

// replaceLink atomically links dst to target under the bin lock; kept=true leaves a regular file (direct install).
func replaceLink(dst, target string) (kept bool, err error) {
	err = withBinLock(filepath.Dir(dst), func() error {
		switch fi, lerr := os.Lstat(dst); {
		case lerr == nil && fi.Mode().IsRegular():
			kept = true
			return nil
		case lerr != nil && !os.IsNotExist(lerr):
			return lerr
		}
		return paths.SwapSymlink(target, dst)
	})
	return kept, err
}
