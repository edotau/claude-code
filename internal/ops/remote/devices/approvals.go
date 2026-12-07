package devices

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/ops/remote/devices/proto"
)

// ApprovalTTL bounds one approved connection; the always level never caches a grant past it or past a restart.
const ApprovalTTL = time.Hour

var (
	ErrPending = errors.New("approval is still pending on the host")
	ErrCrowded = errors.New("too many pending approvals; approve or wait for them to expire")
)

// Pending caps bound unapproved rows so POST /approve from any tailnet node cannot grow the registry without limit.
const (
	maxPendingPerNode = 4
	maxPending        = 64
)

// Approval is one always-level connection request; Serve ties it to the serve run that minted it.
type Approval struct {
	ID            string      `json:"id"`
	TailscaleNode string      `json:"tailscale_node"`
	TailscaleUser string      `json:"tailscale_user"`
	Name          string      `json:"name"`
	Scope         proto.Scope `json:"scope"`
	TokenHash     string      `json:"token_hash"`
	Serve         string      `json:"serve"`
	Created       time.Time   `json:"created"`
	Expires       time.Time   `json:"expires"`
	Approved      bool        `json:"approved"`
}

func (a Approval) validate() error {
	hash, err := hex.DecodeString(a.TokenHash)
	switch {
	case !strings.HasPrefix(a.ID, "apr-") || len(a.ID) != 12:
		return errors.New("invalid approval id")
	case err != nil || len(hash) != sha256.Size:
		return errors.New("invalid approval token hash")
	case a.TailscaleNode == "" || a.Serve == "" || !a.Expires.After(a.Created):
		return errors.New("invalid approval identity or timestamps")
	case a.Scope != proto.View && a.Scope != proto.Drive:
		return errors.New("invalid approval scope")
	}
	return proto.ValidateName(a.Name)
}

// AddApproval records a pending request; it admits nothing until Approve flips it.
func (s *Store) AddApproval(a Approval) error {
	if err := a.validate(); err != nil {
		return err
	}
	a.Approved = false
	return s.transact(func(doc *registry) (bool, error) {
		pending, mine := 0, 0
		for _, current := range doc.Approvals {
			if current.ID == a.ID || current.TokenHash == a.TokenHash {
				return false, ErrExists
			}
			if !current.Approved {
				pending++
				if current.TailscaleNode == a.TailscaleNode {
					mine++
				}
			}
		}
		if pending >= maxPending || mine >= maxPendingPerNode {
			return false, ErrCrowded
		}
		doc.Approvals = append(doc.Approvals, a)
		return true, nil
	})
}

// Approve is host-local only: the remote devices --approve verb, never an HTTP route.
func (s *Store) Approve(id string) (Approval, error) {
	var result Approval
	err := s.transact(func(doc *registry) (bool, error) {
		for i := range doc.Approvals {
			if doc.Approvals[i].ID == id {
				changed := !doc.Approvals[i].Approved
				doc.Approvals[i].Approved = true
				result = doc.Approvals[i]
				return changed, nil
			}
		}
		return false, ErrNotFound
	})
	return result, err
}

func (s *Store) Approvals() ([]Approval, error) {
	var result []Approval
	err := s.transact(func(doc *registry) (bool, error) {
		result = append([]Approval{}, doc.Approvals...)
		return false, nil
	})
	return result, err
}

// AuthenticateApproval admits a ccs_ token only for its own node, user and serve run, once approved.
func (s *Store) AuthenticateApproval(token, node, user, serve string) (Approval, error) {
	if !proto.ValidToken(token, "ccs_", 32) || node == "" {
		return Approval{}, ErrUnauthorized
	}
	hash := HashToken(token)
	var result Approval
	err := s.transact(func(doc *registry) (bool, error) {
		for _, a := range doc.Approvals {
			match := subtle.ConstantTimeCompare([]byte(a.TokenHash), []byte(hash)) == 1
			if !match || a.TailscaleNode != node || a.TailscaleUser != user || a.Serve != serve {
				continue
			}
			if !a.Approved {
				return false, ErrPending
			}
			result = a
			return false, nil
		}
		return false, ErrUnauthorized
	})
	return result, err
}

func pruneApprovals(doc *registry, now time.Time) bool {
	kept := doc.Approvals[:0]
	for _, a := range doc.Approvals {
		if now.Before(a.Expires) {
			kept = append(kept, a)
		}
	}
	changed := len(kept) != len(doc.Approvals)
	doc.Approvals = kept
	return changed
}
