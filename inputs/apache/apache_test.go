package apache

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/go-kit/log/level"

	"flashcat.cloud/categraf/pkg/logx"
)

// An unset log_level follows the process level; a set one narrows it.
func TestLogLevelNarrowsProcessLevel(t *testing.T) {
	var buf bytes.Buffer
	prev := logx.GetLevel()
	logx.SetOutput(&buf)
	logx.SetLevel(slog.LevelDebug)
	t.Cleanup(func() { logx.SetOutput(os.Stderr); logx.SetLevel(prev) })

	for _, tc := range []struct{ logLevel, msg string }{{"", "unset"}, {"info", "info floor"}} {
		ins := &Instance{LogLevel: tc.logLevel}
		ins.ScrapeURI = "http://127.0.0.1:1/server-status?auto"
		if err := ins.Init(); err != nil {
			t.Fatal(err)
		}
		_ = level.Debug(ins.logger).Log("msg", tc.msg)
	}
	out := buf.String()
	if !strings.Contains(out, "level=DEBUG msg=unset plugin=apache") || strings.Contains(out, "info floor") {
		t.Fatalf("unexpected output: %q", out)
	}
}
