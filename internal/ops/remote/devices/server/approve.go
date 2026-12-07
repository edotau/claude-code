package server

import (
	"fmt"
	"time"

	"github.com/edotau/claude-code/internal/ops/remote/devices"
	"github.com/edotau/claude-code/internal/ops/remote/devices/proto"
)

// requestApproval records a pending always-level connection and tells the host operator how to admit it.
func (s *Server) requestApproval(request proto.ApprovalRequest, identity Identity) (proto.ApprovalTicket, error) {
	token, err := randomToken("ccs_", 32)
	if err != nil {
		return proto.ApprovalTicket{}, err
	}
	id, err := randomToken("apr-", 4)
	if err != nil {
		return proto.ApprovalTicket{}, err
	}
	scope := proto.View
	if s.sameUser(identity) {
		scope = proto.Drive
	}
	now := time.Now().UTC()
	name := s.scrubber.String(request.Name)
	approval := devices.Approval{
		ID: id, TailscaleNode: identity.Node, TailscaleUser: identity.User, Name: name, Scope: scope,
		TokenHash: devices.HashToken(token), Serve: s.serveID, Created: now, Expires: now.Add(devices.ApprovalTTL),
	}
	if err := s.devices.AddApproval(approval); err != nil {
		return proto.ApprovalTicket{}, err
	}
	if s.config.Notify != nil {
		s.config.Notify(fmt.Sprintf("approval requested by %q (%s scope): claude-code remote devices --approve %s",
			name, scope, id))
	}
	return proto.ApprovalTicket{Schema: proto.Schema, ID: id, Token: token, ExpiresAt: approval.Expires}, nil
}
