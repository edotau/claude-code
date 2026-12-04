// Package install plans and applies the build, binary install, settings seed and symlinks of one checkout.
package install

import (
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// Status is the planned action of a step before Apply and its outcome after.
type Status string

// Planned actions (Plan) and outcomes (Apply); Absent and Skipped are the same in both.
const (
	Install   Status = "install"
	Replace   Status = "replace"
	Keep      Status = "keep"
	Absent    Status = "absent"
	Skipped   Status = "skipped"
	Installed Status = "installed"
	Replaced  Status = "replaced"
	Kept      Status = "kept"
	Failed    Status = "failed"
)

// Kind names what a step does.
type Kind string

// Step kinds, in the order Plan emits them.
const (
	KindBuild    Kind = "build"
	KindCodesign Kind = "codesign"
	KindSettings Kind = "settings"
	KindLink     Kind = "link"
)

// Step is one planned action and, after Apply, its result.
type Step struct {
	Kind     Kind
	Name     string // cmd directory for build and codesign steps
	Path     string // file or link written
	Target   string // link target
	Status   Status
	Reason   string
	Bytes    int64
	Duration time.Duration
}

// Binary maps one cmd directory to the file name it is installed under.
type Binary struct {
	Cmd  string
	Name string
}

// Link is one symlink to create; the caller decides which links exist.
type Link struct {
	Path   string
	Target string
}

// Options points the install at any directories.
type Options struct {
	Root        string   // repository being installed
	BinDir      string   // receives one executable per binary
	ConfigDir   string   // receives a starter settings.json when none exists
	CodesignID  string   // macOS only; empty skips signing
	Binaries    []Binary // default is the three harness binaries under their installed names
	Links       []Link
	Replace     bool // replace targets that belong to another install
	GoCommand   string
	SeedContent []byte // default is generated: hook bindings from the hook binary plus the status line
}

func (o Options) binaries() []Binary {
	if len(o.Binaries) > 0 {
		return o.Binaries
	}
	// The hook and wrapper install as dot files so they stay out of shell completion beside claude-code.
	return []Binary{{"claude-code", "claude-code"}, {"harness-hook", ".hookd"}, {"rtkwrap", ".rtkwrap"}}
}

// installedPath is where the binary built from cmd/<cmd> is installed.
func (o Options) installedPath(cmd string) string {
	for _, b := range o.binaries() {
		if b.Cmd == cmd {
			return filepath.Join(o.BinDir, b.Name)
		}
	}
	return filepath.Join(o.BinDir, cmd)
}

// Plan returns the ordered steps Apply would take, without changing anything.
func Plan(o Options) []Step {
	var steps []Step
	for _, b := range o.binaries() {
		steps = append(steps, planBuild(o, b)...)
	}
	steps = append(steps, planSettings(o))
	return append(steps, PlanLinks(o.Root, o.Links, o.Replace)...)
}

func planBuild(o Options, b Binary) []Step {
	name, path := b.Cmd, filepath.Join(o.BinDir, b.Name)
	if info, err := os.Stat(filepath.Join(o.Root, "cmd", name)); err != nil || !info.IsDir() {
		return []Step{{Kind: KindBuild, Name: name, Path: path, Status: Absent, Reason: "no cmd/" + name + " directory"}}
	}
	own := classify(o.Root, path)
	build := Step{Kind: KindBuild, Name: name, Path: path, Status: Install}
	switch {
	case own.exists && !own.ours && !o.Replace:
		build.Status, build.Reason = Keep, own.reason
	case own.exists:
		build.Status, build.Reason = Replace, own.reason
	}
	steps := []Step{build}
	if o.CodesignID != "" {
		sign := Step{Kind: KindCodesign, Name: name, Path: path, Status: Install}
		if runtime.GOOS != "darwin" {
			sign.Status, sign.Reason = Skipped, "codesign runs on macOS only"
		} else if build.Status == Keep {
			sign.Status, sign.Reason = Keep, "binary kept"
		}
		steps = append(steps, sign)
	}
	return steps
}

func planSettings(o Options) Step {
	path := filepath.Join(o.ConfigDir, "settings.json")
	step := Step{Kind: KindSettings, Path: path, Status: Install}
	if _, err := os.Lstat(path); err == nil {
		step.Status, step.Reason = Keep, "settings.json exists; owner-edited, never rewritten"
	}
	return step
}

// PlanLinks returns one step per link: install, replace, or keep with the reason.
func PlanLinks(root string, links []Link, replace bool) []Step {
	steps := make([]Step, 0, len(links))
	for _, l := range links {
		step := Step{Kind: KindLink, Path: l.Path, Target: l.Target, Status: Install}
		own := classify(root, l.Path)
		if own.link && own.linkTarget == l.Target {
			step.Status, step.Reason = Keep, "already points at target"
		} else if own.exists {
			step.Status, step.Reason = Replace, own.reason
			if (!own.ours && !replace) || own.dir {
				step.Status = Keep
			}
		}
		steps = append(steps, step)
	}
	return steps
}
