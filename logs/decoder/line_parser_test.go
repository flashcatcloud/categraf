//go:build !no_logs

package decoder

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/pkg/logx"
)

type failingParser struct{ partial bool }

func (failingParser) Parse(msg []byte) ([]byte, string, string, bool, error) {
	return msg, "", "", false, errors.New("bad format")
}

func (p failingParser) SupportsPartialLine() bool { return p.partial }

type countingHandler struct{ lines int }

func (h *countingHandler) Handle(*Message) { h.lines++ }
func (h *countingHandler) Start()          {}
func (h *countingHandler) Stop()           {}

// Lines that fail to parse are still forwarded, and reported at the default
// level once per interval without their content.
func TestParseErrorsReported(t *testing.T) {
	for _, partial := range []bool{false, true} {
		var buf bytes.Buffer
		prev := logx.GetLevel()
		logx.SetOutput(&buf)
		logx.SetLevel(slog.LevelDebug)
		t.Cleanup(func() { logx.SetOutput(os.Stderr); logx.SetLevel(prev) })

		h := &countingHandler{}
		var process func(*DecodedInput)
		var errs *parseErrorLog
		if partial {
			p := NewMultiLineParser(time.Second, failingParser{partial}, h, 1024)
			process, errs = p.process, &p.parseErrors
		} else {
			p := NewSingleLineParser(failingParser{partial}, h)
			process, errs = p.process, &p.parseErrors
		}
		errs.source = "app"
		for range 3 {
			process(&DecodedInput{content: []byte("secret-line"), rawDataLen: 11})
		}
		if n := strings.Count(buf.String(), "\n"); n != 1 {
			t.Fatalf("partial=%v: %d records within an interval: %s", partial, n, buf.String())
		}
		errs.last = errs.last.Add(-parseErrorInterval)
		process(&DecodedInput{content: []byte("secret-line"), rawDataLen: 11})

		out := buf.String()
		for _, want := range []string{"level=WARN", "source=app", "failed=1 ", "failed=3 ", `error="bad format"`} {
			if !strings.Contains(out, want) {
				t.Fatalf("partial=%v: log does not contain %q: %s", partial, want, out)
			}
		}
		if strings.Contains(out, "secret-line") {
			t.Fatalf("partial=%v: log contains the collected line: %s", partial, out)
		}
		if h.lines != 4 {
			t.Fatalf("partial=%v: forwarded %d lines, want 4", partial, h.lines)
		}
	}
}

// Parse errors name the source, or its path when it has no name.
func TestParseErrorSource(t *testing.T) {
	for name, want := range map[string]string{"app": "app", "": "/var/log/app.log"} {
		source := logsconfig.NewLogSource(name, &logsconfig.LogsConfig{Path: "/var/log/app.log"})
		for _, partial := range []bool{false, true} {
			var got string
			switch p := NewDecoderWithEndLineMatcher(source, failingParser{partial}, &NewLineMatcher{}, nil).lineParser.(type) {
			case *SingleLineParser:
				got = p.parseErrors.source
			case *MultiLineParser:
				got = p.parseErrors.source
			}
			if got != want {
				t.Fatalf("name=%q partial=%v: source = %q, want %q", name, partial, got, want)
			}
		}
	}
}
