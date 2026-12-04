// Messages: named threads between Claude sessions and external agents; one append-only log and a cursor per reader.

package worktree

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/schemas"
)

const (
	msgSchema    = 1
	msgTextMax   = 4000    // bytes of one post's text
	msgFileMax   = 8 << 20 // bytes of one attachment
	msgNoticeCut = 200     // runes of a post a live session's notice carries
	msgKind      = "msg"
)

// ErrMsgInput marks a refused chat name, empty or oversize text or unreadable attachment: a usage error.
var ErrMsgInput = errors.New("chat input")

var chatNameRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`) })

// MsgFile is one attachment: where it came from and the copy kept under the chat.
type MsgFile struct {
	Path string `json:"path"`
	Copy string `json:"copy"`
}

// Message is one post in a chat's log.
type Message struct {
	Schema int       `json:"schema"`
	Seq    int64     `json:"seq"`
	TS     int64     `json:"ts"`
	From   string    `json:"from"`
	Text   string    `json:"text"`
	Files  []MsgFile `json:"files"`
}

var _ = schemas.Register(schemas.Format{
	Name: "msg-log", Owner: "internal/dev/worktree", Kind: schemas.Log,
	Glob:    func() string { return filepath.Join(msgsDir(), "*", "log.jsonl") },
	New:     func() any { return &Message{} },
	Version: msgSchema, Keep: "chat threads and their attachments stay until the chat directory is removed",
})

func msgsDir() string { return filepath.Join(paths.StateDir(), "msgs") }

func chatLog(chat string) string { return filepath.Join(msgsDir(), chat, "log.jsonl") }

func chatCursor(chat, member string) string {
	return filepath.Join(msgsDir(), chat, "members", member+".seq")
}

func checkName(kind, s string) error {
	if !chatNameRe().MatchString(s) {
		return fmt.Errorf("%w: %s %q must match %s", ErrMsgInput, kind, s, chatNameRe())
	}
	return nil
}

// checkChat accepts a chat id: @name (one member's inbox) or #name (a named chat); the two never collide.
func checkChat(chat string) error {
	if chat == "" || !strings.ContainsRune("@#", rune(chat[0])) {
		return fmt.Errorf("%w: chat %q starts with @ (a member) or # (a chat)", ErrMsgInput, chat)
	}
	return checkName("chat", chat[1:])
}

// PostMsg stores a post and its files, then notifies live Claude members; a notify error still returns the Message.
func PostMsg(chat, from, text string, files []string) (Message, error) {
	chat = broadcastChat(chat)
	if err := errors.Join(checkChat(chat), checkName("sender", from)); err != nil {
		return Message{}, err
	}
	if len(text) > msgTextMax {
		return Message{}, fmt.Errorf("%w: text is %d bytes (cap %d): send it as a --file", ErrMsgInput, len(text), msgTextMax)
	}
	if strings.TrimSpace(text) == "" && len(files) == 0 {
		return Message{}, fmt.Errorf("%w: nothing to post", ErrMsgInput)
	}
	atts, err := readAttachments(files)
	if err != nil {
		return Message{}, err
	}
	var msg Message
	err = paths.WithFileLock(chatLog(chat), func() error {
		var perr error
		msg, perr = appendPost(chat, from, text, atts)
		return perr
	})
	if err != nil {
		return Message{}, err
	}
	if err := enrollPost(chat, from, text); err != nil {
		return msg, err
	}
	return msg, notifyChat(chat, msg)
}

type attachment struct {
	orig, base string
	data       []byte
}

func readAttachments(files []string) ([]attachment, error) {
	out := make([]attachment, 0, len(files))
	for _, f := range files {
		abs, err := filepath.Abs(f)
		if err != nil {
			return nil, err
		}
		fh, err := os.Open(abs)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrMsgInput, err)
		}
		data, err := io.ReadAll(io.LimitReader(fh, msgFileMax+1))
		err = errors.Join(err, fh.Close())
		switch {
		case err != nil:
			return nil, fmt.Errorf("%w: read %s: %v", ErrMsgInput, abs, err)
		case len(data) > msgFileMax:
			return nil, fmt.Errorf("%w: %s is over %d bytes", ErrMsgInput, abs, msgFileMax)
		}
		out = append(out, attachment{orig: abs, base: paths.Slug(filepath.Base(abs), "._", 80, "file"), data: data})
	}
	return out, nil
}

// appendPost stores atts and the post under the log lock the caller holds.
func appendPost(chat, from, text string, atts []attachment) (Message, error) {
	prior, err := readChatLog(chatLog(chat))
	if err != nil {
		return Message{}, err
	}
	lines, torn, err := chatLogTail(chatLog(chat))
	if err != nil {
		return Message{}, err
	}
	// A skipped corrupt line still held a sequence: count it, so the next post never reuses one a reader acknowledged.
	msg := Message{Schema: msgSchema, Seq: max(lastSeq(prior), lines) + 1, TS: time.Now().Unix(), From: from, Text: text}
	for i, a := range atts {
		// the index keeps two attachments with one base name apart
		dest := filepath.Join(msgsDir(), chat, "files", strconv.FormatInt(msg.Seq, 10)+"-"+strconv.Itoa(i)+"-"+a.base)
		if err := paths.AtomicWrite(dest, a.data, 0o600); err != nil {
			return Message{}, err
		}
		msg.Files = append(msg.Files, MsgFile{Path: a.orig, Copy: dest})
	}
	line, err := json.Marshal(msg)
	if err != nil {
		return Message{}, err
	}
	f, err := os.OpenFile(chatLog(chat), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return Message{}, err
	}
	if torn { // end the torn tail first, or this post would be glued onto it and lost with it
		line = append([]byte{'\n'}, line...)
	}
	_, err = f.Write(append(line, '\n'))
	return msg, errors.Join(err, f.Close())
}

// chatLogTail counts the log's non-empty lines and reports a last line with no newline (a write cut short).
func chatLogTail(file string) (lines int64, torn bool, err error) {
	raw, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) > 0 {
			lines++
		}
	}
	return lines, len(raw) > 0 && raw[len(raw)-1] != '\n', nil
}

func lastSeq(log []Message) int64 {
	if len(log) == 0 {
		return 0
	}
	return log[len(log)-1].Seq
}

func readChatLog(file string) ([]Message, error) {
	raw, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Message
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		var m Message
		if json.Unmarshal(line, &m) == nil { // a torn or corrupt line is skipped, as parseFailures does
			out = append(out, m)
		}
	}
	return out, nil
}

// joinChat makes name a member (cursor 0) unless it already is.
func joinChat(chat, name string) error {
	cur := chatCursor(chat, name)
	if err := os.MkdirAll(filepath.Dir(cur), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(cur, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.WriteString("0")
	return errors.Join(err, f.Close())
}

// ReadMsgs returns the posts in chat newer than reader's cursor that reader did not send, then advances the cursor.
func ReadMsgs(chat, reader string) ([]Message, error) {
	chat = broadcastChat(chat)
	if err := errors.Join(checkChat(chat), checkName("reader", reader)); err != nil {
		return nil, err
	}
	logPath := chatLog(chat)
	if _, err := os.Stat(logPath); errors.Is(err, fs.ErrNotExist) {
		return nil, nil // reading a chat nobody wrote to creates nothing, not even its lock
	}
	cur := chatCursor(chat, reader)
	if readMsgsQuiet(logPath, cur) {
		return nil, nil
	}
	var out []Message
	err := paths.WithFileLock(logPath, func() error {
		log, err := readChatLog(logPath)
		if err != nil {
			return err
		}
		seen := readInt(cur)
		for _, m := range log {
			if m.Seq > seen && m.From != reader {
				out = append(out, m)
			}
		}
		if _, serr := os.Stat(cur); serr == nil && lastSeq(log) <= seen {
			return nil
		}
		return paths.AtomicWrite(cur, []byte(strconv.FormatInt(max(seen, lastSeq(log)), 10)), 0o600)
	})
	return out, err
}

const msgTailBytes = 16 << 10

// readMsgsQuiet reports cursor exists and the chat log's final line has seq <= cursor, skipping lock and full decode.
func readMsgsQuiet(logPath, curPath string) bool {
	raw, err := os.ReadFile(curPath)
	if err != nil {
		return false
	}
	seen, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || seen < 0 {
		return false
	}
	last, ok := chatLastSeq(logPath)
	return ok && last <= seen
}

// readChatTail returns up to msgTailBytes from the end of logPath; truncated reports bytes were skipped.
func readChatTail(logPath string) (tail []byte, truncated bool, err error) {
	f, err := os.Open(logPath)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	start := max(int64(0), fi.Size()-msgTailBytes)
	// Section bound keeps appends landing after Stat out of the read (cap holds under concurrent writers).
	tail, err = io.ReadAll(io.NewSectionReader(f, start, fi.Size()-start))
	return tail, start > 0, err
}

// chatLastSeq parses the seq of the final JSON line in logPath's tail; ok is false on oversized or malformed tails.
func chatLastSeq(logPath string) (int64, bool) {
	raw, truncated, err := readChatTail(logPath)
	if err != nil {
		return 0, false
	}
	if len(raw) == 0 {
		return 0, true // empty log
	}
	if raw[len(raw)-1] != '\n' {
		return 0, false // unterminated final line (append in flight): fall back to full locked scan
	}
	tail := bytes.TrimRight(raw, "\r\n ")
	if len(tail) == 0 {
		return 0, false
	}
	if i := bytes.LastIndexByte(tail, '\n'); i >= 0 {
		tail = tail[i+1:]
	} else if truncated {
		return 0, false // line spans past msgTailBytes: fall back to full locked scan
	}
	var head struct {
		Seq int64 `json:"seq"`
	}
	if json.Unmarshal(tail, &head) != nil || head.Seq <= 0 {
		return 0, false
	}
	return head.Seq, true
}

// ChatsFor lists the chats reader is a member of, sorted.
func ChatsFor(reader string) ([]string, error) {
	if err := checkName("reader", reader); err != nil {
		return nil, err
	}
	hits, err := filepath.Glob(chatCursor("*", reader))
	if err != nil {
		return nil, err
	}
	chats := make([]string, 0, len(hits))
	for _, h := range hits {
		chat := filepath.Base(filepath.Dir(filepath.Dir(h)))
		if chat[0] == '@' && chat != "@"+reader {
			continue // an older store made a sender a member of the inbox it posted to
		}
		chats = append(chats, chat)
	}
	if _, err := os.Stat(chatLog("#all")); err == nil && !slices.Contains(chats, "#all") {
		chats = append(chats, "#all")
	}
	slices.Sort(chats)
	return chats, nil
}

// notifyChat copies msg into the inbox of every live Claude member but the sender; other members pull.
func notifyChat(chat string, msg Message) error {
	hits, err := filepath.Glob(chatCursor(chat, "*"))
	if err != nil {
		return err
	}
	live := liveSessionIDs()
	var errs []error
	for _, h := range hits {
		name := strings.TrimSuffix(filepath.Base(h), ".seq")
		if chat[0] == '@' && name != chat[1:] {
			continue // an inbox notifies its owner only, whatever an older store's member list says
		}
		if id, ok := live[name]; ok && name != msg.From {
			errs = append(errs, Append(id, Notice{TS: time.Now().Unix(), From: msg.From + " in " + chat, Kind: msgKind,
				Text: msgNotice(chat, msg)}))
		}
	}
	return errors.Join(errs...)
}

func msgNotice(chat string, msg Message) string {
	if PanelActive() {
		return fmt.Sprintf("[chat] %s in %s (open in chat panel)", msg.From, chat)
	}
	runes := []rune(strings.Join(strings.Fields(msg.Text), " "))
	text := string(runes[:min(len(runes), msgNoticeCut)])
	if len(runes) > msgNoticeCut || len(msg.Files) > 0 {
		text += " read: claude-code agents msg '" + chat + "'"
	}
	return text
}

// SessionEntry is one <config>/sessions/<pid>.json: Claude Code's own record of a running CLI process.
type SessionEntry struct {
	PID       int    `json:"pid"`
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Name      string `json:"name"`
	Status    string `json:"status"` // idle|busy|waiting
	Kind      string `json:"kind"`   // interactive|bg
	ProcStart string `json:"procStart"`
}

// memberName is a registry entry's chat member name: its session name, else the first 8 characters of its id.
func (s SessionEntry) memberName() string {
	name := s.Name
	if name == "" && len(s.SessionID) >= 8 {
		name = s.SessionID[:8]
	}
	return paths.Slug(name, "", 64, "")
}

// ReadSessions reads <claudeDir>/sessions/<pid>.json, live or not.
func ReadSessions(claudeDir string) []SessionEntry {
	files, _ := filepath.Glob(filepath.Join(claudeDir, "sessions", "*.json"))
	var out []SessionEntry
	for _, f := range files {
		var e SessionEntry
		if b, err := os.ReadFile(f); err == nil && json.Unmarshal(b, &e) == nil && e.SessionID != "" && e.PID > 0 {
			out = append(out, e)
		}
	}
	return out
}

// liveSessionIDs maps member name → session id for every live registered Claude session.
func liveSessionIDs() map[string]string {
	out := map[string]string{}
	for _, e := range ReadSessions(paths.ConfigDir()) {
		if name := e.memberName(); name != "" && e.Live(proc.Alive) {
			out[name] = e.SessionID
		}
	}
	return out
}

// CallerName is the chat member name of the calling Claude session, or "" outside one.
func CallerName() string {
	id := os.Getenv(paths.SessionIDEnv)
	for _, e := range ReadSessions(paths.ConfigDir()) {
		if id != "" && e.SessionID == id {
			return e.memberName()
		}
	}
	return ""
}

// AncestorPIDs is this process's pid then its parents', nearest first, capped and cycle-safe.
func AncestorPIDs() []int {
	var out []int
	for p := os.Getpid(); p > 1 && len(out) < 128 && !slices.Contains(out, p); p = proc.Parent(p) {
		out = append(out, p)
	}
	return out
}

// CallerNameWithin is the registered live session's name below dispatchPID, so an inherited parent session is skipped.
func CallerNameWithin(dispatchPID int) string {
	chain := AncestorPIDs()
	if i := slices.Index(chain, dispatchPID); i >= 0 {
		chain = chain[:i]
	}
	id := os.Getenv(paths.SessionIDEnv)
	for _, e := range ReadSessions(paths.ConfigDir()) {
		if id != "" && e.SessionID == id && slices.Contains(chain, e.PID) && e.Live(proc.Alive) {
			return e.memberName()
		}
	}
	return ""
}

// InboxItem is one unread post with its room, as the json inbox prints it.
type InboxItem struct {
	Chat string `json:"chat"`
	Message
	Status string `json:"status,omitempty"` // read or unread, on a post the reader sent to someone else's inbox
}

// CollectInbox reads rooms as reader, keeping the posts of every room that read and joining the errors.
func CollectInbox(rooms []string, reader string) ([]InboxItem, error) {
	items := []InboxItem{}
	errs := []error{}
	for _, room := range rooms {
		room = broadcastChat(room)
		if strings.HasPrefix(room, "@") && room != "@"+reader { // someone else's inbox: the reader's own posts and their state
			sent, serr := sentItems(room, reader)
			items, errs = append(items, sent...), append(errs, serr)
			continue
		}
		msgs, rerr := ReadMsgs(room, reader)
		errs = append(errs, rerr)
		for _, m := range msgs {
			items = append(items, InboxItem{Chat: room, Message: m})
		}
	}
	return items, errors.Join(errs...)
}

// sentStateMax is how many of the sender's latest posts a read-state query lists.
const sentStateMax = 5

// sentItems is sender's latest posts to inbox with whether its owner has read them; it moves no cursor.
func sentItems(inbox, sender string) ([]InboxItem, error) {
	if err := errors.Join(checkChat(inbox), checkName("sender", sender)); err != nil {
		return nil, err
	}
	log, err := readChatLog(chatLog(inbox))
	if err != nil {
		return nil, err
	}
	seen := readInt(chatCursor(inbox, inbox[1:])) // an owner who never read has no cursor: everything is unread
	var out []InboxItem
	for _, m := range log {
		if m.From != sender {
			continue
		}
		status := "unread"
		if m.Seq <= seen {
			status = "read"
		}
		out = append(out, InboxItem{Chat: inbox, Message: m, Status: status})
	}
	return out[max(0, len(out)-sentStateMax):], nil
}

// InboxText is the text-format inbox: one line per post, then one per attached file.
func InboxText(items []InboxItem) string {
	var b strings.Builder
	for _, it := range items {
		// Continuation lines are indented: a post's own newline must not read as the next post's header.
		from := it.From
		if it.Status != "" {
			from += " (" + it.Status + ")"
		}
		fmt.Fprintf(&b, "%s %d from %s: %s\n", it.Chat, it.Seq, from, strings.ReplaceAll(strings.TrimRight(it.Text, "\n"), "\n", "\n  "))
		for _, f := range it.Files {
			fmt.Fprintf(&b, "  file: %s (from %s)\n", f.Copy, f.Path)
		}
	}
	return b.String()
}

var dispatchIDRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^\d{8}T\d{6}\.\d{3}-([a-z0-9][a-z0-9._-]{0,63})$`)
})

