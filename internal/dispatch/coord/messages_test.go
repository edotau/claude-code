package coord_test

import (
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/coord"
)

func TestMessagesMonotonicAcrossConcurrentSenders(t *testing.T) {
	root := t.TempDir()
	store := coord.NewStore(root)
	for i := 1; i <= 2; i++ {
		msg, err := store.SendMessage(subagents.Message{From: "author", To: "@reader", Text: fmt.Sprint(i)})
		if err != nil || msg.Seq != int64(i) || msg.ID.Seq() != i {
			t.Fatalf("SendMessage = %+v, %v; want sequence %d", msg, err, i)
		}
	}
	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			<-start
			msg, err := store.SendMessage(subagents.Message{From: "worker", To: "@reader", Text: fmt.Sprint(i + 3)})
			if err != nil || msg.Seq < 3 || int64(msg.ID.Seq()) != msg.Seq {
				t.Errorf("concurrent SendMessage = %+v, %v", msg, err)
			}
		})
	}
	close(start)
	wg.Wait()
	// Reopen to prove sequence and cursor state live on disk, not just in this Store instance.
	reopened := coord.NewStore(root)
	messages, err := reopened.History("", 0)
	if err != nil || len(messages) != workers+2 {
		t.Fatalf("History = %d messages, %v", len(messages), err)
	}
	seen := map[string]bool{}
	for i, msg := range messages {
		if msg.Seq != int64(i+1) || msg.ID.Seq() != i+1 || seen[msg.Text] {
			t.Fatalf("lost, duplicate or out-of-order message at %d: %+v", i, msg)
		}
		seen[msg.Text] = true
	}
	unread, err := reopened.ReadUnread("@reader")
	if err != nil || !reflect.DeepEqual(unread, messages) {
		t.Fatalf("ReadUnread = %+v, %v; want full ordered history", unread, err)
	}
	assertCursorAdvanced(t, root, int64(workers+3))
}

func assertCursorAdvanced(t *testing.T, root string, next int64) {
	t.Helper()
	store := coord.NewStore(root)
	if unread, err := store.ReadUnread("@reader"); err != nil || len(unread) != 0 {
		t.Fatalf("saved cursor replayed messages: %+v, %v", unread, err)
	}
	sent, err := store.SendMessage(subagents.Message{From: "author", To: "@reader", Text: "last"})
	if err != nil || sent.Seq != next {
		t.Fatalf("SendMessage after reopen = %+v, %v; want sequence %d", sent, err, next)
	}
	unread, err := store.ReadUnread("@reader")
	if err != nil || len(unread) != 1 || unread[0].ID != sent.ID {
		t.Fatalf("ReadUnread after send = %+v, %v", unread, err)
	}
	tail, err := store.History("@reader", 1)
	if err != nil || !reflect.DeepEqual(tail, unread) {
		t.Fatalf("History limit = %+v, %v; want %+v", tail, err, unread)
	}
}
