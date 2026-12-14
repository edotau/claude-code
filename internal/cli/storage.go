package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/platform/host"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/verb"
)

// storageAgentLabel names the LaunchAgent that keeps the encrypted archive remote mounted in the login session.
const storageAgentLabel = "com.claude-code.storage"

// storageMountWait bounds how long mount and unmount wait for the mount table to change.
const storageMountWait = 20 * time.Second

// NewStorageVerb returns the top-level "storage" verb: the encrypted archive remote, mounted read-only.
func NewStorageVerb() verb.Verb {
	return verb.FromSpec("mount the encrypted Drive vault read-only: status, mount, unmount", storageSpec)
}

func storageSpec() verb.Spec {
	return verb.Spec{
		Name:       "storage",
		Synopsis:   []string{"[status|mount|unmount] [flags]"},
		ValueFlags: []string{"remote", "dir", "format"},
		Commands: []verb.Command{
			{Name: "status", Group: "MOUNT", Summary: "show the remote, mount point, login agent and mount state", Run: runStorageStatus},
			{Name: "mount", Group: "MOUNT", Summary: "install the login agent and mount the remote read-only", Run: runStorageMount},
			{Name: "unmount", Group: "MOUNT", Summary: "stop and remove the login agent, then unmount", Run: runStorageUnmount},
			{Name: "serve", Group: "MOUNT", Summary: "run rclone nfsmount in the foreground", Run: runStorageServe, Unlisted: true},
		},
		Notes: []string{
			"The remote defaults to the parent of MEMORY_ARCHIVE_REMOTE in state/memory/.env",
			"(gdrive_crypt:vault/memory-archive mounts gdrive_crypt:vault); the rclone config password",
			"comes from the vault key MEMORY_ARCHIVE_VAULT_KEY. The mount is always read-only.",
		},
		Fallback: runStorageStatus,
	}
}

type storageArgs struct{ remote, dir, format string }

// storageTarget is one resolved mount: the archive config supplies the vault key and rclone config path.
type storageTarget struct {
	cfg    bank.ArchiveConfig
	Remote string `json:"remote"`
	Dir    string `json:"dir"`
}

type storageStatus struct {
	storageTarget
	Mounted bool   `json:"mounted"`
	Agent   string `json:"agent"`
	Plist   string `json:"plist,omitempty"`
	Note    string `json:"note,omitempty"`
}

func parseStorageArgs(name string, args []string, streams verb.IO) (storageArgs, int) {
	fs := flag.NewFlagSet("storage "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var a storageArgs
	fs.StringVar(&a.remote, "remote", "", "rclone remote to mount (default: parent of MEMORY_ARCHIVE_REMOTE)")
	fs.StringVar(&a.dir, "dir", "", "mount point (default ~/DriveVault)")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "[flags]"))
	if code != -1 {
		return a, code
	}
	return a, verb.CheckTextJSON(streams, "storage "+name, pos, a.format)
}

func resolveStorage(a storageArgs) (storageTarget, error) {
	cfg, err := bank.LoadArchiveConfig("", false)
	if err != nil {
		return storageTarget{}, err
	}
	remote := a.remote
	if remote == "" {
		remote = archiveRoot(cfg.Remote)
	}
	if remote == "" {
		return storageTarget{}, errors.New("no remote: set MEMORY_ARCHIVE_REMOTE in state/memory/.env or pass --remote")
	}
	dir := a.dir
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return storageTarget{}, err
		}
		dir = filepath.Join(home, "DriveVault")
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return storageTarget{}, err
	}
	return storageTarget{cfg: cfg, Remote: remote, Dir: dir}, nil
}

// archiveRoot is the parent folder of an rclone path: "gdrive_crypt:vault/memory-archive" gives "gdrive_crypt:vault".
func archiveRoot(remote string) string {
	name, rest, ok := strings.Cut(strings.TrimSpace(remote), ":")
	if !ok || name == "" {
		return ""
	}
	rest = strings.Trim(rest, "/")
	if i := strings.LastIndex(rest, "/"); i >= 0 {
		return name + ":" + rest[:i]
	}
	return name + ":"
}

