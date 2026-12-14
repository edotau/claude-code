package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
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

// storageAgentLabel names the macOS LaunchAgent that keeps the encrypted archive remote mounted in the login session.
const storageAgentLabel = "com.claude-code.storage"

// storageSystemdUnit names the Linux systemd --user unit that keeps the encrypted archive remote mounted at login.
const storageSystemdUnit = "claude-code-storage"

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
			{Name: "serve", Group: "MOUNT", Summary: "run rclone mount/nfsmount in the foreground", Run: runStorageServe, Unlisted: true},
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
	Unit    string `json:"unit,omitempty"`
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
	home, err := os.UserHomeDir()
	switch {
	case runtime.GOOS == "darwin":
		if err == nil {
			st.Plist = host.PlistPath(home, storageAgentLabel)
		}
		st.Agent = "not loaded"
		if host.Loaded(ctx, storageAgentTarget()) {
			st.Agent = "loaded"
		}
	case runtime.GOOS == "linux" && host.SystemdAvailable(ctx):
		if err == nil {
			st.Unit = host.UnitPath(home, storageSystemdUnit)
		}
		st.Agent = "not loaded"
		if host.UnitLoaded(ctx, storageSystemdUnit) {
			st.Agent = "loaded"
		}
	}
	return st
}

func storageServiceLabel() string {
	if runtime.GOOS == "linux" {
		return storageSystemdUnit + ".service"
	}
	return storageAgentLabel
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
		st.Remote, st.Dir, mounted, st.Agent, storageServiceLabel())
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

// runStorageServe execs rclone in this process, so launchd/systemd's stop signal reaches rclone and unmounts cleanly.
func runStorageServe(ctx context.Context, args []string, streams verb.IO) int {
	a, code := parseStorageArgs("serve", args, streams)
	if code != -1 {
		return code
	}
	t, err := resolveStorage(a)
	if err != nil {
		return verb.FailRuntime(streams, "storage serve", err)
	}
	bin, err := ensureStorageDeps(ctx)
	if err != nil {
		return verb.FailRuntime(streams, "storage serve", err)
	}
	env, err := bank.RcloneEnv(ctx, t.cfg, filepath.Join(paths.StateDir(), "vault-v1.db"))
	if err != nil {
		return verb.FailRuntime(streams, "storage serve", err)
	}
	env = ensureServicePathEnv(env, filepath.Dir(bin))
	if err := os.MkdirAll(t.Dir, 0o755); err != nil {
		return verb.FailRuntime(streams, "storage serve", err)
	}
	argv := append([]string{bin}, storageRcloneArgs(t)...)
	return verb.FailRuntime(streams, "storage serve", syscall.Exec(bin, argv, env))
}

func ensureStorageDeps(ctx context.Context) (string, error) {
	bin, err := host.EnsureTool(ctx, paths.ConfigDir(), "rclone")
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "linux" {
		if err := ensureLinuxFusermount(ctx); err != nil {
			return "", err
		}
	}
	return bin, nil
}

func ensureLinuxFusermount(ctx context.Context) error {
	if p, _ := host.ResolveTool("fusermount3"); p != "" {
		return nil
	}
	if p, _ := host.ResolveTool("fusermount"); p != "" {
		return nil
	}
	_, err := host.EnsureTool(ctx, paths.ConfigDir(), "fusermount3")
	return err
}

func ensureServicePathEnv(env []string, extraDir string) []string {
	home, _ := os.UserHomeDir()
	svcPath := host.ServicePath(home)
	if extraDir != "" && !strings.Contains(svcPath, extraDir) {
		svcPath = extraDir + string(os.PathListSeparator) + svcPath
	}
	out := make([]string, 0, len(env)+1)
	found := false
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			found = true
			if val := strings.TrimPrefix(kv, "PATH="); val != "" {
				out = append(out, "PATH="+val+string(os.PathListSeparator)+svcPath)
				continue
			}
			out = append(out, "PATH="+svcPath)
			continue
		}
		out = append(out, kv)
	}
	if !found {
		out = append(out, "PATH="+svcPath)
	}
	return out
}

