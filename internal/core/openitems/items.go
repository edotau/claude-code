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

// Digest fingerprints every item's id and state, so a hold can tell whether anything changed since the last one.
func (l Ledger) Digest() string {
	h := sha256.New()
	for _, it := range l.Items {
		fmt.Fprintf(h, "%s=%s\n", it.ID, it.State)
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

// Reply is an agent's final message.
type Reply string

// Unfixed reads the reply's closing `UNFIXED: a; b` line into its items; `UNFIXED: none` or no such line is nil.
func (r Reply) Unfixed() []string {
	lines := strings.Split(strings.TrimSpace(string(r)), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	rest, ok := strings.CutPrefix(last, "UNFIXED:")
	if !ok || strings.EqualFold(strings.TrimSpace(rest), "none") {
		return nil
	}
	var out []string
	for part := range strings.SplitSeq(rest, ";") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}
