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

// Planned actions (Plan) and outcomes (Apply); Absent and Skipped are the same in both.
const (
	Install   Status = "install"
	Replace   Status = "replace"
	Keep      Status = "keep"
	Absent    Status = "absent"
	Skipped   Status = "skipped"
	Installed Status = "installed"
	Replaced  Status = "replaced"
	Unchanged Status = "unchanged" // the fresh build is byte-identical to the installed file, which stays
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

// Step is one planned action and, after Apply, its result.
type Step struct {
	Kind     Kind
	Name     string // cmd directory for build and codesign steps
	Path     string // file or link written
	Target   string // link target
	Status   Status
	Reason   string
	Open     []string // hook wiring findings in an existing settings.json that this run did not fix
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
	Replace     bool      // replace targets that belong to another install
	Force       bool      // rewrite every target this install owns, settings.json included (backed up first)
	SkipBuild   bool      // skip go build and install prebuilt binaries from <Root>/bin
	tree        *headTree // the committed tree this run builds from; set by execute
	BackupDir   string    // receives the previous settings.json before Force rewrites it
	GoCommand   string
	SeedContent []byte       // default is generated: hook bindings from the hook binary plus the status line
	AgentHooks  []AgentHooks // other agents' hook files; each is synced when its agent's directory exists
	Plugins     []string     // Claude Code plugin ids to install (TemplatePlugins); none plans no plugin step
	// SemanticTable plans the pinned static embedding table for the hooks' semantic gate (network on first install).
	SemanticTable bool
}

func (o Options) binaries() []Binary {
	if len(o.Binaries) > 0 {
		return o.Binaries
	}
	// The hook and wrapper install as dot files so they stay out of shell completion beside claude-code.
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
