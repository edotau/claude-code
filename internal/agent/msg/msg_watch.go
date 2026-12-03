package msg

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/worktree"
)

const watchPollEvery = 250 * time.Millisecond

// WatchEvent is one NDJSON line emitted by `agents msg --watch --format json`.
type WatchEvent struct {
	Type    string                `json:"type"`
	TS      int64                 `json:"ts"`
	Roster  ChatRoster            `json:"roster"`
	History *worktree.ChatHistory `json:"history,omitempty"`
}

// WatchMsg streams NDJSON roster/history snapshots to stdout as chats change until interrupted.
func WatchMsg(chat, from, format string, limit int, peek bool) int {
	if format != helptext.JSON && format != helptext.Text {
		return helptext.FailUsage("agents msg: --format must be text or json, not %q", format)
	}
	reader := msgPanelSender(from)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if err := streamMsgWatch(ctx, os.Stdout, chat, reader, format, limit, peek, watchPollEvery); err != nil {
		return msgFail(err)
	}
	return 0
}

func streamMsgWatch(ctx context.Context, w io.Writer, chat, reader, format string, limit int, peek bool, every time.Duration) error {
	var last []byte
	var marked time.Time // PanelActive tolerates 15s, so touch the marker every 5s
	emit := func() error {
		if time.Since(marked) >= 5*time.Second {
			worktree.MarkPanelActive()
			marked = time.Now()
		}
		ev, sig, err := watchSnapshot(chat, reader, limit, peek)
		if err != nil {
			return err
		}
		if bytes.Equal(sig, last) {
			return nil
		}
		last = sig
		return writeWatchEvent(w, ev, format)
	}
	tick := time.NewTicker(max(every, 50*time.Millisecond))
	defer tick.Stop()
	for {
		if err := emit(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

func watchSnapshot(chat, reader string, limit int, peek bool) (WatchEvent, []byte, error) {
	roster, err := Roster(reader)
	if err != nil {
		return WatchEvent{}, nil, err
	}
	ev := WatchEvent{Type: "snapshot", TS: time.Now().Unix(), Roster: roster}
	if chat != "" {
		hist, err := worktree.HistoryMsgs(chat, reader, limit, peek)
		if err != nil {
			return WatchEvent{}, nil, err
		}
		ev.History = &hist
	}
	sig, err := json.Marshal(struct {
		R ChatRoster            `json:"r"`
		H *worktree.ChatHistory `json:"h,omitempty"`
	}{ev.Roster, ev.History})
	return ev, sig, err
}

func writeWatchEvent(w io.Writer, ev WatchEvent, format string) error {
	if format == helptext.JSON {
		b, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		_, err = w.Write(append(b, '\n'))
		return err
	}
	if ev.History != nil {
		items := make([]worktree.InboxItem, 0, len(ev.History.Messages))
		for _, m := range ev.History.Messages {
			items = append(items, worktree.InboxItem{Chat: ev.History.Chat, Message: m.Message})
		}
		_, err := io.WriteString(w, worktree.InboxText(items))
		return err
	}
	for _, c := range ev.Roster.Chats {
		if _, err := fmt.Fprintf(w, "%s (%s) %d unread / %d posts\n", c.Chat, c.Kind, c.Unread, c.Total); err != nil {
			return err
		}
	}
	return nil
}
