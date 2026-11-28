// Command goanalyze builds bin/.goanalyze, the harness's Go analyzer runner; it mirrors .golangci.yml.
package main

import (
	"os"

	"github.com/edotau/claude-code/internal/dev/goanalyze"
)

func main() {
	os.Exit(goanalyze.Main(os.Args[1:], os.Stdout, os.Stderr))
}
