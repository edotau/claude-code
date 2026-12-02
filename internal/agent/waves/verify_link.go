package waves

import (
	"fmt"

	"github.com/edotau/claude-code/internal/agent/inspect"
	"github.com/edotau/claude-code/internal/agent/wire"
)

// init lets `agents diff --verify` run VerifyContracts over a hand-back index without inspect importing waves.
func init() {
	inspect.VerifyIndex = func(root string, idx wire.SubtreeIndex) []string {
		var out []string
		for _, f := range VerifyContracts(root, idx, "") {
			out = append(out, fmt.Sprintf("%s %s %s: %s", f.Rule, f.Path, f.Target, f.Msg))
		}
		return out
	}
}
