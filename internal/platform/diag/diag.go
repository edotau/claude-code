package diag

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
)

var (
	level   slog.LevelVar // defaults to slog.LevelInfo (quiet); SetVerbose flips to slog.LevelDebug
	out     atomic.Pointer[io.Writer]
	stdOutW io.Writer = os.Stderr
)

func init() {
	out.Store(&stdOutW)
	InitFromEnv()
}

// InitFromEnv enables debug diagnostics when CLAUDE_VERBOSE or CLAUDE_DEBUG is truthy.
func InitFromEnv() {
	if envTruthy("CLAUDE_VERBOSE") || envTruthy("CLAUDE_DEBUG") {
		level.Set(slog.LevelDebug)
	}
}

func envTruthy(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on", "debug":
		return true
	}
	return false
}

// Verbose reports whether debug/verbose diagnostics are enabled.
func Verbose() bool { return level.Level() <= slog.LevelDebug }

// SetVerbose switches debug diagnostics on or off and returns a restore callback.
func SetVerbose(on bool) func() {
	prev := level.Level()
	if on {
		level.Set(slog.LevelDebug)
	} else {
		level.Set(slog.LevelInfo)
	}
	return func() { level.Set(prev) }
}

// SetOutput overrides the destination writer (default os.Stderr) and returns a restore callback.
func SetOutput(w io.Writer) func() {
	if w == nil {
		w = os.Stderr
	}
	prev := out.Swap(&w)
	return func() { out.Store(prev) }
}

// Logger returns a stdlib *slog.Logger bound to the shared dynamic level and output writer.
func Logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(*out.Load(), &slog.HandlerOptions{Level: &level}))
}

// Debugf writes a concise diagnostic line when verbose/debug mode is active.
func Debugf(format string, args ...any) {
	if !Verbose() {
		return
	}
	msg := fmt.Sprintf(format, args...)
	if !strings.HasSuffix(msg, "\n") {
		msg += "\n"
	}
	_, _ = io.WriteString(*out.Load(), msg)
}
