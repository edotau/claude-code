package coord

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/store/statefile"
)

// Post records an open owner/peer ask in asks.jsonl.
func (s *Store) Post(a subagents.Ask) error {
	_, err := s.OpenAsk(a)
	return err
}

// OpenAsk records an open question/ask in asks.jsonl, assigning an AskID if empty.
func (s *Store) OpenAsk(a subagents.Ask) (subagents.Ask, error) {
	var opened subagents.Ask
	err := s.withLock(func() error {
		asks, err := s.readAsks()
		if err != nil {
			return err
		}
		opened = normalizeAsk(a, len(asks)+1)
		asks = upsertAsk(asks, opened)
		return s.writeAsks(asks)
	})
	if err != nil {
		return subagents.Ask{}, err
	}
	return opened, nil
}

// ResolveAsk marks the ask identified by id as closed and records resolution when non-empty.
func (s *Store) ResolveAsk(id ids.AskID, resolution string) error {
	target := strings.TrimSpace(string(id))
	if target == "" {
		return errors.New("coord: empty ask id")
	}
	return s.withLock(func() error {
		asks, err := s.readAsks()
		if err != nil {
			return err
		}
		idx := -1
		for i := range asks {
			if string(asks[i].ID) == target {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fmt.Errorf("coord: ask %q not found", id)
		}
		asks[idx].Status = status.AskClosed
		if trimmed := strings.TrimSpace(resolution); trimmed != "" {
			if asks[idx].Text == "" {
				asks[idx].Text = trimmed
			} else {
				asks[idx].Text = asks[idx].Text + "\n" + trimmed
			}
		}
		return s.writeAsks(asks)
	})
}

// AnswerAsk is an alias for ResolveAsk.
func (s *Store) AnswerAsk(id ids.AskID, answer string) error {
	return s.ResolveAsk(id, answer)
}

// Open returns all currently open asks in chronological order.
func (s *Store) Open() ([]subagents.Ask, error) {
	return s.ListAsks(true)
}

// ListAsks returns all asks or only open asks in order.
func (s *Store) ListAsks(onlyOpen bool) ([]subagents.Ask, error) {
	if err := s.checkReady(); err != nil {
		return nil, err
	}
	asks, err := s.readAsks()
	if err != nil {
		return nil, err
	}
	if !onlyOpen {
		return asks, nil
	}
	var open []subagents.Ask
	for _, a := range asks {
		if a.Status == status.AskOpen {
			open = append(open, a)
		}
	}
	return open, nil
}

func (s *Store) readAsks() ([]subagents.Ask, error) {
	path := s.path(asksFile)
	var rows []subagents.Ask
	err := statefile.ScanJSONL(path, func(a subagents.Ask) error {
		rows = append(rows, a)
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("coord: read asks: %w", err)
	}
	var merged []subagents.Ask
	for _, a := range rows {
		merged = upsertAsk(merged, a)
	}
	return merged, nil
}

func (s *Store) writeAsks(asks []subagents.Ask) error {
	var buf bytes.Buffer
	for _, a := range asks {
		if a.Schema <= 0 {
			a.Schema = coordSchema
		}
		line, err := json.Marshal(a)
		if err != nil {
			return fmt.Errorf("coord: encode ask: %w", err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return writeJSONAtomic(s.path(asksFile), buf.Bytes())
}

func upsertAsk(list []subagents.Ask, a subagents.Ask) []subagents.Ask {
	for i := range list {
		if list[i].ID == a.ID {
			list[i] = a
			return list
		}
	}
	return append(list, a)
}

func normalizeAsk(a subagents.Ask, seq int) subagents.Ask {
	if a.Schema <= 0 {
		a.Schema = coordSchema
	}
	if a.At.IsZero() {
		a.At = time.Now().UTC()
	} else {
		a.At = a.At.UTC()
	}
	a.Session = sanitizeSessionSlug(a.Session)
	if a.ID == "" {
		a.ID = ids.AskID(a.Session + "#" + randomHex4(seq))
	}
	if !a.Status.IsValid() {
		a.Status = status.AskOpen
	}
	return a
}

func sanitizeSessionSlug(session string) string {
	s := strings.ToLower(strings.TrimSpace(session))
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "session"
	}
	return slug
}

func randomHex4(fallback int) string {
	var raw [2]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return hex.EncodeToString(raw[:])
	}
	return fmt.Sprintf("%04x", fallback&0xffff)
}
