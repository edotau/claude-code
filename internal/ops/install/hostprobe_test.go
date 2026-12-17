package install

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func TestHostEntrypointsPreserveNativeAndRoutedSemantics(t *testing.T) {
	dir := t.TempDir()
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
