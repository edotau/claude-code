// Package hold keeps a Claude session working at Stop while its open-items ledger has an open item (owner, 2026-12-16).
package hold

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/openitems"
	"github.com/edotau/claude-code/internal/store/statefile"
)

// maxHolds is how many holds in a row with an unchanged ledger keep a session going before the stop is let through.
const maxHolds = 3

// Holder reads and updates the ledgers under <state>/open-items.
type Holder struct {
	dir string
	now func() time.Time
}

// New returns the holder for stateDir's ledgers.
func New(stateDir string) *Holder {
	return &Holder{dir: Dir(stateDir), now: time.Now}
}

// Dir is where the ledgers live under stateDir.
func Dir(stateDir string) string { return filepath.Join(stateDir, "open-items") }

// Hold adds the reply's UNFIXED items, then holds while any item is open; errors let the stop through.
func (h *Holder) Hold(_ context.Context, in event.HookInput) event.StopHold {
	if in.Event != event.Stop || in.SessionID == "" {
		return event.StopHold{}
	}
	l, err := statefile.ReadOpenItems(h.dir, in.SessionID)
	if err != nil {
		return event.StopHold{Notice: "open items: " + err.Error()}
	}
	before := l.Digest()
	for _, text := range openitems.Reply(in.LastAssistantMessage).Unfixed() {
		l, _, _ = l.Add(text, "unfixed", h.now())
	}
	open := l.Open()
	if len(open) == 0 {
		return h.settle(l, before, event.StopHold{})
	}
	digest := l.Digest()
	if in.StopHookActive && digest == l.HeldDigest {
		l.Holds++
	} else {
		l.Holds = 1
	}
	l.HeldDigest = digest
	if l.Holds > maxHolds {
		l.Holds = 0
		return h.settle(l, "", event.StopHold{Notice: fmt.Sprintf(
			"open items: %d still open after %d holds with no change; stopping. %s", len(open), maxHolds, list(open))})
	}
	return h.settle(l, "", event.StopHold{Hold: true, Reason: reason(open)})
}

// settle writes l when it changed and returns out, or a notice when the write fails.
func (h *Holder) settle(l openitems.Ledger, before string, out event.StopHold) event.StopHold {
	if before != "" && l.Digest() == before && l.Holds == 0 {
		return out
	}
	if err := statefile.WriteOpenItems(h.dir, l); err != nil {
		out.Hold, out.Reason = false, ""
		out.Notice = strings.TrimSpace(out.Notice + " open items not saved: " + err.Error())
	}
	return out
}

func reason(open []openitems.Item) string {
	return fmt.Sprintf("%d open item(s) in this session: %s. Finish each, then run `claude-code items done <id>`; "+
		"if it needs the owner run `claude-code items wait <id> --reason <why>`, or `claude-code items block <id> "+
		"--reason <why>` when it cannot proceed.", len(open), list(open))
}

func list(items []openitems.Item) string {
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = "[" + it.ID + "] " + it.Text
	}
	return strings.Join(parts, "; ")
}
