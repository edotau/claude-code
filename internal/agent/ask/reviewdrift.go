package ask

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/memory"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// driftAtOnce caps the files reviewed at once, so a large docs directory does not start every ask together.
const driftAtOnce = 4

// driftLens is the one lens a directory takes.
const driftLens = "drift"

// conceptDirPath is the absolute directory --concept names, or "" for a file or a missing path.
func conceptDirPath(cwd, concept string) string {
	abs := concept
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(cwd, abs)
	}
	if fi, err := os.Stat(abs); err == nil && fi.IsDir() {
		return abs
	}
	return ""
}

// driftFiles lists the Markdown files under dir, sorted by path.
func driftFiles(dir string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.EqualFold(filepath.Ext(p), ".md") {
			out = append(out, p)
		}
		return err
	})
	if err == nil && len(out) == 0 {
		err = fmt.Errorf("no Markdown files under %s", dir)
	}
	return out, err
}

// driftReportPath is where the directory's combined report goes: the path `memory path reports drift-<dir>` prints.
func driftReportPath(dir string) string {
	return paths.MemorySub("reports", memory.DatedName(driftLens+"-"+filepath.Base(dir), time.Now())+".md")
}

// driftDirError refuses a directory review that is not `--lens drift` in text form; a usage error.
func driftDirError(o ReviewOptions) error {
	switch {
	case o.Lens != driftLens:
		return errors.New("--concept <dir> reviews with --lens drift only: drift is the directory lens")
	case o.Format != "" && o.Format != helptext.Text:
		return errors.New("--concept <dir> prints text; the combined report holds the findings")
	}
	return lensUsageError(o)
}

// driftDirReview is `review --concept <dir> --lens drift`: one drift round per Markdown file on one ledger, one report.
func driftDirReview(name string, o ReviewOptions, dir string) int {
	if err := driftDirError(o); err != nil {
		return helptext.FailUsage("%s review: %v", name, err)
	}
	files, err := driftFiles(dir)
	if err != nil {
		return helptext.FailUsage("%s review: --concept %s: %v", name, o.Concept, err)
	}
	report := driftReportPath(dir)
	if o.DryRun {
		fmt.Printf("review dry-run: %d drift round(s), up to %d at once\n%s\nreport: %s\n",
			len(files), driftAtOnce, strings.Join(files, "\n"), report)
		return 0
	}
	return runDriftDir(name, o, files, report)
}

// runDriftDir reviews the files at once, records one ledger round per file in order and writes the report.
func runDriftDir(name string, o ReviewOptions, files []string, report string) int {
	ctx, cancel := context.WithTimeout(context.Background(), reviewDiffTimeout)
	defer cancel()
	o.Round = cmp.Or(o.Round, "new")
	po := o
	po.Concept = files[0] // prepareLens reads one file; drift is an any-file lens, so no heading gate
	in, err := prepareLens(ctx, po)
	if err != nil {
		return helptext.FailUsage("%s review: %v", name, err)
	}
	st, err := openLensLedger(ctx, in.root, in.cwd, o.Round)
	if err != nil {
		return helptext.Fail("%s review: %v", name, err)
	}
	if o, err = reviewModelOptions(name, o); err != nil {
		return helptext.Fail("%s review: %v", name, err)
	}
	reports := make([][]reviewReport, len(files))
	sem := make(chan struct{}, driftAtOnce)
	var wg sync.WaitGroup
	for i, f := range files {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			reports[i] = runLenses(name, in.lenses, f, o, roundInput{files: in.files, settled: settledBlock(st.Settled)})
		})
	}
	wg.Wait()
	for _, r := range reports {
		if st, err = updateReview(st.ID, func(s *reviewFile) error { s.addRound(r); return nil }); err != nil {
			return helptext.Fail("%s review: %v", name, err)
		}
	}
	if err := writeDriftReport(report, &st); err != nil {
		return helptext.Fail("%s review: report: %v", name, err)
	}
	fmt.Printf("drift: %d file(s) reviewed, ledger %s\nreport: %s\n", len(files), st.ID, report)
	for _, r := range st.Rounds {
		if !r.clean(st.Bar) {
			return providers.ExitFindings
		}
	}
	return 0
}

// writeDriftReport writes the ledger's Markdown report (the one `review round --format md` writes) to path.
func writeDriftReport(path string, st *reviewFile) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return paths.AtomicWrite(path, []byte(st.markdown()), 0o644)
}