// storageRcloneArgs always mounts read-only; macOS uses userspace nfsmount, Linux uses unprivileged FUSE mount.
func storageRcloneArgs(t storageTarget) []string {
	sub := "nfsmount"
	if runtime.GOOS == "linux" {
		sub = "mount"
	}
	args := []string{sub, t.Remote, t.Dir, "--read-only",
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
	if _, err := ensureStorageDeps(ctx); err != nil {
		return verb.FailRuntime(streams, "storage mount", err)
	}
	var note string
	switch {
	case runtime.GOOS == "darwin":
		note, err = loadStorageAgent(ctx, t)
	case runtime.GOOS == "linux" && host.SystemdAvailable(ctx):
		note, err = loadStorageSystemd(ctx, t)
	default:
		err = fmt.Errorf("login services require macOS launchd or Linux systemd --user; run `claude-code storage serve` here: %w",
			host.ErrUnsupported)
	}
	if err != nil {
		return verb.FailRuntime(streams, "storage mount", err)
	}
	waitStorageMount(ctx, t.Dir, true)
	return writeStorageStatus(streams, a.format, readStorageStatus(ctx, t, note))
}

func storageServeArgs(t storageTarget) []string {
	return []string{filepath.Join(paths.ConfigDir(), "bin", "claude-code"), "storage", "serve", "--remote", t.Remote, "--dir", t.Dir}
}

// loadStorageAgent writes the plist when it differs and (re)loads it; a current, loaded agent is kicked if unmounted.
func loadStorageAgent(ctx context.Context, t storageTarget) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	path := host.PlistPath(home, storageAgentLabel)
	log := filepath.Join(paths.StateDir(), "storage.log")
	data, err := host.RenderPlist(host.AgentPlist{
		Label: storageAgentLabel, ProgramArguments: storageServeArgs(t), RunAtLoad: true, KeepAlive: true,
		EnvironmentVariables: map[string]string{"PATH": host.ServicePath(home)},
		StandardOutPath:      log, StandardErrorPath: log,
	})
	if err != nil {
		return "", err
	}
	changed, err := writeStorageUnitFile(path, data)
	if err != nil {
		return "", err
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

func loadStorageSystemd(ctx context.Context, t storageTarget) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	path := host.UnitPath(home, storageSystemdUnit)
	data, err := host.RenderUnit(host.SystemdUnit{
		Name:        storageSystemdUnit,
		Description: "claude-code read-only encrypted archive mount",
		ExecStart:   storageServeArgs(t),
		Environment: map[string]string{"PATH": host.ServicePath(home)},
		LogPath:     filepath.Join(paths.StateDir(), "storage.log"),
		Restart:     true,
	})
	if err != nil {
		return "", err
	}
	changed, err := writeStorageUnitFile(path, data)
	if err != nil {
		return "", err
	}
	loaded := host.UnitLoaded(ctx, storageSystemdUnit)
	if loaded && !changed && storageMounted(ctx, t.Dir) {
		return "already mounted", nil
	}
	if loaded {
		return "restarted " + storageSystemdUnit + ".service", host.RestartUnit(ctx, storageSystemdUnit)
	}
	return "enabled " + storageSystemdUnit + ".service; it mounts again at every login", host.EnableUnit(ctx, storageSystemdUnit)
}

func writeStorageUnitFile(path string, data []byte) (bool, error) {
	have, _ := os.ReadFile(path)
	if bytes.Equal(have, data) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	return true, os.WriteFile(path, data, 0o644)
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
	note, err := unloadStorageService(ctx)
	if err != nil {
		return verb.FailRuntime(streams, "storage unmount", err)
	}
	if !waitStorageMount(ctx, t.Dir, false) {
		// The service's rclone unmounts on SIGTERM; a mount started by hand is unmounted directly.
		if err := unmountStorageDir(ctx, t.Dir); err != nil {
			return verb.FailRuntime(streams, "storage unmount", err)
		}
	}
	return writeStorageStatus(streams, a.format, readStorageStatus(ctx, t, note))
}

func unloadStorageService(ctx context.Context) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "agent was not loaded", nil
	}
	if runtime.GOOS == "darwin" {
		return unloadStorageDarwin(ctx, home)
	}
	if runtime.GOOS == "linux" && host.SystemdAvailable(ctx) {
		return unloadStorageSystemd(ctx, home)
	}
	return "agent was not loaded", nil
}

func unloadStorageDarwin(ctx context.Context, home string) (string, error) {
	note := "agent was not loaded"
	path := host.PlistPath(home, storageAgentLabel)
	if host.Loaded(ctx, storageAgentTarget()) {
		if err := host.Bootout(ctx, fmt.Sprintf("gui/%d", os.Getuid()), path); err != nil {
			return "", err
		}
		note = "stopped " + storageAgentLabel
	}
	if err := os.Remove(path); err == nil {
		note += "; removed its plist, so it stays off at login"
	}
	return note, nil
}

func unloadStorageSystemd(ctx context.Context, home string) (string, error) {
	note := "agent was not loaded"
	path := host.UnitPath(home, storageSystemdUnit)
	if host.UnitLoaded(ctx, storageSystemdUnit) {
		if err := host.DisableUnit(ctx, storageSystemdUnit); err != nil {
			return "", err
		}
		note = "stopped " + storageSystemdUnit + ".service"
	}
	if err := os.Remove(path); err == nil {
		note += "; removed its unit, so it stays off at login"
	}
	return note, nil
}

func unmountStorageDir(ctx context.Context, dir string) error {
	if runtime.GOOS == "linux" {
		if bin, _ := host.ResolveTool("fusermount3"); bin != "" {
			if _, err := proc.Run(ctx, proc.Spec{Name: bin, Args: []string{"-u", dir}}); err == nil {
				return nil
			}
		}
		if bin, _ := host.ResolveTool("fusermount"); bin != "" {
			if _, err := proc.Run(ctx, proc.Spec{Name: bin, Args: []string{"-u", dir}}); err == nil {
				return nil
			}
		}
	}
	_, err := proc.Run(ctx, proc.Spec{Name: "umount", Args: []string{dir}})
	return err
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
