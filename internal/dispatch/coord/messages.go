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
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/store/statefile"
)

const newSessionReplayWindow = 30 * time.Minute

// RoomSummary describes one active #room or @agent channel in the coordination store.
type RoomSummary struct {
	Name     string    `json:"name"`
	Kind     string    `json:"kind"`
	Messages int       `json:"messages"`
	LastSeq  int64     `json:"last_seq"`
	LastAt   time.Time `json:"last_at"`
	LastFrom string    `json:"last_from,omitempty"`
	LastText string    `json:"last_text,omitempty"`
}

type readCursor struct {
	Schema    int       `json:"schema"`
	Recipient string    `json:"recipient"`
	Seq       int64     `json:"seq"`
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

// UnreadFor returns unread messages for recipient using a per-session cursor when sessionID is non-empty.
func (s *Store) UnreadFor(recipient, sessionID string) ([]subagents.Message, error) {
	if err := s.checkReady(); err != nil {
		return nil, err
	}
	handle, isRoom, err := parseTarget(recipient)
	if err != nil {
		return nil, err
	}
	msgPath := s.path(messagesFile)
	info, statErr := os.Stat(msgPath)
	if errors.Is(statErr, os.ErrNotExist) {
		return nil, nil
	}
	cursorKey, sid := cursorKeyFor(handle, sessionID)
	s.cursorMu.Lock()
	defer s.cursorMu.Unlock()
	sz, modNS := fileStamp(info, statErr)
	if cur, ok := s.cursors[cursorKey]; ok && cur.Seq > 0 && statErr == nil && cur.MsgSize == sz && cur.MsgModNS == modNS {
		return nil, nil
	}
	cur, err := s.loadCursor(cursorKey)
	if err != nil || (statErr == nil && cur.Seq > 0 && cur.MsgSize == sz && cur.MsgModNS == modNS) {
		if err == nil {
			s.cacheCursor(cursorKey, cur)
		}
		return nil, err
	}
	var unread []subagents.Message
	err = s.withLock(func() error {
		var readErr error
		unread, readErr = s.advanceCursor(cursorKey, handle, isRoom, sid != "")
		return readErr
	})
	if err != nil {
		return nil, err
	}
	return unread, nil
}

// advanceCursor rechecks both files under the writer lock because another process may have consumed the messages.
func (s *Store) advanceCursor(key, handle string, isRoom, perSession bool) ([]subagents.Message, error) {
	cur, err := s.loadCursor(key)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(s.path(messagesFile))
	if err != nil {
		return nil, err
	}
	size, stamp := fileStamp(info, nil)
	if cur.Seq > 0 && cur.MsgSize == size && cur.MsgModNS == stamp {
		s.cacheCursor(key, cur)
		return nil, nil
	}
	records, err := s.messagesSince(cur, size)
	if err != nil {
		return nil, err
	}
	unread, cur := collectUnread(records, cur, handle, isRoom, perSession)
	return unread, s.syncCursor(key, cur, size, stamp)
}

// messagesSince resumes the append-only inbox; legacy rows need the full log for positional sequence numbers.
func (s *Store) messagesSince(cur readCursor, size int64) ([]subagents.Message, error) {
	if cur.Seq <= 0 || cur.MsgSize <= 0 || cur.MsgSize >= size {
		return s.readMessages()
	}
	var rows []subagents.Message
	legacy := false
	err := statefile.ScanJSONLFrom(s.path(messagesFile), cur.MsgSize, func(msg subagents.Message) error {
		legacy = legacy || msg.Seq <= 0
		rows = append(rows, msg)
		return nil
	})
	if err != nil || legacy {
		return s.readMessages()
	}
	return rows, nil
}

func cursorKeyFor(handle, sessionID string) (string, string) {
	sid := sanitizeToken(sessionID)
	if sid != "" {
		return sanitizeToken(handle + "-" + sid), sid
	}
	return handle, ""
}

func fileStamp(info os.FileInfo, err error) (int64, int64) {
	if err != nil || info == nil {
		return 0, 0
	}
	return info.Size(), info.ModTime().UnixNano()
}

func (s *Store) syncCursor(key string, cur readCursor, sz, modNS int64) error {
	if cur.Seq > 0 && (!cur.UpdatedAt.IsZero() || cur.MsgSize != sz || cur.MsgModNS != modNS) {
		cur.MsgSize, cur.MsgModNS = sz, modNS
		if cur.UpdatedAt.IsZero() {
			cur.UpdatedAt = time.Now().UTC()
		}
		if err := s.saveCursor(key, cur); err != nil {
			return err
		}
	}
	s.cacheCursor(key, cur)
	return nil
}

func (s *Store) cacheCursor(key string, cur readCursor) {
	if s.cursors == nil {
		s.cursors = make(map[string]readCursor)
	}
	s.cursors[key] = cur
}

// collectUnread clears UpdatedAt when no new sequence was seen to signal that the cursor need not be written.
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
		if matchesRecipient(msg, handle, isRoom) {
			unread = append(unread, msg)
		}
	}
	if maxSeq > cur.Seq {
		cur.Seq, cur.UpdatedAt = maxSeq, time.Now().UTC()
	} else {
		cur.UpdatedAt = time.Time{}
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
	out, err := scanRows[subagents.Message](s.path(messagesFile), "read messages")
	if err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Seq <= 0 && out[i].ID != "" {
			if seq := out[i].ID.Seq(); seq > 0 {
				out[i].Seq = int64(seq)
			}
		}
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

func matchesRecipient(msg subagents.Message, handle string, isRoom bool) bool {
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
		return true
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

// saveCursor skips fsync: a lost cursor only rescans the messages, and loadCursor reports a torn one.
func (s *Store) saveCursor(handle string, cur readCursor) error {
	cur.Schema = 1
	cur.Recipient = handle
	data, err := json.MarshalIndent(cur, "", "  ")
	if err != nil {
		return fmt.Errorf("coord: encode cursor %q: %w", handle, err)
	}
	return fsx.WriteAtomicNoSync(s.cursorPath(handle), append(data, '\n'), filePerm)
}
