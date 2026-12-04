//go:build !unix

package tui

import "os"

func makeRaw(_ *os.File) (func(), bool) { return func() {}, false }

func terminalWidth(_ any) int { return DefaultWidth }