// resolveMember maps a dispatch job id to its agent or session name; any other name is returned as is.
func resolveMember(name string) string {
	m := dispatchIDRe().FindStringSubmatch(name)
	if m == nil {
		return name
	}
	if rec, err := agent.LoadRecord(name); err == nil {
		if target := cmp.Or(CallerNameWithin(rec.PID), rec.Agent); chatNameRe().MatchString(target) {
			return target
		}
	}
	return m[1]
}

func broadcastChat(chat string) string {
	if chat == "@all" {
		return "#all"
	}
	if strings.HasPrefix(chat, "@") {
		return "@" + resolveMember(chat[1:])
	}
	return chat
}

var mentionRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`@(\d{8}T\d{6}\.\d{3}-[a-z0-9][a-z0-9._-]{0,63}|[a-z0-9][a-z0-9._-]{0,63})`)
})

func enrollPost(chat, from, text string) error {
	if chat[0] == '@' {
		return joinChat(chat, chat[1:])
	}
	members := []string{from}
	for _, match := range mentionRe().FindAllStringSubmatch(text, -1) {
		target := resolveMember(match[1])
		if target != from {
			members = append(members, target)
		}
	}
	if chat == "#all" {
		for name := range liveSessionIDs() {
			members = append(members, name)
		}
	}
	var errs []error
	for _, name := range members {
		errs = append(errs, joinChat(chat, name))
	}
	return errors.Join(errs...)
}

