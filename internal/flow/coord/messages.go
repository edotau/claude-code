package coord

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/store/statefile"
)

type readCursor struct {
	Schema    int       `json:"schema"`
	Recipient string    `json:"recipient"`
	Seq       int64     `json:"seq"`
	Rooms     []string  `json:"rooms,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Send assigns a monotonic sequence and message ID when absent, then appends msg to messages.jsonl.
func (s *Store) Send(msg subagents.Message) error {
	_, err := s.SendMessage(msg)
	return err
}

// SendMessage appends msg to messages.jsonl and returns the normalized message with Seq and ID populated.
func (s *Store) SendMessage(msg subagents.Message) (subagents.Message, error) {
	var sent subagents.Message
	err := s.withLock(func() error {
		records, err := s.readMessages()
		if err != nil {
			return err
		}
		var maxSeq int64
		for _, r := range records {
			if r.Seq > maxSeq {
				maxSeq = r.Seq
			}
		}
		sent = normalizeMessage(msg, maxSeq+1)
		return statefile.AppendJSONL(s.path(messagesFile), sent, filePerm)
	})
	if err != nil {
		return subagents.Message{}, err
	}
	return sent, nil
}

// Unread returns messages for agent (or #room) after the saved read cursor and advances the cursor.
func (s *Store) Unread(agent string) ([]subagents.Message, error) {
	handle, isRoom, err := parseTarget(agent)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(s.path(messagesFile)); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var unread []subagents.Message
	err = s.withLock(func() error {
		cur, err := s.loadCursor(handle)
		if err != nil {
			return err
		}
		records, err := s.readMessages()
		if err != nil {
			return err
		}
		maxSeq := cur.Seq
		for _, msg := range records {
			if msg.Seq <= cur.Seq {
				continue
			}
			if msg.Seq > maxSeq {
				maxSeq = msg.Seq
			}
			if matchesRecipient(msg, handle, isRoom, cur.Rooms) {
				unread = append(unread, msg)
			}
		}
		if maxSeq > cur.Seq {
			cur.Seq = maxSeq
			cur.UpdatedAt = time.Now().UTC()
			if err := s.saveCursor(handle, cur); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return unread, nil
}

// ReadUnread is an alias for Unread.
func (s *Store) ReadUnread(recipient string) ([]subagents.Message, error) {
	return s.Unread(recipient)
}

// History returns up to limit recent messages for room (or all when limit <= 0) in chronological order.
func (s *Store) History(room string, limit int) ([]subagents.Message, error) {
	if err := s.checkReady(); err != nil {
		return nil, err
	}
	records, err := s.readMessages()
	if err != nil {
		return nil, err
	}
	cleanRoom := strings.TrimSpace(room)
	var matched []subagents.Message
	for _, msg := range records {
		if cleanRoom == "" || matchesHistoryRoom(msg, cleanRoom) {
			matched = append(matched, msg)
		}
	}
	if limit > 0 && len(matched) > limit {
		matched = matched[len(matched)-limit:]
	}
	return matched, nil
}

func (s *Store) readMessages() ([]subagents.Message, error) {
	path := s.path(messagesFile)
	var out []subagents.Message
	err := statefile.ScanJSONL(path, func(m subagents.Message) error {
		if m.Seq <= 0 && m.ID != "" {
			if seq := m.ID.Seq(); seq > 0 {
				m.Seq = int64(seq)
			}
		}
		out = append(out, m)
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("coord: read messages: %w", err)
	}
	for i := range out {
		if out[i].Seq <= 0 {
			out[i].Seq = int64(i + 1)
		}
	}
	return out, nil
}

func normalizeMessage(msg subagents.Message, nextSeq int64) subagents.Message {
	if msg.Schema <= 0 {
		msg.Schema = coordSchema
	}
	if msg.At.IsZero() {
		msg.At = time.Now().UTC()
	} else {
		msg.At = msg.At.UTC()
	}
	if !msg.Type.IsValid() {
		msg.Type = subagents.MessageNote
	}
	if msg.Seq <= 0 {
		msg.Seq = nextSeq
	}
	if msg.ID == "" {
		chat := chatNameForTarget(msg.To)
		msg.ID = ids.MessageID(string(chat) + "#" + strconv.FormatInt(msg.Seq, 10))
	}
	return msg
}

func chatNameForTarget(to string) ids.ChatName {
	raw := strings.TrimLeft(strings.TrimSpace(to), "@#")
	sanitized := sanitizeToken(raw)
	if name := ids.ChatName(sanitized); name.IsValid() {
		return name
	}
	return ids.ChatName("general")
}

func parseTarget(raw string) (handle string, isRoom bool, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false, errors.New("coord: empty recipient")
	}
	isRoom = strings.HasPrefix(trimmed, "#")
	handle = sanitizeToken(strings.TrimLeft(trimmed, "@#"))
	if handle == "" {
		return "", false, fmt.Errorf("coord: invalid recipient %q", raw)
	}
	return handle, isRoom, nil
}

func matchesRecipient(msg subagents.Message, handle string, isRoom bool, rooms []string) bool {
	to := strings.TrimSpace(msg.To)
	if !isRoom && strings.EqualFold(cleanHandle(msg.From), handle) && (to == "" || strings.HasPrefix(to, "#")) {
		return false
	}
	if to == "" {
		return true
	}
	if isRoom {
		return strings.EqualFold(cleanHandle(to), handle)
	}
	if strings.HasPrefix(to, "#") {
		roomName := cleanHandle(to)
		if len(rooms) == 0 {
			return true
		}
		return slices.ContainsFunc(rooms, func(r string) bool {
			return strings.EqualFold(cleanHandle(r), roomName)
		})
	}
	return strings.EqualFold(cleanHandle(to), handle)
}

func matchesHistoryRoom(msg subagents.Message, room string) bool {
	target := cleanHandle(room)
	if target == "" {
		return true
	}
	if strings.EqualFold(cleanHandle(msg.To), target) {
		return true
	}
	if strings.EqualFold(string(msg.ID.Chat()), target) {
		return true
	}
	return strings.HasPrefix(room, "@") && strings.EqualFold(cleanHandle(msg.From), target)
}

func cleanHandle(s string) string {
	return strings.TrimLeft(strings.TrimSpace(s), "@#")
}

func sanitizeToken(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	res := strings.TrimLeft(b.String(), "._-")
	if len(res) > 64 {
		res = res[:64]
	}
	return res
}

func (s *Store) cursorPath(handle string) string {
	return s.path(cursorsSubdir, handle+".json")
}

func (s *Store) loadCursor(handle string) (readCursor, error) {
	path := s.cursorPath(handle)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return readCursor{Schema: 1, Recipient: handle}, nil
	}
	if err != nil {
		return readCursor{}, fmt.Errorf("coord: read cursor %q: %w", path, err)
	}
	var cur readCursor
	if err := json.Unmarshal(raw, &cur); err != nil {
		return readCursor{}, fmt.Errorf("coord: decode cursor %q: %w", path, err)
	}
	if cur.Schema <= 0 {
		cur.Schema = 1
	}
	if cur.Recipient == "" {
		cur.Recipient = handle
	}
	return cur, nil
}

func (s *Store) saveCursor(handle string, cur readCursor) error {
	cur.Schema = 1
	cur.Recipient = handle
	data, err := json.MarshalIndent(cur, "", "  ")
	if err != nil {
		return fmt.Errorf("coord: encode cursor %q: %w", handle, err)
	}
	return writeJSONAtomic(s.cursorPath(handle), data)
}