func runStorageStatus(ctx context.Context, args []string, streams verb.IO) int {
	a, code := parseStorageArgs("status", args, streams)
	if code != -1 {
		return code
	}
	t, err := resolveStorage(a)
	if err != nil {
		return verb.FailRuntime(streams, "storage status", err)
	}
	return writeStorageStatus(streams, a.format, readStorageStatus(ctx, t, ""))
}

func readStorageStatus(ctx context.Context, t storageTarget, note string) storageStatus {
	st := storageStatus{storageTarget: t, Mounted: storageMounted(ctx, t.Dir), Agent: "unsupported", Note: note}
	if runtime.GOOS != "darwin" {
		return st
	}
	if home, err := os.UserHomeDir(); err == nil {
		st.Plist = host.PlistPath(home, storageAgentLabel)
	}
	st.Agent = "not loaded"
	if host.Loaded(ctx, storageAgentTarget()) {
		st.Agent = "loaded"
	}
	return st
}

func writeStorageStatus(streams verb.IO, format string, st storageStatus) int {
	if format == "json" {
		return verb.WriteJSONExit(streams, st)
	}
	mounted := "no"
	if st.Mounted {
		mounted = "yes (read-only)"
	}
	fmt.Fprintf(streams.Out, "remote   %s\ndir      %s\nmounted  %s\nagent    %s (%s)\n",
		st.Remote, st.Dir, mounted, st.Agent, storageAgentLabel)
	if st.Note != "" {
		fmt.Fprintln(streams.Out, st.Note)
	}
	return verb.ExitOK
}

func storageAgentTarget() string { return fmt.Sprintf("gui/%d/%s", os.Getuid(), storageAgentLabel) }

// storageMounted reads the mount table; `mount` lists "<source> on <dir> (<type>, ...)" on macOS and Linux.
func storageMounted(ctx context.Context, dir string) bool {
	res, err := proc.Run(ctx, proc.Spec{Name: "mount"})
	if err != nil {
		return false
	}
	return bytes.Contains(res.Stdout, []byte(" on "+dir+" ("))
}

// runStorageServe execs rclone in this process, so launchd's stop signal reaches rclone and it unmounts cleanly.
func runStorageServe(ctx context.Context, args []string, streams verb.IO) int {
	a, code := parseStorageArgs("serve", args, streams)
	if code != -1 {
		return code
	}
	t, err := resolveStorage(a)
	if err != nil {
		return verb.FailRuntime(streams, "storage serve", err)
	}
	bin, err := exec.LookPath("rclone")
	if err != nil {
		return verb.FailRuntime(streams, "storage serve", err)
	}
	env, err := bank.RcloneEnv(ctx, t.cfg, filepath.Join(paths.StateDir(), "vault-v1.db"))
	if err != nil {
		return verb.FailRuntime(streams, "storage serve", err)
	}
	if err := os.MkdirAll(t.Dir, 0o755); err != nil {
		return verb.FailRuntime(streams, "storage serve", err)
	}
	argv := append([]string{bin}, storageRcloneArgs(t)...)
	return verb.FailRuntime(streams, "storage serve", syscall.Exec(bin, argv, env))
}

// storageRcloneArgs always mounts read-only so nothing in the archive can be changed or deleted through it.
func storageRcloneArgs(t storageTarget) []string {
	args := []string{"nfsmount", t.Remote, t.Dir, "--read-only",
		"--vfs-cache-mode", "full", "--vfs-cache-max-size", "60G", "--dir-cache-time", "1h", "--log-level", "INFO"}
	if t.cfg.RcloneConfig != "" {
		args = append([]string{"--config", t.cfg.RcloneConfig}, args...)
	}
	return args
}