// JoinChat enrolls a member in a room without posting or changing an existing cursor.
func JoinChat(chat, member string) error {
	chat, member = broadcastChat(chat), resolveMember(member)
	if err := errors.Join(checkChat(chat), checkName("member", member)); err != nil {
		return err
	}
	if chat[0] != '#' {
		return fmt.Errorf("%w: join needs a #room", ErrMsgInput)
	}
	return joinChat(chat, member)
}

// HistoryMessage adds per-reader state to a stored post; Unread describes the cursor before this read.
type HistoryMessage struct {
	Message
	ReadBy []string `json:"read_by"`
	Unread bool     `json:"unread"`
}

// ChatHistory is a chronological thread window, including the reader's own posts.
type ChatHistory struct {
	Chat     string           `json:"chat"`
	Self     string           `json:"self"`
	Members  []string         `json:"members"`
	Messages []HistoryMessage `json:"messages"`
}

func chatMembers(chat string) []string {
	hits, _ := filepath.Glob(chatCursor(chat, "*"))
	members := make([]string, 0, len(hits))
	for _, h := range hits {
		members = append(members, strings.TrimSuffix(filepath.Base(h), ".seq"))
	}
	return members
}

// ChatMembers returns the enrolled member names of chat; it creates nothing and moves no cursor.
func ChatMembers(chat string) []string { return chatMembers(broadcastChat(chat)) }

