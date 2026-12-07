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
func memoryFixture(t *testing.T, files map[string]string) Options {
	t.Helper()
	root := t.TempDir()
	opts := Options{
		MemoryDir: filepath.Join(root, "memory"), StateDir: filepath.Join(root, "state"),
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

func writeFile(t *testing.T, path, text string) {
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
	if !strings.Contains(prompt.AdditionalContext, "<memory-recall>") || !strings.Contains(prompt.AdditionalContext, "widget-cache") {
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
