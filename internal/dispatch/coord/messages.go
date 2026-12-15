package coord

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/store/statefile"
)

const newSessionReplayWindow = 30 * time.Minute

// RoomSummary describes one active #room or @agent channel in the coordination store.
type RoomSummary struct {
	Name     string    `json:"name"`
	Kind     string    `json:"kind"`
	Messages int       `json:"messages"`
	LastSeq  int64     `json:"last_seq"`
	LastAt   time.Time `json:"last_at,omitempty"`
	LastFrom string    `json:"last_from,omitempty"`
	LastText string    `json:"last_text,omitempty"`
}

type readCursor struct {
	Schema    int       `json:"schema"`
	Recipient string    `json:"recipient"`
	Seq       int64     `json:"seq"`
	Rooms     []string  `json:"rooms,omitempty"`
	MsgSize   int64     `json:"msg_size,omitempty"`
	MsgModNS  int64     `json:"msg_mod_ns,omitempty"`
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
	return s.UnreadFor(agent, "")
}

// cursorStamp is the part of readCursor that says which messages.jsonl state the cursor has caught up with.
type cursorStamp struct {
	Seq      int64 `json:"seq"`
	MsgSize  int64 `json:"msg_size"`
	MsgModNS int64 `json:"msg_mod_ns"`
}

func (s *Store) cursorMatchesMsg(cursorKey string, info os.FileInfo) bool {
	if info == nil {
		return false
	}
	raw, err := os.ReadFile(s.cursorPath(cursorKey))
	if err != nil {
		return false
	}
	var cur cursorStamp
	return json.Unmarshal(raw, &cur) == nil && cur.Seq > 0 && cur.MsgSize == info.Size() && cur.MsgModNS == info.ModTime().UnixNano()
}

// UnreadFor returns unread messages for recipient using a per-session cursor when sessionID is non-empty.
func (s *Store) UnreadFor(recipient, sessionID string) ([]subagents.Message, error) {
	handle, isRoom, err := parseTarget(recipient)
	if err != nil {
		return nil, err
	}
	msgPath := s.path(messagesFile)
	info, statErr := os.Stat(msgPath)
	if errors.Is(statErr, os.ErrNotExist) {
		return nil, nil
	}
	cursorKey, sid := handle, sanitizeToken(sessionID)
	if sid != "" {
		cursorKey = sanitizeToken(handle + "-" + sid)
	}
	// Fast path: when messages.jsonl size+mtime match the cursor's caught-up stamp, skip flock and JSONL parse.
	if statErr == nil && s.cursorMatchesMsg(cursorKey, info) {
		return nil, nil
	}
	var unread []subagents.Message
	err = s.withLock(func() error {
		cur, err := s.loadCursor(cursorKey)
		if err != nil {
			return err
		}
		var sz, modNS int64
		if fi, ferr := os.Stat(msgPath); ferr == nil {
			sz, modNS = fi.Size(), fi.ModTime().UnixNano()
			if cur.Seq > 0 && cur.MsgSize == sz && cur.MsgModNS == modNS {
				return nil
			}
		}
		records, err := s.readMessages()
		if err != nil {
			return err
		}
		unread, cur = collectUnread(records, cur, handle, isRoom, sid != "")
		if cur.Seq > 0 && (!cur.UpdatedAt.IsZero() || cur.MsgSize != sz || cur.MsgModNS != modNS) {
			cur.MsgSize, cur.MsgModNS = sz, modNS
			if cur.UpdatedAt.IsZero() {
				cur.UpdatedAt = time.Now().UTC()
			}
			return s.saveCursor(cursorKey, cur)
		}
		return nil
	})
	return unread, err
}

func collectUnread(
	records []subagents.Message, cur readCursor, handle string, isRoom, perSession bool,
) ([]subagents.Message, readCursor) {
	var cutoff time.Time
	if perSession && cur.Seq == 0 && cur.UpdatedAt.IsZero() {
		cutoff = time.Now().UTC().Add(-newSessionReplayWindow)
	}
	maxSeq := cur.Seq
	var unread []subagents.Message
	for _, msg := range records {
		if msg.Seq <= cur.Seq {
			continue
		}
		maxSeq = max(maxSeq, msg.Seq)
		if !cutoff.IsZero() && !msg.At.IsZero() && msg.At.Before(cutoff) {
			continue
		}
		if matchesRecipient(msg, handle, isRoom, cur.Rooms) {
			unread = append(unread, msg)
		}
	}
	if maxSeq > cur.Seq {
		cur.Seq, cur.UpdatedAt = maxSeq, time.Now().UTC()
	} else {
		cur.UpdatedAt = time.Time{} // signal no write needed
	}
	return unread, cur
}

// Rooms lists active #rooms (always including #general) and @agent channels sorted by recency.
func (s *Store) Rooms() ([]RoomSummary, error) {
	records, err := s.readMessages()
	if err != nil {
		return nil, err
	}
	byName := map[string]*RoomSummary{"#general": {Name: "#general", Kind: "room"}}
	for _, msg := range records {
		recordRoomMessage(byName, msg)
	}
	out := make([]RoomSummary, 0, len(byName))
	for _, r := range byName {
		out = append(out, *r)
	}
	slices.SortFunc(out, func(a, b RoomSummary) int {
		if a.Name == "#general" {
			return -1
		}
		if b.Name == "#general" {
			return 1
		}
		if c := cmp.Compare(b.LastSeq, a.LastSeq); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out, nil
}

func recordRoomMessage(byName map[string]*RoomSummary, msg subagents.Message) {
	to := strings.TrimSpace(msg.To)
	preview := previewText(msg.Text, 120)
	touch := func(name, kind string) {
		r, ok := byName[name]
		if !ok {
			r = &RoomSummary{Name: name, Kind: kind}
			byName[name] = r
		}
		r.Messages++
		if msg.Seq >= r.LastSeq {
			r.LastSeq, r.LastAt, r.LastFrom, r.LastText = msg.Seq, msg.At, msg.From, preview
		}
	}
	if to == "" {
		touch("#general", "room")
	} else if strings.HasPrefix(to, "#") {
		if name := sanitizeToken(strings.TrimLeft(to, "#")); name != "" {
			touch("#"+name, "room")
		}
	} else if name := sanitizeToken(strings.TrimLeft(to, "@")); name != "" {
		touch("@"+name, "agent")
	}
	if from := sanitizeToken(strings.TrimLeft(msg.From, "@")); from != "" {
		if _, exists := byName["@"+from]; !exists {
			byName["@"+from] = &RoomSummary{Name: "@" + from, Kind: "agent"}
		}
	}
}

func previewText(s string, maxRunes int) string {
	flat := strings.Join(strings.Fields(s), " ")
	runes := []rune(flat)
	if len(runes) <= maxRunes {
		return flat
	}
	return string(runes[:maxRunes-1]) + "…"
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
	if isCleanToken(s) {
		return s
	}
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

// isCleanToken reports that sanitizeToken would return s unchanged.
func isCleanToken(s string) bool {
	if s == "" || len(s) > 64 || strings.IndexByte("._-", s[0]) >= 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func (s *Store) cursorPath(handle string) string {
	return filepath.Join(s.dir, cursorsSubdir, handle+".json")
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
