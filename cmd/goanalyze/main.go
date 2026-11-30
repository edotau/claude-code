// Command goanalyze builds bin/.goanalyze, the harness's Go analyzer runner; it is this repo's lint and formatter.
package main

import (
	"os"

	"github.com/edotau/claude-code/internal/dev/goanalyze"
)

func main() {
	os.Exit(goanalyze.Main(os.Args[1:], os.Stdout, os.Stderr))
}
