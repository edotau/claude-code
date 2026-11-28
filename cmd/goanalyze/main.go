// Command goanalyze builds bin/.goanalyze, the harness's Go analyzer runner; it mirrors .golangci.yml.
package main

import (
	"os"
	"runtime"

	"github.com/edotau/claude-code/internal/dev/goanalyze"
)

// Several leaves lint at once, so one run takes a share of the cores; GOMAXPROCS still overrides it.
const maxProcs = 4

func main() {
	if os.Getenv("GOMAXPROCS") == "" && runtime.GOMAXPROCS(0) > maxProcs {
		runtime.GOMAXPROCS(maxProcs)
	}
	os.Exit(goanalyze.Main(os.Args[1:], os.Stdout, os.Stderr))
}
