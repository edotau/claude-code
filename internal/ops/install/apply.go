package install

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Apply runs Plan and returns one result per step; a failed step does not stop later ones.
func Apply(ctx context.Context, o Options) []Step {
	return execute(ctx, o, Plan(o))
}

// ApplyLinks plans and applies only the given links.
func ApplyLinks(ctx context.Context, root string, links []Link, replace bool) []Step {
	return execute(ctx, Options{Root: root}, PlanLinks(root, links, replace))
}

func execute(ctx context.Context, o Options, steps []Step) []Step {
	for i := range steps {
		start := time.Now()
		run(ctx, o, &steps[i], steps[:i])
		steps[i].Duration = time.Since(start)
	}
	return steps
}

func run(ctx context.Context, o Options, s *Step, prior []Step) {
	switch s.Status {
	case Absent, Skipped, Unchanged:
		return
	case Keep:
		s.Status = Kept
		switch s.Kind {
		case KindSettings:
			reconcileHooks(ctx, o, s, true)
		case KindPlugin:
			if err := dropUserPlugin(o, s); err != nil {
				s.Status, s.Reason = Failed, err.Error()
			}
		}
		return
	}
	if s.Kind == KindCodesign {
		// planBuild always puts a codesign step directly after its build step; SkipBuild still signs prebuilt binaries.
		if bin := prior[len(prior)-1].Status; bin != Installed && bin != Replaced && (!o.SkipBuild || bin != Unchanged) {
			s.Status, s.Reason = Skipped, "binary "+string(bin)
			return
		}
	}
	var err error
	switch s.Kind {
	case KindBuild:
		err = build(ctx, o, s)
	case KindCodesign:
		err = codesign(ctx, o.CodesignID, s)
	case KindSettings:
		err = seedSettings(ctx, o, s)
	case KindIndex:
		err = buildIndex(ctx, o, s)
	case KindHooks:
		err = syncAgentHooks(ctx, o, s)
	case KindLink:
		err = link(s)
	case KindPlugin:
		err = installPlugin(ctx, o, s)
	}
	finish(s, err)
}

func finish(s *Step, err error) {
	switch {
	case err != nil:
		s.Status, s.Reason = Failed, err.Error()
	case s.Status == Keep:
		s.Status = Kept
	case s.Status == Unchanged, s.Status == Skipped:
	case s.Status == Replace:
		s.Status = Replaced
	default:
		s.Status = Installed
	}
}

// build compiles cmd/<name> into a staging file beside the target and renames it into place.
func build(ctx context.Context, o Options, s *Step) error {
	if err := os.MkdirAll(o.BinDir, 0o755); err != nil {
		return err
	}
	if o.SkipBuild {
		return installPrebuilt(o, s)
	}
	goCmd := o.GoCommand
	if goCmd == "" {
		goCmd = "go"
	}
	staging := filepath.Join(o.BinDir, "."+s.Name+".staging")
	defer func() { _ = os.Remove(staging) }()
	// Seeded with the installed binary, go finds the output up to date and skips the link, most of the build time.
	reuse := s.Status == Replace && !o.Force
	if reuse {
		if err := copyFile(s.Path, staging); err != nil {
			return err
		}
	}
	// The same flags as the Makefile, so make compile and this install produce identical files.
	cmd := exec.CommandContext(ctx, goCmd, "build", "-trimpath", "-ldflags=-s -w", "-o", staging, "./cmd/"+s.Name)
	cmd.Dir = o.Root
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go build: %w: %s", err, tail(out))
	}
	info, err := os.Stat(staging)
	if err != nil {
		return err
	}
	s.Bytes = info.Size()
	if reuse {
		same, err := sameContent(staging, s.Path)
		if err != nil {
			return err
		}
		if same {
			// Leaving the file in place keeps its inode and signature, so macOS does not re-notify.
			s.Status = Unchanged
			return nil
		}
	}
	return os.Rename(staging, s.Path)
}

func installPrebuilt(o Options, s *Step) error {
	src := filepath.Join(o.Root, "bin", filepath.Base(s.Path))
	if filepath.Clean(src) == filepath.Clean(s.Path) {
		info, err := os.Stat(s.Path)
		if err != nil {
			return err
		}
		s.Bytes, s.Status = info.Size(), Unchanged
		return nil
	}
	staging := filepath.Join(o.BinDir, "."+s.Name+".staging")
	defer func() { _ = os.Remove(staging) }()
	if err := copyFile(src, staging); err != nil {
		return fmt.Errorf("prebuilt %s: %w", src, err)
	}
	info, err := os.Stat(staging)
	if err != nil {
		return err
	}
	s.Bytes = info.Size()
	if s.Status == Replace && !o.Force {
		if same, err := sameContent(staging, s.Path); err == nil && same {
			s.Status = Unchanged
			return nil
		}
	}
	return os.Rename(staging, s.Path)
}

func codesign(ctx context.Context, identity string, s *Step) error {
	out, err := exec.CommandContext(ctx, "codesign", "--force", "--sign", identity, s.Path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("codesign: %w: %s", err, tail(out))
	}
	if info, err := os.Stat(s.Path); err == nil {
		s.Bytes = info.Size()
	}
	return nil
}

func tail(out []byte) string {
	text := strings.TrimSpace(string(out))
	if len(text) > 400 {
		text = text[len(text)-400:]
	}
	return text
}
