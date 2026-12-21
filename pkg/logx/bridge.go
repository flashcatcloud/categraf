package logx

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	kitlog "github.com/go-kit/log"
	kitlevel "github.com/go-kit/log/level"
	"github.com/sirupsen/logrus"
)

// Logrus returns a logrus logger writing to l. level is the logrus level
// filter applied before the process level.
func Logrus(l *slog.Logger, level logrus.Level) *logrus.Logger {
	lg := logrus.New()
	lg.SetOutput(io.Discard)
	lg.SetFormatter(discardFormatter{})
	lg.AddHook(&logrusHook{l: l})
	lg.SetLevel(level)
	return lg
}

// redirectLogrus sends the global logrus logger to the process logger. The
// caller is reported so that records of a plugin get its plugin attribute.
func redirectLogrus() {
	lg := logrus.StandardLogger()
	lg.SetOutput(io.Discard)
	lg.SetFormatter(discardFormatter{})
	lg.ReplaceHooks(logrus.LevelHooks{})
	lg.AddHook(&logrusHook{l: root})
	lg.SetReportCaller(true)
	syncLogrusLevel(level.Level())
}

func syncLogrusLevel(l slog.Level) {
	switch {
	case l <= slog.LevelDebug:
		logrus.SetLevel(logrus.TraceLevel)
	case l <= slog.LevelInfo:
		logrus.SetLevel(logrus.InfoLevel)
	case l <= slog.LevelWarn:
		logrus.SetLevel(logrus.WarnLevel)
	default:
		logrus.SetLevel(logrus.ErrorLevel)
	}
}

type discardFormatter struct{}

func (discardFormatter) Format(*logrus.Entry) ([]byte, error) { return nil, nil }

type logrusHook struct{ l *slog.Logger }

func (h *logrusHook) Levels() []logrus.Level { return logrus.AllLevels }

func (h *logrusHook) Fire(e *logrus.Entry) error {
	var l slog.Level
	switch e.Level {
	case logrus.TraceLevel, logrus.DebugLevel:
		l = slog.LevelDebug
	case logrus.InfoLevel:
		l = slog.LevelInfo
	case logrus.WarnLevel:
		l = slog.LevelWarn
	default:
		l = slog.LevelError
	}
	ctx := context.Background()
	if !h.l.Enabled(ctx, l) {
		return nil
	}
	var pc uintptr
	if e.HasCaller() {
		pc = e.Caller.PC
	}
	r := slog.NewRecord(e.Time, l, e.Message, pc)
	keys := make([]string, 0, len(e.Data))
	for k := range e.Data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r.AddAttrs(slog.Any(k, e.Data[k]))
	}
	return h.l.Handler().Handle(ctx, r)
}

// GoKit returns a go-kit logger writing to l. The value of the go-kit level
// key selects the record level, info when it is missing; "msg" becomes the
// message and the other pairs become attributes.
func GoKit(l *slog.Logger) kitlog.Logger { return kitLogger{l: l} }

type kitLogger struct{ l *slog.Logger }

func (k kitLogger) Log(keyvals ...any) error {
	l, msg := slog.LevelInfo, ""
	attrs := make([]slog.Attr, 0, len(keyvals)/2)
	for i := 0; i < len(keyvals); i += 2 {
		var v any = kitlog.ErrMissingValue
		if i+1 < len(keyvals) {
			v = keyvals[i+1]
		}
		if keyvals[i] == kitlevel.Key() {
			if lv, ok := kitLevel(fmt.Sprint(v)); ok {
				l = lv
				continue
			}
		}
		key := fmt.Sprint(keyvals[i])
		if key == "msg" && msg == "" {
			msg = fmt.Sprint(v)
			continue
		}
		attrs = append(attrs, slog.Any(key, v))
	}
	ctx := context.Background()
	if !k.l.Enabled(ctx, l) {
		return nil
	}
	r := slog.NewRecord(time.Now(), l, msg, 0)
	r.AddAttrs(attrs...)
	return k.l.Handler().Handle(ctx, r)
}

func kitLevel(name string) (slog.Level, bool) {
	switch name {
	case kitlevel.DebugValue().String():
		return slog.LevelDebug, true
	case kitlevel.InfoValue().String():
		return slog.LevelInfo, true
	case kitlevel.WarnValue().String():
		return slog.LevelWarn, true
	case kitlevel.ErrorValue().String():
		return slog.LevelError, true
	}
	return slog.LevelInfo, false
}

// Printer adapts l to libraries that take a Print/Printf logger, such as
// gosnmp. Every message is written at level.
type Printer struct {
	l     *slog.Logger
	level slog.Level
}

func NewPrinter(l *slog.Logger, level slog.Level) Printer { return Printer{l: l, level: level} }

func (p Printer) Print(v ...any) {
	if p.l.Enabled(context.Background(), p.level) {
		p.write(fmt.Sprint(v...))
	}
}

func (p Printer) Printf(format string, v ...any) {
	if p.l.Enabled(context.Background(), p.level) {
		p.write(fmt.Sprintf(format, v...))
	}
}

func (p Printer) write(msg string) {
	r := slog.NewRecord(time.Now(), p.level, strings.TrimSuffix(msg, "\n"), 0)
	_ = p.l.Handler().Handle(context.Background(), r)
}

// NewWriter returns a writer logging each line written to it at level, for
// the output of a child process.
func NewWriter(l *slog.Logger, level slog.Level) io.Writer {
	return &lineWriter{p: NewPrinter(l, level)}
}

type lineWriter struct {
	p   Printer
	mu  sync.Mutex
	buf []byte
}

func (w *lineWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, b...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		if line := strings.TrimRight(string(w.buf[:i]), "\r"); line != "" {
			w.p.Print(line)
		}
		w.buf = w.buf[i+1:]
	}
	// Bound a line without a newline.
	if len(w.buf) > 64<<10 {
		w.p.Print(string(w.buf))
		w.buf = w.buf[:0]
	}
	return len(b), nil
}
