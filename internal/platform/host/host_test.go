package host_test

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/host"
)

func TestRenderPlistValidAndSortedEnv(t *testing.T) {
	data, err := host.RenderPlist(host.AgentPlist{
		Label:            "com.example.worker",
		ProgramArguments: []string{"/usr/bin/env", "run"},
		EnvironmentVariables: map[string]string{
			"Z_VAR": "last",
			"A_VAR": "first",
		},
		WorkingDirectory:  "/tmp/work",
		RunAtLoad:         true,
		KeepAlive:         false,
		StandardOutPath:   "/tmp/out.log",
		StandardErrorPath: "/tmp/err.log",
		StartInterval:     60,
	})
	if err != nil {
		t.Fatalf("RenderPlist: %v", err)
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		if _, err := dec.Token(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("rendered plist is not valid XML: %v", err)
		}
	}
	text := string(data)
	for _, want := range []string{"<!DOCTYPE plist", "<string>com.example.worker</string>", "<true></true>", "<integer>60</integer>"} {
		if !strings.Contains(text, want) {
			t.Errorf("rendered plist missing %q", want)
		}
	}
	if strings.Index(text, "<key>A_VAR</key>") >= strings.Index(text, "<key>Z_VAR</key>") {
		t.Fatal("EnvironmentVariables keys were not emitted in sorted order")
	}
}

func TestRenderPlistAndPathRejectInvalid(t *testing.T) {
	badPlists := []host.AgentPlist{
		{Label: "", ProgramArguments: []string{"/bin/true"}},
		{Label: "../escape", ProgramArguments: []string{"/bin/true"}},
		{Label: "sub/label", ProgramArguments: []string{"/bin/true"}},
		{Label: "com.example.ok", ProgramArguments: nil},
		{Label: "com.example.ok", ProgramArguments: []string{""}},
		{Label: "com.example.ok", ProgramArguments: []string{"/bin/true"}, StartInterval: -1},
	}
	for _, p := range badPlists {
		if _, err := host.RenderPlist(p); err == nil {
			t.Errorf("RenderPlist(%+v) succeeded, want error", p)
		}
	}
	home := filepath.Join(t.TempDir(), "home")
	want := filepath.Join(home, "Library", "LaunchAgents", "com.example.ok.plist")
	if got := host.PlistPath(home, "com.example.ok"); got != want {
		t.Fatalf("PlistPath = %q, want %q", got, want)
	}
	for _, bad := range []string{"", "../escape", "sub/label", `a\b`, "bad\x00name"} {
		if got := host.PlistPath(home, bad); got != "" {
			t.Errorf("PlistPath(%q) = %q, want empty", bad, got)
		}
	}
}

func TestClipboardAndLaunchctlGuards(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := host.Copy(canceled, "hi"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Copy(canceled) = %v, want context.Canceled", err)
	}
	if _, err := host.Paste(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Paste(canceled) = %v, want context.Canceled", err)
	}
	// Empty PATH guarantees no clipboard command resolves or spawns.
	t.Setenv("PATH", t.TempDir())
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		if err := host.Copy(context.Background(), "hi"); !errors.Is(err, host.ErrClipboardUnavailable) {
			t.Fatalf("Copy(empty PATH) = %v, want ErrClipboardUnavailable", err)
		}
		if _, err := host.Paste(context.Background()); !errors.Is(err, host.ErrClipboardUnavailable) {
			t.Fatalf("Paste(empty PATH) = %v, want ErrClipboardUnavailable", err)
		}
	}
	// Invalid flag-like arguments fail before launchctl is ever spawned.
	err := host.Bootstrap(context.Background(), "-bad", "/tmp/a.plist")
	if runtime.GOOS == "darwin" && err == nil {
		t.Fatal("Bootstrap(-bad) succeeded, want validation error")
	}
	if runtime.GOOS != "darwin" && !errors.Is(err, host.ErrUnsupported) {
		t.Fatalf("Bootstrap on %s = %v, want ErrUnsupported", runtime.GOOS, err)
	}
	if err := host.Bootout(canceled, "gui/501", "/tmp/a.plist"); err == nil {
		t.Fatal("Bootout(canceled) succeeded, want error")
	}
}
