// Package logx is the process log of categraf.
//
// Every record goes through one log/slog text handler, so all lines share the
// format "time=... level=... msg=... key=value...". The level and the
// destination can change while the process runs; loggers derived with With
// follow the change. The package is the default slog logger, which also routes
// the standard log package, and the global logrus logger.
//
// A record logged from a package under inputs/ gets the attribute
// plugin=<directory name> unless the logger already has one.
package logx

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"
)

// PluginKey is the attribute naming the plugin that logged a record.
const PluginKey = "plugin"

var (
	level = new(slog.LevelVar)
	out   = &output{w: os.Stderr}
	root  = slog.New(&handler{next: slog.NewTextHandler(out, &slog.HandlerOptions{Level: level})})
)

func init() {
	slog.SetDefault(root)
	redirectLogrus()
}

// ParseLevel parses the log.level setting. An empty value means info.
func ParseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug, nil
	case "", "info":
		return slog.LevelInfo, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return slog.LevelInfo, fmt.Errorf("unknown log level %q, valid values are debug, info, warn, error", s)
}

// SetLevel sets the lowest level written.
func SetLevel(l slog.Level) {
	// The standard log package has no levels and its lines include panics
	// recovered by net/http and the last words of log.Fatal in dependencies.
	// Log them at the process level, at least info, so that none is filtered.
	slog.SetLogLoggerLevel(max(l, slog.LevelInfo))
	level.Set(l)
	syncLogrusLevel(l)
}

// GetLevel returns the lowest level written.
func GetLevel() slog.Level { return level.Level() }

// Enabled reports whether a record at l would be written. Use it to skip
// building expensive arguments of a debug record.
func Enabled(l slog.Level) bool { return root.Enabled(context.Background(), l) }

// SetOutput directs the log to w.
func SetOutput(w io.Writer) {
	out.mu.Lock()
	defer out.mu.Unlock()
	out.w = w
}

// Logger returns the process logger.
func Logger() *slog.Logger { return root }

// Plugin returns the process logger with the plugin attribute set to name.
func Plugin(name string) *slog.Logger { return root.With(PluginKey, name) }

// WithMinLevel returns l writing only records at min or above, in addition to
// the process level, for components that keep their own log_level setting.
func WithMinLevel(l *slog.Logger, min slog.Leveler) *slog.Logger {
	return slog.New(&minLevel{next: l.Handler(), min: min})
}

func Debug(msg string, args ...any) { emit(slog.LevelDebug, msg, args) }
func Info(msg string, args ...any)  { emit(slog.LevelInfo, msg, args) }
func Warn(msg string, args ...any)  { emit(slog.LevelWarn, msg, args) }
func Error(msg string, args ...any) { emit(slog.LevelError, msg, args) }

func Debugf(format string, args ...any) { emitf(slog.LevelDebug, format, args) }
func Infof(format string, args ...any)  { emitf(slog.LevelInfo, format, args) }
func Warnf(format string, args ...any)  { emitf(slog.LevelWarn, format, args) }
func Errorf(format string, args ...any) { emitf(slog.LevelError, format, args) }

// Fatal logs at error level and exits with status 1.
func Fatal(msg string, args ...any) {
	emit(slog.LevelError, msg, args)
	os.Exit(1)
}

// Fatalf logs at error level and exits with status 1.
func Fatalf(format string, args ...any) {
	emitf(slog.LevelError, format, args)
	os.Exit(1)
}

func emit(l slog.Level, msg string, args []any) {
	ctx := context.Background()
	if !root.Enabled(ctx, l) {
		return
	}
	r := slog.NewRecord(time.Now(), l, msg, callerPC())
	r.Add(args...)
	_ = root.Handler().Handle(ctx, r)
}

func emitf(l slog.Level, format string, args []any) {
	ctx := context.Background()
	if !root.Enabled(ctx, l) {
		return
	}
	r := slog.NewRecord(time.Now(), l, fmt.Sprintf(format, args...), callerPC())
	_ = root.Handler().Handle(ctx, r)
}

// callerPC returns the caller of the exported function that called emit.
func callerPC() uintptr {
	var pcs [1]uintptr
	// Skip runtime.Callers, callerPC, emit and the exported function.
	runtime.Callers(4, pcs[:])
	return pcs[0]
}

// output lets SetOutput replace the destination under the handlers.
type output struct {
	mu sync.Mutex
	w  io.Writer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.w.Write(p)
}

// handler adds the plugin attribute from the caller's package.
type handler struct {
	next slog.Handler
	// noPlugin is set once the logger carries a plugin attribute or a group.
	noPlugin bool
}

func (h *handler) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	if h.noPlugin || r.PC == 0 {
		return h.next.Handle(ctx, r)
	}
	name := pluginOf(r.PC)
	if name == "" {
		return h.next.Handle(ctx, r)
	}
	// Put plugin before the record's own attributes.
	nr := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	nr.AddAttrs(slog.String(PluginKey, name))
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == PluginKey {
			name = ""
		}
		nr.AddAttrs(a)
		return true
	})
	if name == "" {
		return h.next.Handle(ctx, r)
	}
	return h.next.Handle(ctx, nr)
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	noPlugin := h.noPlugin
	for _, a := range attrs {
		noPlugin = noPlugin || a.Key == PluginKey
	}
	return &handler{next: h.next.WithAttrs(attrs), noPlugin: noPlugin}
}

func (h *handler) WithGroup(name string) slog.Handler {
	return &handler{next: h.next.WithGroup(name), noPlugin: true}
}

const inputsPackage = "flashcat.cloud/categraf/inputs/"

var plugins sync.Map // program counter -> plugin name

func pluginOf(pc uintptr) string {
	if v, ok := plugins.Load(pc); ok {
		return v.(string)
	}
	frame, _ := runtime.CallersFrames([]uintptr{pc}).Next()
	name := pluginOfFunc(frame.Function)
	plugins.Store(pc, name)
	return name
}

// pluginOfFunc returns the directory under inputs/ of a function, such as
// mysql for "flashcat.cloud/categraf/inputs/mysql.(*Instance).Gather".
func pluginOfFunc(fn string) string {
	rest, ok := strings.CutPrefix(fn, inputsPackage)
	if !ok {
		return ""
	}
	if i := strings.IndexAny(rest, "/."); i >= 0 {
		rest = rest[:i]
	}
	return rest
}

type minLevel struct {
	next slog.Handler
	min  slog.Leveler
}

func (h *minLevel) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= h.min.Level() && h.next.Enabled(ctx, l)
}

func (h *minLevel) Handle(ctx context.Context, r slog.Record) error {
	if r.Level < h.min.Level() {
		return nil
	}
	return h.next.Handle(ctx, r)
}

func (h *minLevel) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &minLevel{next: h.next.WithAttrs(attrs), min: h.min}
}

func (h *minLevel) WithGroup(name string) slog.Handler {
	return &minLevel{next: h.next.WithGroup(name), min: h.min}
}
