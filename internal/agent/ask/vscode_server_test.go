package ask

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
	for _, profile := range []string{"dev", "qa"} {
		writeOrFail(t, file, serverEnvBlock("/bin/cc", "gemini", []string{"--profile", profile}, "/tmp/log"))
	}
	got := readOrFail(t, file)
	if !strings.HasPrefix(got, user) || strings.Count(got, "\n"+serverEnvBegin+"\n") != 1 ||
		!strings.Contains(got, `--server-env "$$" --profile qa 2>>`) {
		t.Fatalf("after two writes, want the user's lines, one block, the qa route and the sourcing shell's pid:\n%s", got)
	}
	writeOrFail(t, file, "")
	if got := readOrFail(t, file); got != user {
		t.Fatalf("removal left %q, want the user's lines only", got)
	}
	if st, err := os.Stat(file); err != nil || st.Mode().Perm() != userMode {
		t.Fatalf("mode not kept: %v", err)
	}
}

func writeOrFail(t *testing.T, file, block string) {
	t.Helper()
	if err := writeServerEnv(file, block); err != nil {
		t.Fatal(err)
	}
}

func readOrFail(t *testing.T, file string) string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestLaunchFlagArgsKeepsRouteFlags(t *testing.T) {
	got := strings.Join(launchFlagArgs([]string{"--profile", "dev", "--model=m", "--print-env", "/repo"}), " ")
	if got != "--profile dev --model=m" {
		t.Fatalf("launchFlagArgs = %q", got)
	}
}
