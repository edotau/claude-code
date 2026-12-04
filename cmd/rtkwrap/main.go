// Command .rtkwrap is the PATH shim that puts rtk in front of agent tool-shell commands when the rule table says so.
package main

import (
	"os"

	"github.com/edotau/claude-code/internal/tools/shellwrap/shim"
)

func main() {
	os.Exit(shim.Main(os.Args))
}
