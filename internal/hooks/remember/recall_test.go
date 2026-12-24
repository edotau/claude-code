package remember

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/event"
)

// widgetNote cites a repo file, so it is recalled by its words and by a tool call on that file.
const widgetNote = "---\nname: widget-cache\ndescription: The widget cache must be flushed before a resize\n" +
	"metadata:\n  type: project\n  about: [file:internal/widget/cache.go]\n---\n\n- Flush the widget cache first.\n"

// memoryFixture is a bank in a temp directory with the given files indexed, as a session finds it.
func memoryFixture(t testing.TB, files map[string]string) Options {
	t.Helper()
	root := t.TempDir()
	opts := Options{
		MemoryDir: filepath.Join(root, "memory"), StateDir: filepath.Join(root, "state"), PlansDir: filepath.Join(root, "plans"),
		DBPath: filepath.Join(root, "state", "memory", "memory.db"),
	}
	for rel, text := range files {
		writeFile(t, filepath.Join(opts.MemoryDir, filepath.FromSlash(rel)), text)
	}
	if err := os.MkdirAll(opts.MemoryDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := bank.Open(t.Context(), opts.MemoryDir, opts.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reindex(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.WriteIndex(t.Context(), bank.DefaultIndexRows); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return opts
}

func writeFile(t testing.TB, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// handle runs one event through the module the way .hookd does and fails the test on a module error.
func handle(t *testing.T, opts Options, in event.HookInput) event.HookDecision {
	t.Helper()
	dec, err := New(opts).Handle(t.Context(), in)
	if err != nil {
		t.Fatalf("%s: %v", in.Event, err)
	}
	return dec
}

func TestRecallOnPromptToolAndSubagent(t *testing.T) {
	opts := memoryFixture(t, map[string]string{"notes/widget-cache.md": widgetNote})
	repo := filepath.Join(t.TempDir(), "widgets")
	writeFile(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")
	source := filepath.Join(repo, "internal", "widget", "cache.go")
	writeFile(t, source, "package widget\n")

	prompt := handle(t, opts, event.HookInput{Event: event.UserPromptSubmit, Prompt: "why does the widget resize fail"})
	if !strings.Contains(prompt.AdditionalContext, "<memory-recall dir=") || !strings.Contains(prompt.AdditionalContext, "widget-cache") {
		t.Fatalf("prompt recall = %q, want the widget note in a memory-recall block", prompt.AdditionalContext)
	}
	if miss := handle(t, opts, event.HookInput{Event: event.UserPromptSubmit, Prompt: "zebra quokka"}); miss.AdditionalContext != "" {
		t.Fatalf("prompt with no matching note injected %q", miss.AdditionalContext)
	}

	read := event.HookInput{
		Event: event.PreToolUse, SessionID: "s1", CWD: repo, ToolName: "Read", ToolInput: map[string]any{"file_path": source},
	}
	if first := handle(t, opts, read); !strings.Contains(first.AdditionalContext, "widget-cache") {
		t.Fatalf("tool recall = %q, want the note that cites the file", first.AdditionalContext)
	}
	if again := handle(t, opts, read); again.AdditionalContext != "" {
		t.Fatalf("second tool call on the same file injected %q, want nothing: the note was shown", again.AdditionalContext)
	}
	read.SessionID = "s2"
	if other := handle(t, opts, read); !strings.Contains(other.AdditionalContext, "widget-cache") {
		t.Fatal("another session did not get the note: the seen store must be per session")
	}
	read.ToolName = "Bash"
	if bash := handle(t, opts, read); bash.AdditionalContext != "" {
		t.Fatalf("a Bash call recalled %q; only file tools recall by path", bash.AdditionalContext)
	}

	sub := handle(t, opts, event.HookInput{Event: event.SubagentStart, Prompt: "flush the widget cache", AgentName: "claude"})
	if !strings.Contains(sub.AdditionalContext, "widget-cache") || len(sub.AdditionalContext) > subagentBytes+64 {
		t.Fatalf("subagent recall = %d bytes %q, want the note within the subagent budget", len(sub.AdditionalContext), sub.AdditionalContext)
	}
}

func TestRecallWithoutABankInjectsNothing(t *testing.T) {
	root := t.TempDir()
	opts := Options{MemoryDir: filepath.Join(root, "memory"), StateDir: root, DBPath: filepath.Join(root, "memory.db")}
	for _, in := range []event.HookInput{
		{Event: event.UserPromptSubmit, Prompt: "widget cache resize"},
		{Event: event.SubagentStart, Prompt: "widget cache resize"},
		{Event: event.UserPromptSubmit, Prompt: ""},
	} {
		if dec := handle(t, opts, in); dec.Action != event.ActionAllow || dec.AdditionalContext != "" {
			t.Fatalf("%s with no bank = %+v, want a plain allow", in.Event, dec)
		}
	}
}

func TestPromptRecallNeedsARealMatchAndNeverRepeats(t *testing.T) {
	opts := memoryFixture(t, map[string]string{"notes/widget-cache.md": widgetNote})
	ask := func(session, prompt string) event.HookDecision {
		return handle(t, opts, event.HookInput{Event: event.UserPromptSubmit, SessionID: session, Prompt: prompt})
	}
	first := ask("s1", "why does the widget resize fail")
	if !strings.Contains(first.AdditionalContext, "widget-cache") || len(first.Items) != 1 {
		t.Fatalf("a prompt sharing two words = %q items %v, want the note and its path as the one item", first.AdditionalContext, first.Items)
	}
	if again := ask("s1", "the widget resize fails again"); again.AdditionalContext != "" {
		t.Fatalf("the note was offered twice in one session: %q", again.AdditionalContext)
	}
	for name, prompt := range map[string]string{
		"one shared word":      "resize the terminal window",
		"a background event":   "<task-notification>widget resize cache flushed</task-notification>",
		"a host reminder only": "<system-reminder>the widget cache resize</system-reminder>",
	} {
		if dec := ask("s2", prompt); dec.AdditionalContext != "" {
			t.Fatalf("%s recalled %q, want nothing", name, dec.AdditionalContext)
		}
	}
	typed := ask("s2", "<system-reminder>noise</system-reminder> flush the widget cache before resize")
	if !strings.Contains(typed.AdditionalContext, "widget-cache") {
		t.Fatal("typed text beside a host block did not recall the note")
	}
}

func TestSubagentRecallSkipsWhatTheBriefOrSessionAlreadyCarries(t *testing.T) {
	opts := memoryFixture(t, map[string]string{"notes/widget-cache.md": widgetNote})
	start := func(session, prompt string) string {
		in := event.HookInput{Event: event.SubagentStart, SessionID: session, Prompt: prompt, AgentName: "claude"}
		return handle(t, opts, in).AdditionalContext
	}
	brief := "Goal: flush the widget cache before a resize\nOwns: read-only\n" +
		"Recall:\n- note widget-cache (memory/notes/widget-cache.md): flush first\nDone check: cites the note\n"
	if got := start("s1", brief); got != "" {
		t.Fatalf("a brief that carries a recall index still got %q", got)
	}
	if got := start("s1", "flush the widget cache"); !strings.Contains(got, "widget-cache") {
		t.Fatalf("a bare subagent prompt = %q, want the note", got)
	}
	if got := start("s1", "flush the widget cache"); got != "" {
		t.Fatalf("the session's second subagent was offered the same note: %q", got)
	}
}

func TestSessionStartIndexRowsCountAsShown(t *testing.T) {
	opts := memoryFixture(t, map[string]string{"notes/widget-cache.md": widgetNote})
	handle(t, opts, event.HookInput{Event: event.SessionStart, SessionID: "s1", CWD: t.TempDir()})
	prompt := event.HookInput{Event: event.UserPromptSubmit, SessionID: "s1", Prompt: "why does the widget resize fail"}
	if dec := handle(t, opts, prompt); dec.AdditionalContext != "" {
		t.Fatalf("the index already pointed at the note, yet the first prompt repeated it: %q", dec.AdditionalContext)
	}
	prompt.SessionID = "s2"
	if dec := handle(t, opts, prompt); !strings.Contains(dec.AdditionalContext, "widget-cache") {
		t.Fatal("a session that never saw the index did not get the note")
	}
}
