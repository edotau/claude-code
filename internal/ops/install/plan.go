// Package install plans and applies the build, binary install, settings seed and symlinks of one checkout.
package install

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// Status is the planned action of a step before Apply and its outcome after.
type Status string

// Planned actions (Plan) and outcomes (Apply); Absent and Skipped match in both; Unchanged keeps an identical file.
const (
	Install   Status = "install"
	Replace   Status = "replace"
	Keep      Status = "keep"
	Absent    Status = "absent"
	Skipped   Status = "skipped"
	Installed Status = "installed"
	Replaced  Status = "replaced"
	Unchanged Status = "unchanged"
	Kept      Status = "kept"
	Failed    Status = "failed"
)

// Kind names what a step does.
type Kind string

// Step kinds, in the order Plan emits them.
const (
	KindBuild    Kind = "build"
	KindCodesign Kind = "codesign"
	KindMods     Kind = "mods"
	KindSettings Kind = "settings"
	KindIndex    Kind = "index"
	KindHooks    Kind = "hooks"
	KindLink     Kind = "link"
	KindPlugin   Kind = "plugin"
)

// Step is one planned action and, after Apply, its result; Name is the cmd dir, Open the unfixed hook wiring findings.
type Step struct {
	Kind     Kind
	Name     string
	Path     string
	Target   string
	Status   Status
	Reason   string
	Open     []string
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

// Options points the install at any directories; Binaries defaults to the three harness binaries, Plugins to none.
type Options struct {
	Root          string
	BinDir        string
	ConfigDir     string
	CodesignID    string
	Binaries      []Binary
	Links         []Link
	Replace       bool
	Force         bool
	SkipBuild     bool
	tree          *headTree
	BackupDir     string
	GoCommand     string
	SeedContent   []byte
	AgentHooks    []AgentHooks
	Plugins       []string
	SemanticTable bool
}

func (o Options) binaries() []Binary {
	if len(o.Binaries) > 0 {
		return o.Binaries
	}
	return []Binary{{"claude-code", "claude-code"}, {"hookd", ".hookd"}, {"rtkwrap", ".rtkwrap"}}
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
	steps = append(steps, planMods(o)...)
	steps = append(steps, planSettings(o))
	steps = append(steps, planPlugins(o)...)
	steps = append(steps, planIndexes(o)...)
	steps = append(steps, planSemanticTable(o)...)
	steps = append(steps, planAgentHooks(context.Background(), o)...)
	return append(steps, PlanLinks(o.Root, o.Links, o.Replace)...)
}

func planBuild(o Options, b Binary) []Step {
	name, path := b.Cmd, filepath.Join(o.BinDir, b.Name)
	if info, err := os.Stat(filepath.Join(o.Root, "cmd", name)); err != nil || !info.IsDir() {
		return []Step{{Kind: KindBuild, Name: name, Path: path, Status: Absent, Reason: "no cmd/" + name + " directory"}}
	}
	build := Step{Kind: KindBuild, Name: name, Path: path}
	if o.SkipBuild {
		src := filepath.Join(o.Root, "bin", b.Name)
		if _, err := os.Stat(src); err != nil {
			return []Step{{Kind: KindBuild, Name: name, Path: path, Status: Absent, Reason: "prebuilt binary missing: " + src}}
		}
		if filepath.Clean(src) == filepath.Clean(path) {
			build.Status, build.Reason = Unchanged, "prebuilt"
		} else {
			build.Status, build.Reason = buildAction(classify(o.Root, path), o.Replace)
		}
	} else {
		build.Status, build.Reason = buildAction(classify(o.Root, path), o.Replace)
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

// buildAction decides a binary's step; replacing this install's own file needs no note, a foreign target gets one.
func buildAction(own owner, replace bool) (Status, string) {
	switch {
	case !own.exists:
		return Install, ""
	case own.ours:
		return Replace, ""
	case replace:
		return Replace, own.reason
	}
	return Keep, own.reason
}

// ownerFile is why an existing settings.json stays: install adds what it lacks and never changes a value set in it.
const ownerFile = "settings.json exists; its set values stay"

func planSettings(o Options) Step {
	path := filepath.Join(o.ConfigDir, "settings.json")
	step := Step{Kind: KindSettings, Path: path, Status: Install}
	if _, err := os.Lstat(path); err == nil {
		step.Status = Keep
		reconcileHooks(context.Background(), o, &step, false)
		reconcileLayers(context.Background(), o, &step, false)
		if o.Force {
			step.Status, step.Reason = Replace, "previous file is backed up first"
		}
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
