// Package train lands queued lanes with a speculative ladder, bisecting failing batches to eject only culprits.
package train

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/edotau/claude-code/internal/flow/lane/refs"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// LeaderRef holds the JSON Holder of the single merge-train leader of a repository.
const LeaderRef = "refs/lanes-train/leader"

// foreignTTL is how long a lease from another host counts as live, since its PID cannot be checked here.
const foreignTTL = time.Hour

// ErrLeaderBusy means a live leader holds the train; the caller's queued work is landed by that leader.
var ErrLeaderBusy = errors.New("merge train leader is busy")

// ErrLeaderLost means another process replaced this lease, so the caller must stop before moving the target.
var ErrLeaderLost = errors.New("merge train leadership lost")

// Holder is the lease payload; PID is always paired with its start token so PID reuse never looks alive.
type Holder struct {
	Schema int       `json:"schema"`
	PID    int       `json:"pid"`
	Start  string    `json:"start"`
	Host   string    `json:"host"`
	Target string    `json:"target"`
	Token  string    `json:"token"`
	At     time.Time `json:"at"`
}

// Leader is one acquired lease; oid is the ref value it last wrote, the expected value of every later CAS.
type Leader struct {
	repo   string
	holder Holder
	oid    string
}

// Acquire takes the lease once by CAS, replacing only dead or expired holders; it never waits for a live one.
func Acquire(ctx context.Context, repo, target string) (*Leader, *Holder, error) {
	self, err := identity(target)
	if err != nil {
		return nil, nil, err
	}
	var current Holder
	old, exists, err := refs.ReadJSON(ctx, repo, LeaderRef, &current)
	if err != nil {
		return nil, nil, err
	}
	if exists && live(current, self.Host) {
		return nil, &current, ErrLeaderBusy
	}
	oid, err := refs.WriteJSON(ctx, repo, LeaderRef, self, old)
	if errors.Is(err, refs.ErrConflict) {
		return nil, nil, errors.Join(ErrLeaderBusy, err)
	}
	if err != nil {
		return nil, nil, err
	}
	return &Leader{repo: repo, holder: self, oid: oid}, nil, nil
}

// Renew refreshes the lease timestamp by CAS so foreign-host observers do not expire a working leader.
func (l *Leader) Renew(ctx context.Context) error {
	next := l.holder
	next.At = time.Now().UTC()
	oid, err := refs.WriteJSON(ctx, l.repo, LeaderRef, next, l.oid)
	if errors.Is(err, refs.ErrConflict) {
		return errors.Join(ErrLeaderLost, err)
	}
	if err != nil {
		return err
	}
	l.holder, l.oid = next, oid
	return nil
}

// Release deletes the lease only while it still holds this leader's last write; a successor is never cleared.
func (l *Leader) Release(ctx context.Context) error {
	err := refs.CASDelete(ctx, l.repo, LeaderRef, l.oid)
	if errors.Is(err, refs.ErrConflict) {
		return nil
	}
	return err
}

// Holder returns the lease payload this leader last wrote.
func (l *Leader) Holder() Holder { return l.holder }

// live treats same-host holders by PID and start token (R38) and foreign hosts by lease age.
func live(holder Holder, host string) bool {
	if holder.Host != "" && holder.Host != host {
		return time.Since(holder.At) < foreignTTL
	}
	return proc.Alive(holder.PID, holder.Start)
}

func identity(target string) (Holder, error) {
	pid := os.Getpid()
	start, err := proc.StartTime(pid)
	if err != nil {
		return Holder{}, fmt.Errorf("leader identity: %w", err)
	}
	host, err := os.Hostname()
	if err != nil {
		return Holder{}, err
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return Holder{}, err
	}
	return Holder{Schema: 1, PID: pid, Start: start, Host: host, Target: target,
		Token: hex.EncodeToString(token[:]), At: time.Now().UTC()}, nil
}
