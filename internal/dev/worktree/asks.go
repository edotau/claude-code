package worktree

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/schemas"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// Ask is one owner prompt of a session; a later line with the same ID and status done closes it.
type Ask struct {
	Schema  int    `json:"schema"`
	Time    int64  `json:"ts"`
	Session string `json:"session"`
	ID      string `json:"id"`
	Text    string `json:"text,omitempty"`
	Status  string `json:"status"`
}

const (
	asksSchema   = 1
	askTextRunes = 200
	askTail      = 64 << 10 // the newest asks are the open ones; a bounded read keeps the hook cheap
	askOpen      = "open"
	askDone      = "done"
	// AskAll closes every open ask of the session.
	AskAll = "all"
)

var _ = schemas.Register(schemas.Format{
	Name: "asks", Owner: "internal/dev/worktree", Kind: schemas.Log,
	Glob:    func() string { return filepath.Join(AsksDir(), "*.jsonl") },
	New:     func() any { return &Ask{} },
	Version: asksSchema, Keep: "one owner-ask ledger per session; only its last 64 KiB is read",
})

// AsksDir holds the per-session owner-ask ledgers.
func AsksDir() string { return filepath.Join(paths.StateDir(), "worktree", "asks") }

func asksFile(session string) string { return filepath.Join(AsksDir(), SessionSlug(session)+".jsonl") }

// NoteAsk appends the owner's prompt to session's ledger as an open ask and returns its id.
func NoteAsk(session, prompt string) (string, error) {
	text := textutil.CapRunes(strings.Join(strings.Fields(prompt), " "), askTextRunes, "")
	now := time.Now()
	sum := sha256.Sum256(fmt.Appendf(nil, "%d%s", now.UnixNano(), text))
	a := Ask{Schema: asksSchema, Time: now.Unix(), Session: SessionSlug(session), ID: hex.EncodeToString(sum[:2]), Text: text, Status: askOpen}
	return a.ID, appendAsk(asksFile(session), a)
}

// CloseAsk marks the open ask id (or every open one for AskAll) done and returns how many it closed.
func CloseAsk(session, id string) (int, error) {
	open, err := OpenAsks(session)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, a := range open {
		if id != AskAll && a.ID != id {
			continue
		}
		if err := appendAsk(asksFile(session), Ask{Schema: asksSchema, Time: time.Now().Unix(), Session: a.Session, ID: a.ID, Status: askDone}); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// appendAsk is the ask ledger's one writer.
func appendAsk(file string, a Ask) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return paths.AppendLine(file, b)
}

// readTail is the last askTail bytes of file; a missing file is empty.
func readTail(file string) ([]byte, error) {
	f, err := os.Open(file)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil {
		return nil, err
	} else if st.Size() > askTail {
		if _, err := f.Seek(st.Size()-askTail, io.SeekStart); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(f)
}

// OpenAsks is session's asks no done line follows, oldest first, from the ledger's last askTail bytes.
func OpenAsks(session string) ([]Ask, error) {
	b, err := readTail(asksFile(session))
	if err != nil {
		return nil, err
	}
	var open []Ask
	for line := range bytes.SplitSeq(b, []byte{'\n'}) {
		var a Ask
		if json.Unmarshal(line, &a) != nil || a.ID == "" { // a torn first line of the tail fails here
			continue
		}
		if a.Status == askDone {
			open = slices.DeleteFunc(open, func(o Ask) bool { return o.ID == a.ID })
		} else {
			open = append(open, a)
		}
	}
	return open, nil
}

// AsksContext renders session's open asks but skip (the one just noted) in at most maxLines lines, or "" if none.
func AsksContext(session, skip string, maxLines int) (string, error) {
	open, err := OpenAsks(session)
	open = slices.DeleteFunc(open, func(a Ask) bool { return skip != "" && a.ID == skip })
	if err != nil || len(open) == 0 {
		return "", err
	}
	lines := []string{fmt.Sprintf("OPEN ASKS (oldest first; answer or dispatch each, never drop one; close with "+
		"`claude-code failures done --ask <id|all> --session %s`):", SessionSlug(session))}
	room := maxLines - 1
	shown := open
	if len(open) > room {
		shown = open[:room-1]
	}
	for _, a := range shown {
		lines = append(lines, fmt.Sprintf("[%s] %s", a.ID, textutil.CapRunes(a.Text, 120, "…")))
	}
	if len(shown) < len(open) {
		lines = append(lines, fmt.Sprintf("… %d more open", len(open)-len(shown)))
	}
	return strings.Join(lines, "\n"), nil
}
