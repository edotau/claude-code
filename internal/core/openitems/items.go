// Package openitems is the per-session ledger of work a session left open; Stop holds while any item is open.
package openitems

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Schema is the ledger's on-disk version.
const Schema = 1

// State is where one item stands; only StateOpen holds a stop.
type State string

// Item states.
const (
	StateOpen    State = "open"
	StateDone    State = "done"
	StateWaiting State = "waiting"
	StateBlocked State = "blocked"
)

// Valid reports one of the four item states.
func (s State) Valid() bool {
	return s == StateOpen || s == StateDone || s == StateWaiting || s == StateBlocked
}

// Item is one piece of work: waiting means it needs the owner, blocked means it cannot proceed for Reason.
type Item struct {
	ID     string    `json:"id"`
	Text   string    `json:"text"`
	State  State     `json:"state"`
	Reason string    `json:"reason,omitempty"`
	Source string    `json:"source,omitempty"`
	At     time.Time `json:"at"`
}

// Ledger is one session's items plus the count of holds made while its open set stayed the same.
type Ledger struct {
	Schema     int    `json:"schema"`
	Session    string `json:"session"`
	Items      []Item `json:"items"`
	Holds      int    `json:"holds,omitempty"`
	HeldDigest string `json:"held_digest,omitempty"`
}

// Open lists the items still open, in the order they were added.
func (l Ledger) Open() []Item {
	var out []Item
	for _, it := range l.Items {
		if it.State == StateOpen {
			out = append(out, it)
		}
	}
	return out
}

// Digest fingerprints each item's id, state and reason so reply updates are saved even when only the reason changes.
func (l Ledger) Digest() string {
	h := sha256.New()
	for _, it := range l.Items {
		fmt.Fprintf(h, "%s=%s:%q\n", it.ID, it.State, it.Reason)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// Add returns a copy with text as a new open item; text already open in the ledger is not added twice.
func (l Ledger) Add(text, source string, at time.Time) (Ledger, Item, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return l, Item{}, false
	}
	for _, it := range l.Items {
		if it.State == StateOpen && strings.EqualFold(it.Text, text) {
			return l, it, false
		}
	}
	next := l
	next.Items = slices.Clone(l.Items)
	it := Item{ID: fmt.Sprintf("i%d", len(l.Items)+1), Text: text, State: StateOpen, Source: source, At: at}
	next.Items = append(next.Items, it)
	return next, it, true
}

// Set returns a copy with item id moved to state s and reason recorded; false when no item has that id.
func (l Ledger) Set(id string, s State, reason string) (Ledger, bool) {
	i := slices.IndexFunc(l.Items, func(it Item) bool { return it.ID == id })
	if i < 0 || !s.Valid() {
		return l, false
	}
	next := l
	next.Items = slices.Clone(l.Items)
	next.Items[i].State, next.Items[i].Reason = s, strings.TrimSpace(reason)
	return next, true
}

// SourceReply marks an item that came from a final reply's UNFIXED line.
const SourceReply = "unfixed"

// Entry is one item of an UNFIXED line, with the state the reply gave it.
type Entry struct {
	Text   string
	State  State
	Reason string
}

// Answer returns a copy updated from a reply's UNFIXED line; an earlier reply's item it no longer names is done.
func (l Ledger) Answer(list []Entry, at time.Time) Ledger {
	next := l
	next.Items = slices.Clone(l.Items)
	seen := make([]bool, len(list))
	for i, it := range next.Items {
		if it.State == StateDone {
			continue
		}
		j := slices.IndexFunc(list, func(e Entry) bool { return strings.EqualFold(e.Text, it.Text) })
		switch {
		case j >= 0:
			seen[j] = true
			next.Items[i].State, next.Items[i].Reason = list[j].State, list[j].Reason
		case it.Source == SourceReply:
			next.Items[i].State = StateDone
		}
	}
	for j, e := range list {
		if !seen[j] && !slices.ContainsFunc(next.Items, func(it Item) bool {
			return it.State != StateDone && strings.EqualFold(it.Text, e.Text)
		}) {
			next.Items = append(next.Items, Item{ID: fmt.Sprintf("i%d", len(next.Items)+1), Text: e.Text,
				State: e.State, Reason: e.Reason, Source: SourceReply, At: at})
		}
	}
	return next
}

// Reply is an agent's final message.
type Reply string

// Unfixed reads the reply's closing `UNFIXED: a; b (waiting: why); c (blocked: why)` line; false when it has none.
func (r Reply) Unfixed() ([]Entry, bool) {
	lines := strings.Split(strings.TrimSpace(string(r)), "\n")
	last := strings.Trim(strings.TrimSpace(lines[len(lines)-1]), "*`")
	rest, ok := strings.CutPrefix(last, "UNFIXED:")
	if !ok {
		return nil, false
	}
	rest = strings.Trim(rest, "* ")
	if strings.EqualFold(strings.TrimSuffix(rest, "."), "none") {
		return nil, true
	}
	var out []Entry
	for part := range strings.SplitSeq(rest, ";") {
		if e := Reply(strings.TrimSpace(part)).entry(); e.Text != "" {
			out = append(out, e)
		}
	}
	return out, true
}

// entry reads r as one item, taking a closing `(waiting: why)` or `(blocked: why)` off it; anything else is open.
func (r Reply) entry() Entry {
	text := string(r)
	for _, s := range []State{StateWaiting, StateBlocked} {
		head, tail, ok := strings.Cut(text, " ("+string(s)+":")
		if why, closed := strings.CutSuffix(tail, ")"); ok && closed && strings.TrimSpace(why) != "" {
			return Entry{Text: strings.TrimSpace(head), State: s, Reason: strings.TrimSpace(why)}
		}
	}
	return Entry{Text: text, State: StateOpen}
}
