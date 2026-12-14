package remember

import (
	"fmt"
	"os/exec"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
)

// benchNoteCount approximates the size of the shared bank a session recalls from.
const benchNoteCount = 200

// benchTopics are spread over the fixture notes so one prompt matches a few of them.
var benchTopics = []string{"widget", "proxy", "vault", "lane", "recall", "gateway", "hook", "plan", "route", "cache"}

// benchMemory indexes benchNoteCount notes and returns their options and a git checkout to run events in.
func benchMemory(b *testing.B) (Options, string) {
	b.Helper()
	files := make(map[string]string, benchNoteCount)
	for i := range benchNoteCount {
		a, c := benchTopics[i%len(benchTopics)], benchTopics[(i/len(benchTopics))%len(benchTopics)]
		files[fmt.Sprintf("notes/note-%03d.md", i)] = fmt.Sprintf("---\nname: note-%03d\ndescription: The %s %s rule %d\n"+
			"metadata:\n  type: project\n---\n\n- Keep the %s %s path fast (%d).\n", i, a, c, i, a, c, i)
	}
	opts := memoryFixture(b, files)
	repo := b.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		b.Fatalf("git init: %v (%s)", err, out)
	}
	return opts, repo
}

// benchEvent runs in through a new module per call, as each .hookd process does, and checks the decision's action.
func benchEvent(b *testing.B, opts Options, want event.HookAction, input func(i int) event.HookInput) {
	b.Helper()
	if dec, err := New(opts).Handle(b.Context(), input(-1)); err != nil || dec.Action != want {
		b.Fatalf("control decision = %+v, %v; want action %q", dec, err, want)
	}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		if _, err := New(opts).Handle(b.Context(), input(i)); err != nil {
			b.Fatal(err)
		}
		i++
	}
}

// BenchmarkPromptRecallHit is a new session's first prompt whose words match indexed notes.
func BenchmarkPromptRecallHit(b *testing.B) {
	opts, repo := benchMemory(b)
	benchEvent(b, opts, event.ActionContext, func(i int) event.HookInput {
		return event.HookInput{
			Event: event.UserPromptSubmit, SessionID: fmt.Sprintf("hit-%d", i), CWD: repo,
			Prompt: "why is the widget proxy cache path slow",
		}
	})
}

// BenchmarkPromptRecallMiss is a prompt whose words match no note, the common follow-up turn.
func BenchmarkPromptRecallMiss(b *testing.B) {
	opts, repo := benchMemory(b)
	benchEvent(b, opts, event.ActionAllow, func(i int) event.HookInput {
		return event.HookInput{
			Event: event.UserPromptSubmit, SessionID: fmt.Sprintf("miss-%d", i), CWD: repo,
			Prompt: "zebra quokka marmot okapi",
		}
	})
}
