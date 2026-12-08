// Package logx provides a nil-safe structured slog wrapper, level control, and canonical dispatch attributes.
package logx

import (
	"cmp"
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
)

// Level controls the minimum severity emitted by a Logger.
type Level int

const (
	Debug Level = iota
	Info
	Warn
	Error
)

// String returns the lowercase level name.
func (l Level) String() string {
	switch l {
	case Debug:
		return "debug"
	case Info:
		return "info"
	case Warn:
		return "warn"
	case Error:
		return "error"
	default:
		return "info"
	}
}

// Slog maps Level onto slog.Level.
func (l Level) Slog() slog.Level {
	switch l {
	case Debug:
		return slog.LevelDebug
	case Info:
		return slog.LevelInfo
	case Warn:
		return slog.LevelWarn
	case Error:
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// ParseLevel parses debug, info, warn/warning, or error case-insensitively.
func ParseLevel(s string) (Level, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return Debug, true
	case "info":
		return Info, true
	case "warn", "warning":
		return Warn, true
	case "error":
		return Error, true
	default:
		return Info, false
	}
}

var (
	defaultLevelVar slog.LevelVar // zero value is slog.LevelInfo
	defaultPtr      atomic.Pointer[Logger]
)

// SetLevel sets the global default logger level atomically.
func SetLevel(level Level) { defaultLevelVar.Set(level.Slog()) }

// GetLevel returns the current global default logger level.
func GetLevel() Level {
	switch defaultLevelVar.Level() {
	case slog.LevelDebug:
		return Debug
	case slog.LevelWarn:
		return Warn
	case slog.LevelError:
		return Error
	default:
		return Info
	}
}

// Default returns the global default logger, initializing it lazily on stderr at Info level.
func Default() *Logger {
	if cur := defaultPtr.Load(); cur != nil {
		return cur
	}
	l := &Logger{inner: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: &defaultLevelVar}))}
	if defaultPtr.CompareAndSwap(nil, l) {
		return l
	}
	return defaultPtr.Load()
}

// SetDefault replaces the global default logger; nil resets to the lazy stderr logger.
func SetDefault(l *Logger) {
	if l != nil && l.inner == nil {
		l = nil
	}
	defaultPtr.Store(l)
}

// New creates a structured text Logger writing to w (io.Discard when nil) at the given minimum level.
func New(w io.Writer, level Level) *Logger {
	if w == nil {
		w = io.Discard
	}
	return &Logger{inner: slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level.Slog()}))}
}

// Discard returns a Logger that drops all log output.
func Discard() *Logger { return New(io.Discard, Error) }

// Logger wraps slog.Logger with nil-safe helpers and canonical harness dispatch attributes.
type Logger struct {
	inner *slog.Logger
}

func (l *Logger) slog() *slog.Logger {
	if l != nil && l.inner != nil {
		return l.inner
	}
	return Default().inner
}

// With returns a derived Logger carrying the supplied structured key/value attributes.
func (l *Logger) With(args ...any) *Logger {
	if len(args) == 0 {
		return &Logger{inner: l.slog()}
	}
	return &Logger{inner: l.slog().With(args...)}
}

// Component returns a derived Logger tagged with component=name when name is non-empty.
func (l *Logger) Component(name string) *Logger {
	name = strings.TrimSpace(name)
	if name == "" {
		return &Logger{inner: l.slog()}
	}
	return l.With("component", name)
}

// Dispatch names one dispatch in a log record; an empty field is left out.
type Dispatch struct {
	AgentType string // roster agent type; Agent stands in for it when empty
	Agent     string
	Model     string // served model id
	Provider  string
	Profile   string
	Runner    string
	ID        string
	Depth     int
}

// DispatchAttrs returns a derived Logger carrying d's agent_type, route, and dispatch attributes.
func (l *Logger) DispatchAttrs(d Dispatch) *Logger {
	attrs := make([]any, 0, 14)
	for _, kv := range []struct{ k, v string }{
		{"agent_type", cmp.Or(strings.TrimSpace(d.AgentType), strings.TrimSpace(d.Agent))},
		{"model", d.Model},
		{"provider", d.Provider},
		{"profile", d.Profile},
		{"runner", d.Runner},
		{"dispatch", d.ID},
	} {
		if v := strings.TrimSpace(kv.v); v != "" {
			attrs = append(attrs, kv.k, v)
		}
	}
	if d.Depth > 0 {
		attrs = append(attrs, "depth", d.Depth)
	}
	return l.With(attrs...)
}

// Debug logs at Debug level.
func (l *Logger) Debug(msg string, args ...any) { l.slog().Debug(msg, args...) }

// Info logs at Info level.
func (l *Logger) Info(msg string, args ...any) { l.slog().Info(msg, args...) }

// Warn logs at Warn level.
func (l *Logger) Warn(msg string, args ...any) { l.slog().Warn(msg, args...) }

// Error logs at Error level.
func (l *Logger) Error(msg string, args ...any) { l.slog().Error(msg, args...) }

// DebugContext logs at Debug level with ctx.
func (l *Logger) DebugContext(ctx context.Context, msg string, args ...any) {
	l.slog().DebugContext(ctx, msg, args...)
}

// InfoContext logs at Info level with ctx.
func (l *Logger) InfoContext(ctx context.Context, msg string, args ...any) {
	l.slog().InfoContext(ctx, msg, args...)
}

// WarnContext logs at Warn level with ctx.
func (l *Logger) WarnContext(ctx context.Context, msg string, args ...any) {
	l.slog().WarnContext(ctx, msg, args...)
}

// ErrorContext logs at Error level with ctx.
func (l *Logger) ErrorContext(ctx context.Context, msg string, args ...any) {
	l.slog().ErrorContext(ctx, msg, args...)
}

type ctxKey struct{}

// WithContext attaches l to ctx when non-nil.
func WithContext(ctx context.Context, l *Logger) context.Context {
	if ctx == nil || l == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKey{}, l)
}

// FromContext returns the Logger attached to ctx, or Default() when absent.
func FromContext(ctx context.Context) *Logger {
	if ctx != nil {
		if l, ok := ctx.Value(ctxKey{}).(*Logger); ok && l != nil {
			return l
		}
	}
	return Default()
}
