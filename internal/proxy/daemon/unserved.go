package daemon

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/proxy/ladder"
)

// writeUnserved answers a model this session's login does not serve with a 400 that names the logins serving it and
// the relaunch that continues the conversation there. A 503 would read as "overloaded", and the client retries in vain.
func (s *Server) writeUnserved(ctx context.Context, w http.ResponseWriter, shape callShape, in PlanInput, planErr error) bool {
	if !errors.Is(planErr, models.ErrUnserved) {
		return false
	}
	msg := planErr.Error()
	if logins, first := s.servingLogins(ctx, in); len(logins) > 0 {
		// A session token stays confined to its launch profiles, so the move is a relaunch the person runs.
		msg += "; served on " + strings.Join(logins, ", ") + "; to continue this conversation there, exit and run: claude --continue --profile " +
			string(first.Profile) + " --model " + first.DisplayModel()
	}
	ladder.WriteWireError(w, shape.wire, http.StatusBadRequest, "invalid_request_error", msg)
	return true
}

// servingLogins plans the same model with no profile scope and lists the logins of its hops, the first one apart.
func (s *Server) servingLogins(ctx context.Context, in PlanInput) ([]string, route.Resolved) {
	in.Profile, in.TargetProfile, in.Claims.Profiles = "", "", nil
	plan, err := s.cfg.Planner.Plan(ctx, in)
	if err != nil || len(plan.Hops) == 0 {
		return nil, route.Resolved{}
	}
	var logins []string
	for _, h := range plan.Hops {
		if l := string(h.Route.Login); l != "" && !slices.Contains(logins, l) {
			logins = append(logins, l)
		}
	}
	return logins, plan.Hops[0].Route
}
