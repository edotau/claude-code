package ask

import (
	"reflect"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// A models listing asked for under --profile launches behind that profile, so the agent's pin does not pick the route.
func TestModelsLaunchArgsCarryProfile(t *testing.T) {
	got := modelsLaunchArgs([]string{"models"}, "antigravity")
	if want := []string{"--profile", "antigravity", "models"}; !slices.Equal(got, want) {
		t.Fatalf("argv = %q, want %q", got, want)
	}
	opts, rest, err := agent.ParseLaunchArgs(got, false)
	if err != nil || opts.Provider != "antigravity" || !slices.Equal(rest, []string{"models"}) {
		t.Errorf("parsed profile=%q rest=%q err=%v", opts.Provider, rest, err)
	}
	if got := modelsLaunchArgs([]string{"models"}, ""); !slices.Equal(got, []string{"models"}) {
		t.Errorf("no profile: argv = %q, want the listing alone", got)
	}
}

func TestRosterMatchesSpecs(t *testing.T) {
	var names, runners []string
	for _, s := range agent.Roster() {
		names = append(names, s.Name)
	}
	if !slices.Equal(names, []string{"claude", "codex", "copilot", "gemini", "opencode", "pi"}) {
		t.Fatalf("roster order = %v", names)
	}
	for _, r := range agent.Engines() {
		runners = append(runners, r.Name())
	}
	for label, other := range map[string][]string{
		"Engines": runners, "RouteAgents": slices.Clone(providers.RouteAgents),
	} {
		slices.Sort(other)
		want := slices.Clone(names)
		slices.Sort(want)
		if !slices.Equal(other, want) {
			t.Errorf("%s names = %v, roster names = %v", label, other, want)
		}
	}
}

func TestRosterFacts(t *testing.T) {
	catalogs := map[string]agent.CLI{
		"codex":    {ResumeFormat: "codex resume session", ModelsProvider: "openai"},
		"gemini":   {ResumeFormat: "agy --conversation session", ModelsArgv: []string{"models"}, ReadNeedsTools: true},
		"opencode": {ResumeFormat: "opencode run --session session", ModelsArgv: []string{"models"}, ReadNeedsTools: true},
		"copilot":  {ResumeFormat: "copilot --resume session", ModelsProvider: "github", ReadNeedsTools: true},
	}
	for _, s := range agent.Roster() {
		t.Run(s.Name, func(t *testing.T) {
			got, ok := agent.LookupSchema(s.Name)
			if !ok || !reflect.DeepEqual(got, s) {
				t.Fatalf("LookupSchema(%q) = %+v, %v; want %+v", s.Name, got, ok, s)
			}
			if s.External() != (s.Name != "claude") {
				t.Errorf("External() = %v", s.External())
			}
			assertRosterWireFacts(t, s, catalogs[s.Name])
		})
	}
	if s, ok := agent.LookupSchema("unknown"); ok || !reflect.DeepEqual(s, agent.Schema{}) {
		t.Errorf("unknown schema = %+v, %v", s, ok)
	}
	if (agent.Schema{}).External() {
		t.Error("zero schema is external")
	}
}

func assertRosterWireFacts(t *testing.T, s agent.Schema, want agent.CLI) {
	t.Helper()
	if s.Name == "claude" {
		if s.CLI.Binary != "" || s.CLI.Dialects != nil || s.CLI.RouterSuffix != nil {
			t.Errorf("claude wire facts = %+v", s.CLI)
		}
		return
	}
	if s.ResumeHint("session") != want.ResumeFormat {
		t.Error("resume command changed")
	}
	if !slices.Equal(s.CLI.ModelsArgv, want.ModelsArgv) || s.CLI.ModelsProvider != want.ModelsProvider ||
		s.CLI.ReadNeedsTools != want.ReadNeedsTools || !slices.Equal(s.CLI.ExtraUsage, want.ExtraUsage) {
		t.Error("catalog, tools or help facts changed")
	}
}

// Given a fact stated in both agentid.Routing and the roster row, Then the two values agree for every agent.
func TestRosterAgreesWithRouteFacts(t *testing.T) {
	for _, name := range agentid.All() {
		t.Run(name, func(t *testing.T) {
			s, ok := agent.LookupSchema(name)
			if !ok {
				t.Fatalf("%s has no roster row", name)
			}
			if name != agentid.Claude && s.CLI.Binary != agentid.Binary(name) {
				t.Errorf("binary: row %q, agentid %q", s.CLI.Binary, agentid.Binary(name))
			}
			if got := slices.Contains(s.CLI.Dialects, providers.ProtocolResponses); got != agentid.Routing(name).ResponsesRoute {
				t.Errorf("responses: row dialects %v, ResponsesRoute %v", s.CLI.Dialects, agentid.Routing(name).ResponsesRoute)
			}
			if s.CLI.Hub != agentid.Routing(name).SubLadder {
				t.Errorf("hub: row %v, SubLadder %v", s.CLI.Hub, agentid.Routing(name).SubLadder)
			}
		})
	}
}

func TestTakeIDEApp(t *testing.T) {
	app, rest, err := takeIDEApp([]string{"--profile", "dev", "."})
	if err != nil || app.name != "vscode" || !slices.Equal(rest, []string{"--profile", "dev", "."}) {
		t.Fatalf("default takeIDEApp = (%+v, %v, %v)", app, rest, err)
	}
	app, rest, err = takeIDEApp([]string{"--app", "antigravity", "--profile", "dev", "--", "--app", "keep"})
	if err != nil || app.name != "antigravity" || !slices.Equal(rest, []string{"--profile", "dev", "--", "--app", "keep"}) {
		t.Fatalf("antigravity takeIDEApp = (%+v, %v, %v)", app, rest, err)
	}
	if _, _, err := takeIDEApp([]string{"--app=unknown"}); err == nil {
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
