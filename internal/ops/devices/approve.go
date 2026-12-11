package devices

import (
	"fmt"
	"time"
)

// requestApproval records a pending always-level connection and tells the host operator how to admit it.
func (s *Server) requestApproval(request ApprovalRequest, identity Identity) (ApprovalTicket, error) {
	token, err := randomToken("ccs_", 32)
	if err != nil {
		return ApprovalTicket{}, err
	}
	id, err := randomToken("apr-", 4)
	if err != nil {
		return ApprovalTicket{}, err
	}
	scope := View
	if s.sameUser(identity) {
		scope = Drive
	}
	now := time.Now().UTC()
	name := s.scrubber.String(request.Name)
	approval := Approval{
		ID: id, TailscaleNode: identity.Node, TailscaleUser: identity.User, Name: name, Scope: scope,
		TokenHash: HashToken(token), Serve: s.serveID, Created: now, Expires: now.Add(ApprovalTTL),
	}
	if err := s.devices.AddApproval(approval); err != nil {
		return ApprovalTicket{}, err
	}
	if s.config.Notify != nil {
		s.config.Notify(fmt.Sprintf("approval requested by %q (%s scope): claude-code remote devices --approve %s",
			name, scope, id))
	}
	return ApprovalTicket{Schema: Schema, ID: id, Token: token, ExpiresAt: approval.Expires}, nil
}
