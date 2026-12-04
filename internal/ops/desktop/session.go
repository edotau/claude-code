package desktop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	desktopQuitWait   = 15 * time.Second
	desktopStartGrace = 60 * time.Second
	desktopPoll       = 2 * time.Second
	desktopCmdTimeout = 30 * time.Second
	desktopQuitPoll   = 500 * time.Millisecond
)

// CheckGatewayRoot verifies Desktop's 3P data directory; on macOS with create=true, creates it when Claude.app exists.
func CheckGatewayRoot(root string, create bool) error {
	if info, err := os.Stat(root); err == nil && info.IsDir() {
		return nil
	}
	if create && runtime.GOOS == "darwin" && macAppInstalled() {
		return os.MkdirAll(root, 0o700)
	}
	return fmt.Errorf("open Claude Desktop once first (missing directory %s)", root)
}

func macAppInstalled() bool {
	dirs := []string{"/Applications/Claude.app"}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, "Applications", "Claude.app"))
	}
	for _, d := range dirs {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

// DesktopRunning reports whether the Claude Desktop application process is active.
func DesktopRunning() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		return exec.CommandContext(ctx, "pgrep", "-x", "Claude").Run() == nil
	case "windows":
		out, err := exec.CommandContext(ctx, "cmd.exe", "/c", "tasklist", "/FI", "IMAGENAME eq Claude.exe", "/NH").Output()
		return err == nil && strings.Contains(strings.ToLower(string(out)), "claude.exe")
	}
	return false
}

func runDesktopCmd(name string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), desktopCmdTimeout)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Run()
}

func quitDesktop() error {
	switch runtime.GOOS {
	case "darwin":
		return runDesktopCmd("osascript", "-e", `quit app "Claude"`)
	case "windows":
		return runDesktopCmd("taskkill.exe", "/IM", "Claude.exe")
	}
	return fmt.Errorf("closing Claude Desktop is unsupported on %s", runtime.GOOS)
}

func launchDesktop() error {
	switch runtime.GOOS {
	case "darwin":
		return runDesktopCmd("open", "-a", "Claude")
	}
	return fmt.Errorf("launching Claude Desktop is unsupported on %s", runtime.GOOS)
}

func quitDesktopAndWait() error {
	if !DesktopRunning() {
		return nil
	}
	if err := quitDesktop(); err != nil {
		return fmt.Errorf("quit Claude Desktop: %w", err)
	}
	for deadline := time.Now().Add(desktopQuitWait); time.Now().Before(deadline); time.Sleep(desktopQuitPoll) {
		if !DesktopRunning() {
			return nil
		}
	}
	return fmt.Errorf("desktop is still running after %s", desktopQuitWait)
}

func waitDesktopExit(ctx context.Context) error {
	start := time.Now()
	seen, misses := false, 0
	tick := time.NewTicker(desktopPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		switch {
		case DesktopRunning():
			seen, misses = true, 0
		case seen:
			if misses++; misses >= 2 {
				return nil
			}
		case time.Since(start) > desktopStartGrace:
			return fmt.Errorf("desktop did not start within %s", desktopStartGrace)
		}
	}
}

// RunSession points Claude Desktop at the proxy until ctx ends or Desktop exits, then reverts it.
func RunSession(ctx context.Context, opts GatewayOptions, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	var err error
	if opts.Root == "" {
		if opts.Root, err = GatewayRoot(); err != nil {
			return err
		}
	}
	if err := CheckGatewayRoot(opts.Root, true); err != nil {
		return err
	}
	if DesktopRunning() {
		fmt.Fprintln(out, "Claude Desktop is running; closing it.")
		if err := quitDesktopAndWait(); err != nil {
			return err
		}
	}
	if err := ConfigureGateway(opts, io.Discard); err != nil {
		return err
	}
	fmt.Fprintf(out, "Applied Desktop profile %s: %s, %d models.\n", opts.Profile, opts.BaseURL, len(opts.Models))
	runErr := launchDesktop()
	if runErr != nil {
		runErr = fmt.Errorf("launch Claude Desktop: %w", runErr)
	} else {
		fmt.Fprintf(out, "Desktop is on profile %s through the proxy; Ctrl+C (or quitting Desktop) puts it back.\n", opts.Profile)
		runErr = waitDesktopExit(ctx)
	}
	return errors.Join(runErr, teardownDesktop(opts.Root, out))
}

func teardownDesktop(root string, out io.Writer) error {
	restart := false
	if DesktopRunning() {
		fmt.Fprintln(out, "Closing Claude Desktop.")
		if err := quitDesktopAndWait(); err != nil {
			fmt.Fprintf(out, "%v; restart Desktop after it closes to pick up the restored configuration.\n", err)
			restart = true
		}
	}
	if err := ConfigureGateway(GatewayOptions{Root: root, Revert: true}, io.Discard); err != nil {
		return fmt.Errorf("revert Desktop (run `claude-code configure desktop --revert`): %w", err)
	}
	if !restart {
		fmt.Fprintln(out, "Desktop is back on its previous configuration.")
	}
	return nil
}
