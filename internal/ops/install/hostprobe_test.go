package install

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func TestLauncherPreservesQuotedMachinePaths(t *testing.T) {
	home := filepath.Join(t.TempDir(), "machine 'quoted' $path `literal`")
	bin, vendor := filepath.Join(home, ".claude", "bin"), filepath.Join(home, "vendor")
	cc, native := filepath.Join(bin, "claude-code"), filepath.Join(vendor, "claude")
	for _, dir := range []string{bin, vendor} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", vendor+string(os.PathListSeparator)+os.Getenv("PATH"))
	setupExecutable(t, cc, "#!/bin/sh\nprintf 'harness\\n'\nprintf '%s\\n' \"$@\"\n")
	setupExecutable(t, native, "#!/bin/sh\nprintf 'native\\n'\nprintf '%s\\n' \"$@\"\n")
	step := syncLauncherShim(Options{}, "claude", "claude", home, bin, cc, false)
	if step == nil || step.Status != Installed {
		t.Fatalf("launcher setup: %+v", step)
	}
	for _, target := range []string{"harness", "native"} {
		if target == "native" {
			if err := os.Remove(cc); err != nil {
				t.Fatal(err)
			}
		}
		out, err := exec.Command(step.Path, "--help", "a b").Output()
		want := target + "\n--help\na b\n"
		if target == "harness" {
			want = "harness\nclaude\n--launcher\n--help\na b\n"
		}
		if err != nil || string(out) != want {
			t.Fatalf("%s launcher = %q, %v; want %q", target, out, err, want)
		}
	}
}

func TestHostEntrypointsPreserveNativeAndRoutedSemantics(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "host 'quoted' $path `literal`")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	cc, native := filepath.Join(dir, "harness"), filepath.Join(dir, "vendor")
	setupExecutable(t, cc, "#!/bin/sh\nprintf 'harness\\n'\nprintf '%s\\n' \"$@\"\n")
	setupExecutable(t, native, "#!/bin/sh\nprintf 'native\\n'\nprintf '%s\\n' \"$@\"\n")
	cases := []struct {
		name string
		body []byte
		args []string
		want string
	}{
		{"version", renderHostShim(cc, "codex", native), []string{"--version"}, "native\n--version\n"},
		{"codex", renderHostShim(cc, "codex", native), []string{"app-server", "--stdio"}, "native\napp-server\n--stdio\n"},
		{"opencode", renderHostShim(cc, "opencode", native), []string{"serve", "--port", "1234"}, "native\nserve\n--port\n1234\n"},
		{"claude", renderHostShim(cc, "claude", native), []string{"-p", "hello world"},
			"harness\nclaude\n--launcher\n" + native + "\n--\n-p\nhello world\n"},
		{"pi", renderHostShim(cc, "pi", native), []string{"--mode", "rpc"},
			"harness\npi\n--launcher\n" + native + "\n--mode\nrpc\n"},
		{"routed", renderRoutedHostShim(cc, "codex", native, route.ProviderDatabricks), []string{"app-server"},
			"harness\ncodex\n--launcher\n" + native + "\n--provider\ndatabricks\n--\napp-server\n"},
		{"claude-databricks", RenderProviderShim(cc), []string{"-p", "hello world"},
			"harness\nclaude\n--launcher\n--provider\ndatabricks\n-p\nhello world\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(dir, c.name)
			setupExecutable(t, path, string(c.body))
			out, err := exec.Command(path, c.args...).CombinedOutput()
			if err != nil || string(out) != c.want {
				t.Fatalf("host probe = %q, %v; want %q", out, err, c.want)
			}
		})
	}
}
