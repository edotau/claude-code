package redact_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/redact"
)

// Plain gibberish fixtures: registered literals need no vendor shape to be masked.
const (
	longSecret  = "opaque-fixture-alpha-99887766"
	shortPrefix = "opaque-fixture"
	otherSecret = "zebra-quartz-31415926"
)

func TestScrubberMasksRegisteredLiterals(t *testing.T) {
	s := redact.NewScrubber(longSecret, otherSecret)

	in := "token=" + longSecret + " backup=" + otherSecret + " done"
	if got, want := s.String(in), "token=[REDACTED] backup=[REDACTED] done"; got != want {
		t.Fatalf("String = %q; want %q", got, want)
	}
	if got := s.Bytes([]byte(in)); string(got) != s.String(in) {
		t.Fatalf("Bytes = %q; want the same result as String", got)
	}
	if got := s.MatchCount(in); got != 2 {
		t.Fatalf("MatchCount = %d; want 2", got)
	}
}

func TestScrubberLongerSecretWinsOverPrefix(t *testing.T) {
	// Registration order must not matter: the longer value is never left with a visible tail.
	for _, s := range []*redact.Scrubber{
		redact.NewScrubber(shortPrefix, longSecret),
		redact.NewScrubber(longSecret, shortPrefix),
	} {
		got := s.String("a " + longSecret + " b " + shortPrefix + " c")
		if want := "a [REDACTED] b [REDACTED] c"; got != want {
			t.Fatalf("String = %q; want %q", got, want)
		}
		if strings.Contains(got, "alpha") || strings.Contains(got, "99887766") {
			t.Fatalf("tail of the longer secret leaked: %q", got)
		}
	}
}

func TestScrubberOverlappingMatchesCountOnce(t *testing.T) {
	// "fixture-alpha" overlaps the end of shortPrefix; both spans merge into one redaction.
	s := redact.NewScrubber(shortPrefix, "fixture-alpha")

	in := "x opaque-fixture-alpha y"
	if got, want := s.String(in), "x [REDACTED] y"; got != want {
		t.Fatalf("String = %q; want %q", got, want)
	}
	if got := s.MatchCount(in); got != 1 {
		t.Fatalf("MatchCount = %d; want 1 (overlaps count as rendered)", got)
	}
}

func TestScrubberIgnoresEmptyValuesButMasksShortOnes(t *testing.T) {
	s := redact.NewScrubber("", "q7")

	if got := s.String("plain text"); got != "plain text" {
		t.Fatalf("an empty registered value changed output: %q", got)
	}
	// A caller that names a value as secret gets it masked however short.
	if got, want := s.String("pin q7 here"), "pin [REDACTED] here"; got != want {
		t.Fatalf("String = %q; want %q", got, want)
	}
}

func TestScrubberIsIdempotent(t *testing.T) {
	s := redact.NewScrubber(longSecret, shortPrefix)
	once := s.String("k=" + longSecret + "; again " + longSecret)

	if twice := s.String(once); twice != once {
		t.Fatalf("second pass changed output: %q -> %q", once, twice)
	}
	if n := s.MatchCount(once); n != 0 {
		t.Fatalf("MatchCount on scrubbed text = %d; want 0", n)
	}
}

func TestWithValuesRetainsOldAndLeavesOriginalUntouched(t *testing.T) {
	base := redact.NewScrubber(longSecret)
	reloaded := base.WithValues([]string{otherSecret})

	in := longSecret + " " + otherSecret
	if got, want := reloaded.String(in), "[REDACTED] [REDACTED]"; got != want {
		t.Fatalf("reloaded String = %q; want both old and new values masked (%q)", got, want)
	}
	if got, want := base.String(in), "[REDACTED] "+otherSecret; got != want {
		t.Fatalf("base String = %q; want %q (WithValues must not mutate the receiver)", got, want)
	}
	var nilScrubber *redact.Scrubber
	if got := nilScrubber.WithValues([]string{otherSecret}).String(otherSecret); got != "[REDACTED]" {
		t.Fatalf("nil.WithValues String = %q; want masked", got)
	}
}

func TestMaskingWriterMasksSecretSplitAcrossWrites(t *testing.T) {
	var out bytes.Buffer
	w := redact.NewMaskingWriter(&out, redact.NewScrubber(longSecret))

	split := len(shortPrefix) + 3
	chunks := []string{"first line\nvalue " + longSecret[:split], longSecret[split:] + " end\n"}
	for _, chunk := range chunks {
		if n, err := w.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatalf("Write = %d, %v; want %d, nil", n, err, len(chunk))
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got, want := out.String(), "first line\nvalue [REDACTED] end\n"; got != want {
		t.Fatalf("output = %q; want %q", got, want)
	}
}
