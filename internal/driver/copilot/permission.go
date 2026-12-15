package copilot

import (
	"fmt"

	sdk "github.com/github/copilot-sdk/go"
	"github.com/github/copilot-sdk/go/rpc"

	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// permissionHandler approves like ApproveAll except deny-rule matches and, read-only, every file write.
func permissionHandler(deny vendorcfg.CopilotDeny, readOnly bool) sdk.PermissionHandlerFunc {
	return func(req sdk.PermissionRequest, inv sdk.PermissionInvocation) (rpc.PermissionDecision, error) {
		if w, ok := req.(*sdk.PermissionRequestWrite); ok && readOnly {
			reason := "denied: read-only dispatch: " + w.FileName
			return &rpc.PermissionDecisionReject{Feedback: &reason}, nil
		}
		if what := deniedBy(deny, req); what != "" {
			reason := fmt.Sprintf("denied by permissions.deny: %s", what)
			return &rpc.PermissionDecisionReject{Feedback: &reason}, nil
		}
		return sdk.PermissionHandler.ApproveAll(req, inv)
	}
}

// deniedBy names the request's target when a deny rule matches it, else "".
func deniedBy(deny vendorcfg.CopilotDeny, req sdk.PermissionRequest) string {
	switch r := req.(type) {
	case *sdk.PermissionRequestShell:
		return ifDenied(deny.DeniesShell(r.FullCommandText), r.FullCommandText)
	case *sdk.PermissionRequestWrite:
		return ifDenied(deny.DeniesWrite(r.FileName) || deny.DeniesWrite(deref(r.ResolvedPath)), r.FileName)
	case *sdk.PermissionRequestRead:
		return ifDenied(deny.DeniesRead(r.Path) || deny.DeniesRead(deref(r.ResolvedPath)), r.Path)
	case *sdk.PermissionRequestURL:
		return ifDenied(deny.DeniesURL(r.URL), r.URL)
	case *sdk.PermissionRequestMCP:
		return ifDenied(deny.DeniesMCP(r.ServerName, r.ToolName), r.ServerName+"/"+r.ToolName)
	}
	return ""
}

func ifDenied(hit bool, what string) string {
	if hit {
		return what
	}
	return ""
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
