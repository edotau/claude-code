package vscode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const userMode = os.FileMode(0o600) // a user's non-default mode that every rewrite must keep

func TestWriteServerEnvKeepsUserLines(t *testing.T) {
	file := filepath.Join(t.TempDir(), "server-env-setup")
	user := "# user setup; see " + serverEnvBegin + " below\nexport NODE_EXTRA_CA_CERTS=/opt/bundle.pem\n"
	if err := os.WriteFile(file, []byte(user), userMode); err != nil {
		t.Fatal(err)
	}
	for i, profile := range []string{"alpha", "beta", "beta"} { // the repeat must report no change
		changed, err := writeServerEnv(file, serverEnvBlock("/bin/cc", "gemini", []string{"--profile", profile}, "/tmp/log"))
		if err != nil || changed != (i < 2) {
			t.Fatalf("write %d (%s): changed=%v err=%v", i, profile, changed, err)
		}
	}
	got := readOrFail(t, file)
	if !strings.HasPrefix(got, user) || strings.Count(got, "\n"+serverEnvBegin+"\n") != 1 ||
		!strings.Contains(got, `--server-env "$$" --profile beta 2>>`) {
		t.Fatalf("after two writes, want the user's lines, one block, the beta route and the sourcing shell's pid:\n%s", got)
	}
	writeOrFail(t, file, "")
	if got := readOrFail(t, file); got != user {
		t.Fatalf("removal left %q, want the user's lines only", got)
	}
}

func writeOrFail(t *testing.T, file, block string) {
	t.Helper()
	if _, err := writeServerEnv(file, block); err != nil {
		t.Fatal(err)
	}
}

// readOrFail reads file and fails unless every rewrite kept the user's mode.
func readOrFail(t *testing.T, file string) string {
	t.Helper()
	b, err := os.ReadFile(file)
	st, serr := os.Stat(file)
	if err != nil || serr != nil || st.Mode().Perm() != userMode {
		t.Fatalf("read %s: %v %v (mode must stay %v)", file, err, serr, userMode)
	}
	return string(b)
}

func TestLaunchFlagArgsKeepsRouteFlags(t *testing.T) {
	got := strings.Join(launchFlagArgs([]string{"--profile", "alpha", "--provider=p", "--model", "m", "--print-env", "--", "--profile", "x"}), " ")
	if got != "--profile alpha --provider=p --model m" {
		t.Fatalf("launchFlagArgs = %q", got)
	}
}
