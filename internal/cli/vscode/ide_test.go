package vscode

import (
	"slices"
	"testing"
)

func TestTakeIDEApp(t *testing.T) {
	f, rest, err := takeIDEFlags([]string{"--profile", "dev", "."})
	if err != nil || f.app.name != "vscode" || !slices.Equal(rest, []string{"--profile", "dev", "."}) {
		t.Fatalf("default takeIDEFlags = (%+v, %v, %v)", f, rest, err)
	}
	f, rest, err = takeIDEFlags([]string{"--app", "antigravity", "--profile", "dev", "--", "--app", "keep"})
	if err != nil || f.app.name != "antigravity" || !slices.Equal(rest, []string{"--profile", "dev", "--", "--app", "keep"}) {
		t.Fatalf("antigravity takeIDEFlags = (%+v, %v, %v)", f, rest, err)
	}
	if _, _, err := takeIDEFlags([]string{"--app=unknown"}); err == nil {
		t.Fatal("expected error for unknown --app")
	}
}

func TestGatewayEnvIsolation(t *testing.T) {
	in := []string{"KEEP=1", "AGY_LLM_GATEWAY_URL=http://127.0.0.1/p/dev/gemini", "AGY_LLM_GATEWAY_EXTRA=x"}
	if stripped := stripGatewayEnv(in); !slices.Equal(stripped, []string{"KEEP=1"}) {
		t.Fatalf("stripGatewayEnv = %v, want [KEEP=1]", stripped)
	}
	cleared := clearGatewayEnv(in)
	if !slices.Contains(cleared, "KEEP=1") || !slices.Contains(cleared, "AGY_LLM_GATEWAY_URL=") || slices.Contains(cleared, "AGY_LLM_GATEWAY_EXTRA=x") {
		t.Fatalf("clearGatewayEnv = %v", cleared)
	}
}

func TestSameInstanceArgvWithPositionalWorkspace(t *testing.T) {
	def := "/Users/test/Library/Application Support/Code"
	if !sameInstanceArgv(0, []string{"--user-data-dir", "/tmp/profile", "/work/project"}, "/tmp/profile", def) {
		t.Fatal("trailing positional workspace path broke --user-data-dir matching")
	}
	if !sameInstanceArgv(0, []string{"--user-data-dir=/tmp/my profile", "/work/project"}, "/tmp/my profile", def) {
		t.Fatal("spaced --user-data-dir= with trailing workspace path failed to match")
	}
	if sameInstanceArgv(0, []string{"--user-data-dir", "/tmp/other", "/work/project"}, "/tmp/profile", def) {
		t.Fatal("mismatched --user-data-dir matched")
	}
	if !sameInstanceArgv(0, []string{"/work/project"}, def, def) {
		t.Fatal("default instance without --user-data-dir failed to match")
	}
	origCWD := procCWD
	t.Cleanup(func() { procCWD = origCWD })
	procCWD = func(int) string { return "/work/base" }
	if !sameInstanceArgv(42, []string{"--user-data-dir", "rel-prof", "/work/project"}, "/work/base/rel-prof", def) {
		t.Fatal("relative --user-data-dir did not resolve against process cwd")
	}
	got := ideBootstrapArgs([]string{"--user-data-dir", "rel", "--enable-proposed-api", "--extensions-dir", "/ext", "--locale=en", "--disable-gpu=true", "/repo"}, "rel", "/abs/rel")
	want := []string{"--user-data-dir", "/abs/rel", "--enable-proposed-api", "--extensions-dir", "/ext", "--locale=en", "--disable-gpu=true"}
	if !slices.Equal(got, want) {
		t.Fatalf("ideBootstrapArgs = %v, want %v", got, want)
	}
	if cwd := parseLsofCWD([]byte("p42\nfcwd\nn/work/trailing space \n")); cwd != "/work/trailing space " {
		t.Fatalf("parseLsofCWD = %q, want trailing space preserved", cwd)
	}
}