// Mentions returns distinct @names referenced in text, in order of first appearance.
func Mentions(text string) []string {
	var out []string
	for _, m := range mentionRe().FindAllStringSubmatch(text, -1) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

// TailMsgs returns the last n posts in chat without enrolling anyone or advancing any cursor.
func TailMsgs(chat string, n int) ([]Message, error) {
	chat = broadcastChat(chat)
	if err := checkChat(chat); err != nil {
		return nil, err
	}
	log, err := readChatLog(chatLog(chat))
	if err != nil {
		return nil, err
	}
	if n <= 0 || n >= len(log) {
		return log, nil
	}
	return log[len(log)-n:], nil
}

// HistoryMsgs reads the last limit posts; peek neither enrolls the reader nor changes any cursor.
func HistoryMsgs(chat, reader string, limit int, peek bool) (ChatHistory, error) {
	chat = broadcastChat(chat)
	out := ChatHistory{Chat: chat, Self: reader, Members: []string{}, Messages: []HistoryMessage{}}
	if err := errors.Join(checkChat(chat), checkName("reader", reader)); err != nil {
		return out, err
	}
	if limit <= 0 {
		limit = 50
	}
	read := func() error {
		log, err := readChatLog(chatLog(chat))
		if err != nil {
			return err
		}
		out.Members = chatMembers(chat)
		out.Messages = historyWindow(chat, reader, log, out.Members, limit)
		if peek {
			return nil
		}
		if err := paths.AtomicWrite(chatCursor(chat, reader), []byte(strconv.FormatInt(lastSeq(log), 10)), 0o600); err != nil {
			return err
		}
		out.Members = chatMembers(chat)
		return nil
	}
	if peek {
		err := read()
		return out, err
	}
	if _, err := os.Stat(chatLog(chat)); errors.Is(err, fs.ErrNotExist) {
		return out, nil // as ReadMsgs: a chat nobody wrote to is not created by reading it
	}
	err := paths.WithFileLock(chatLog(chat), read)
	return out, err
}

func historyWindow(chat, reader string, log []Message, members []string, limit int) []HistoryMessage {
	seen := readInt(chatCursor(chat, reader))
	cursors := make(map[string]int64, len(members))
	for _, name := range members {
		cursors[name] = readInt(chatCursor(chat, name))
	}
	out := make([]HistoryMessage, 0, min(len(log), limit))
	for _, msg := range log[max(0, len(log)-limit):] {
		item := HistoryMessage{Message: msg, ReadBy: []string{}, Unread: msg.From != reader && msg.Seq > seen}
		for _, name := range members {
			if cursors[name] >= msg.Seq {
				item.ReadBy = append(item.ReadBy, name)
			}
		}
		out = append(out, item)
	}
	return out
}

// ChatSummary describes a discoverable room or an inbox relevant to the reader.
type ChatSummary struct {
	Chat     string   `json:"chat"`
	Kind     string   `json:"kind"`
	Unread   int      `json:"unread"`
	Total    int      `json:"total"`
	Members  []string `json:"members"`
	LastSeq  int64    `json:"last_seq"`
	LastTS   int64    `json:"last_ts"`
	LastFrom string   `json:"last_from"`
	LastText string   `json:"last_text"`
}

// ListChats discovers every room, the reader's inbox, and inboxes the reader has posted to; no cursors move.
func ListChats(reader string) ([]ChatSummary, error) {
	if err := checkName("reader", reader); err != nil {
		return nil, err
	}
	names, err := discoverChats(reader)
	if err != nil {
		return nil, err
	}
	out := make([]ChatSummary, 0, len(names))
	for _, chat := range names {
		summary, relevant, err := summarizeChat(chat, reader)
		if err != nil {
			return nil, err
		}
		if relevant {
			out = append(out, summary)
		}
	}
	slices.SortFunc(out, func(a, b ChatSummary) int {
		return cmp.Or(cmp.Compare(b.LastTS, a.LastTS), strings.Compare(a.Chat, b.Chat))
	})
	return out, nil
}

func discoverChats(reader string) ([]string, error) {
	entries, err := os.ReadDir(msgsDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	names := []string{"@" + reader}
	for _, e := range entries {
		if e.IsDir() && checkChat(e.Name()) == nil && e.Name() != "@"+reader {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

func summarizeChat(chat, reader string) (ChatSummary, bool, error) {
	out := ChatSummary{Chat: chat, Kind: "dm", Members: chatMembers(chat)}
	if chat[0] == '#' {
		out.Kind = "room"
	}
	log, err := readChatLog(chatLog(chat))
	if err != nil {
		return out, false, err
	}
	relevant := out.Kind == "room" || chat == "@"+reader
	seen := readInt(chatCursor(chat, reader))
	for _, m := range log {
		relevant = relevant || m.From == reader
		if m.Seq > seen && m.From != reader {
			out.Unread++
		}
	}
	out.Total = len(log)
	if len(log) > 0 {
		last := log[len(log)-1]
		out.LastSeq, out.LastTS, out.LastFrom, out.LastText = last.Seq, last.TS, last.From, last.Text
	}
	return out, relevant, nil
}

// PeerInfo describes a Claude session or an external vendor endpoint.
type PeerInfo struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Online     bool   `json:"online"`
	Status     string `json:"status"`
	Room       string `json:"room,omitempty"`
	Model      string `json:"model"`
	Cwd        string `json:"cwd"`
	PID        int    `json:"pid"`
	DispatchID string `json:"dispatch_id"`
}

// LiveClaudePeers returns the currently live registered Claude sessions, ordered by name.
func LiveClaudePeers() []PeerInfo {
	out := []PeerInfo{}
	for _, e := range ReadSessions(paths.ConfigDir()) {
		if name := e.memberName(); name != "" && e.Live(proc.Alive) {
			out = append(out, PeerInfo{Name: name, Kind: "claude", Online: true, Status: e.Status, Cwd: e.Cwd, PID: e.PID})
		}
	}
	slices.SortFunc(out, func(a, b PeerInfo) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// MarkPanelActive refreshes the best-effort heartbeat used to keep terminal notices short.
func MarkPanelActive() {
	_ = paths.AtomicWrite(filepath.Join(msgsDir(), ".panel-active"), nil, 0o600)
}

// PanelActive reports whether a panel refreshed its heartbeat within the last 15 seconds.
func PanelActive() bool {
	info, err := os.Stat(filepath.Join(msgsDir(), ".panel-active"))
	return err == nil && time.Since(info.ModTime()) < 15*time.Second
}
