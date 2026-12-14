package ids

import "strconv"

// LaneName is [a-z0-9][a-z0-9._-]{0,63}; a plan order's lane comes from PlanID.Lane.
type LaneName string

// IsValid reports the name form.
func (n LaneName) IsValid() bool { return text(n).isName() }

// GroupKey is the lowest OrderKey of an ownership-overlap component.
type GroupKey string

// Order returns the order key the group is named after.
func (k GroupKey) Order() OrderKey { return OrderKey(k) }

// IsValid reports a valid order key.
func (k GroupKey) IsValid() bool { return OrderKey(k).IsValid() }

// ChatName is [a-z0-9][a-z0-9._-]{0,63}: a room or a peer's direct chat.
type ChatName string

// IsValid reports the name form.
func (n ChatName) IsValid() bool { return text(n).isName() }

// Message builds the id of this chat's seq-th message: "<ChatName>#<seq>".
func (n ChatName) Message(seq int) MessageID {
	return MessageID(string(n) + "#" + strconv.Itoa(seq))
}

// MessageID is "<ChatName>#<seq>", seq 1-based.
type MessageID string

// Chat returns the chat part.
func (id MessageID) Chat() ChatName {
	chat, _, _ := text(id).cutLast("#")
	return ChatName(chat)
}

// Seq returns the 1-based sequence number, or 0 when the id has none.
func (id MessageID) Seq() int {
	_, seq, _ := text(id).cutLast("#")
	return seq.count()
}

// IsValid reports a valid chat and a sequence number of at least 1.
func (id MessageID) IsValid() bool {
	return id.Chat().IsValid() && id.Seq() > 0
}

// AskID is "<session slug>#<4hex>": one owner prompt, unique across sessions.
type AskID string

// Session returns the session slug part.
func (id AskID) Session() string {
	session, _, _ := text(id).cutLast("#")
	return string(session)
}

// IsValid reports a non-empty session slug of [a-z0-9-] and four lower-case hex digits.
func (id AskID) IsValid() bool {
	session, hex, ok := text(id).cutLast("#")
	return ok && session != "" && session.isWord(false) && hex.isHex(4)
}

// QueueRef is "refs/land-queue/<target>/<20-digit ns>-<lane>": one queued lane tip, ordered by time.
type QueueRef string

// queuePrefix starts every land-queue ref; queueNanos is the width of the zero-padded timestamp.
const (
	queuePrefix = "refs/land-queue/"
	queueNanos  = 20
)

// Target returns the branch the lane lands on (it may contain slashes), or "" when the ref is not valid.
func (r QueueRef) Target() string {
	if !r.IsValid() {
		return ""
	}
	target, _, _ := text(r[len(queuePrefix):]).cutLast("/")
	return string(target)
}

// Nanos returns the 20-digit enqueue time, or "" when the ref is not valid.
func (r QueueRef) Nanos() string {
	if !r.IsValid() {
		return ""
	}
	_, last, _ := text(r).cutLast("/")
	return string(last[:queueNanos])
}

// Lane returns the queued lane, or "" when the ref is not valid.
func (r QueueRef) Lane() LaneName {
	if !r.IsValid() {
		return ""
	}
	_, last, _ := text(r).cutLast("/")
	return LaneName(last[queueNanos+1:])
}

// IsValid reports the prefix, a non-empty target, 20 digits, a dash and a valid lane name.
func (r QueueRef) IsValid() bool {
	if len(r) <= len(queuePrefix) || r[:len(queuePrefix)] != queuePrefix {
		return false
	}
	target, last, ok := text(r[len(queuePrefix):]).cutLast("/")
	if !ok || target == "" || len(last) < queueNanos+2 || last[queueNanos] != '-' {
		return false
	}
	return last[:queueNanos].isDigits() && last[queueNanos+1:].isName()
}
