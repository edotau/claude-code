package doctor

import (
	"context"
	"os"
	"runtime"
)

const (
	t3App           = "/Applications/T3 Code (Beta).app"
	hammerspoonApp  = "/Applications/Hammerspoon.app"
	hammerspoonHint = "optional: a script can add copy on select and right-click paste, which T3's terminal has no setting for"
)

// T3Terminal suggests Hammerspoon for T3's terminal; it only looks for the two apps and never warns or fails.
func T3Terminal() Check {
	return NewCheck("t3-terminal", "config", func(context.Context) []Finding {
		if runtime.GOOS != "darwin" || !exists(t3App) {
			return []Finding{finding(StatusSkip, "T3 Code is not installed on this Mac", "", "")}
		}
		if !exists(hammerspoonApp) {
			return []Finding{finding(StatusSkip, "try installing Hammerspoon", hammerspoonHint, "brew install --cask hammerspoon")}
		}
		return []Finding{finding(StatusOK, "Hammerspoon is installed", hammerspoonHint, "")}
	})
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
