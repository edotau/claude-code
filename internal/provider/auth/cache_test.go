package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
)

// A failing credential source is not run again inside its backoff; a 401's ForgetLogin keeps it, a success ends it.
func TestCacheDoBacksOffAFailingSource(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	c := NewCache(nil, 0)
	c.now = func() time.Time { return now }
	login, slot, ctx := route.ProviderDatabricks.Login("acct"), Slot{Bind: "command"}, context.Background()
	runs, broken := 0, true
	mint := func(context.Context) (Token, error) {
		runs++
		if broken {
			return Token{}, errors.New("command exited 1")
		}
		return Token{Value: "opaque-fixture-alpha-12345", ExpiresAt: now.Add(time.Hour)}, nil
	}
	if _, err := c.Do(ctx, login, slot, mint); err == nil || runs != 1 {
		t.Fatalf("first run: err=%v runs=%d", err, runs)
	}
	if err := c.ForgetLogin(ctx, login); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Do(ctx, login, slot, mint); err == nil || !strings.Contains(err.Error(), "cooling down") || runs != 1 {
		t.Fatalf("inside the backoff the source must not run: err=%v runs=%d", err, runs)
	}
	if _, err := c.Do(ctx, login, Slot{Bind: "oauth"}, mint); err == nil || runs != 2 {
		t.Fatalf("another source of the same login backs off apart: err=%v runs=%d", err, runs)
	}
	now, broken = now.Add(7*time.Second), false // 5 s plus at most 20 % jitter has passed
	if tok, err := c.Do(ctx, login, slot, mint); err != nil || tok.Value == "" || runs != 3 {
		t.Fatalf("after the backoff: err=%v runs=%d", err, runs)
	}
	if _, err := c.Do(ctx, login, slot, mint); err != nil || runs != 3 {
		t.Fatalf("a good token is reused: err=%v runs=%d", err, runs)
	}
}