func runStorageMount(ctx context.Context, args []string, streams verb.IO) int {
	a, code := parseStorageArgs("mount", args, streams)
	if code != -1 {
		return code
	}
	t, err := resolveStorage(a)
	if err != nil {
		return verb.FailRuntime(streams, "storage mount", err)
	}
	if runtime.GOOS != "darwin" {
		return verb.FailRuntime(streams, "storage mount",
			fmt.Errorf("login agents are macOS only; run `claude-code storage serve` here: %w", host.ErrUnsupported))
	}
	note, err := loadStorageAgent(ctx, t)
	if err != nil {
		return verb.FailRuntime(streams, "storage mount", err)
	}
	waitStorageMount(ctx, t.Dir, true)
	return writeStorageStatus(streams, a.format, readStorageStatus(ctx, t, note))
}

// loadStorageAgent writes the plist when it differs and (re)loads it; a current, loaded agent is kicked if unmounted.
func loadStorageAgent(ctx context.Context, t storageTarget) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	path := host.PlistPath(home, storageAgentLabel)
	log := filepath.Join(paths.StateDir(), "storage.log")
	args := []string{filepath.Join(paths.ConfigDir(), "bin", "claude-code"), "storage", "serve", "--remote", t.Remote, "--dir", t.Dir}
	data, err := host.RenderPlist(host.AgentPlist{
		Label: storageAgentLabel, ProgramArguments: args, RunAtLoad: true, KeepAlive: true,
		EnvironmentVariables: map[string]string{"PATH": "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"},
		StandardOutPath:      log, StandardErrorPath: log,
	})
	if err != nil {
		return "", err
	}
	have, _ := os.ReadFile(path)
	changed := !bytes.Equal(have, data)
	if changed {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			return "", err
		}
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	loaded := host.Loaded(ctx, storageAgentTarget())
	switch {
	case loaded && !changed && storageMounted(ctx, t.Dir):
		return "already mounted", nil
	case loaded && !changed:
		return "restarted the agent", host.Kickstart(ctx, storageAgentTarget(), true)
	case loaded:
		_ = host.Bootout(ctx, domain, path) // a changed plist only takes effect after a reload
	}
	return "loaded " + storageAgentLabel + "; it mounts again at every login", host.Bootstrap(ctx, domain, path)
}

func runStorageUnmount(ctx context.Context, args []string, streams verb.IO) int {
	a, code := parseStorageArgs("unmount", args, streams)
	if code != -1 {
		return code
	}
	t, err := resolveStorage(a)
	if err != nil {
		return verb.FailRuntime(streams, "storage unmount", err)
	}
	note := "agent was not loaded"
	if home, herr := os.UserHomeDir(); herr == nil && runtime.GOOS == "darwin" {
		path := host.PlistPath(home, storageAgentLabel)
		if host.Loaded(ctx, storageAgentTarget()) {
			if err := host.Bootout(ctx, fmt.Sprintf("gui/%d", os.Getuid()), path); err != nil {
				return verb.FailRuntime(streams, "storage unmount", err)
			}
			note = "stopped " + storageAgentLabel
		}
		if err := os.Remove(path); err == nil {
			note += "; removed its plist, so it stays off at login"
		}
	}
	if !waitStorageMount(ctx, t.Dir, false) {
		// The agent's rclone unmounts on SIGTERM; a mount started by hand is unmounted directly.
		if _, err := proc.Run(ctx, proc.Spec{Name: "umount", Args: []string{t.Dir}}); err != nil {
			return verb.FailRuntime(streams, "storage unmount", err)
		}
	}
	return writeStorageStatus(streams, a.format, readStorageStatus(ctx, t, note))
}

// waitStorageMount polls the mount table until it shows want or the wait runs out; it reports whether it did.
func waitStorageMount(ctx context.Context, dir string, want bool) bool {
	deadline := time.Now().Add(storageMountWait)
	for {
		if storageMounted(ctx, dir) == want {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		time.Sleep(500 * time.Millisecond)
	}
}
