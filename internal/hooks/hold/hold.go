// Package hold keeps any agent's session working at Stop while its open-items ledger has an open item.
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

// Hold brings the ledger up to date with the reply's UNFIXED line, then holds while any item is open.
// A stop marked LetStop and an error go through.
func (h *Holder) Hold(ctx context.Context, in event.HookInput) event.StopHold {
	if in.Event != event.Stop || in.SessionID == "" {
		return event.StopHold{}
	}
	l, err := statefile.ReadOpenItems(h.dir, in.SessionID)
	if err != nil {
		return event.StopHold{Notice: "open items: " + err.Error()}
	}
	before := l.Digest()
	if list, ok := openitems.Reply(finalReply(ctx, in)).Unfixed(); ok {
		l = l.Answer(list, h.now())
	}
	open := l.Open()
	if len(open) == 0 || in.LetStop {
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

// reason asks for the work first; an item closes by the reply's text alone, so a sandboxed agent can close one too.
func reason(open []openitems.Item) string {
	return fmt.Sprintf("%d open item(s) in this session: %s. Finish each one now. "+
		"Then give your whole final reply again, ending with one line that lists what is still open: "+
		"`UNFIXED: none`, or `UNFIXED: <item>; <item>`. Copy an item's text and add `(waiting: <why>)` when only the user "+
		"can move it, or `(blocked: <why>)` when it cannot proceed; those two do not hold the session.", len(open), list(open))
}

func list(items []openitems.Item) string {
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = "[" + it.ID + "] " + it.Text
	}
	return strings.Join(parts, "; ")
}
