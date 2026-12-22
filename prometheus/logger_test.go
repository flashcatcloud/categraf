//go:build !no_prometheus

package prometheus

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"testing"

	"flashcat.cloud/categraf/pkg/logx"
)

// An unset prometheus.log_level follows the process level; a set one can
// only narrow it.
func TestAgentLoggerLevel(t *testing.T) {
	var buf bytes.Buffer
	prev := logx.GetLevel()
	logx.SetOutput(&buf)
	logx.SetLevel(slog.LevelDebug)
	t.Cleanup(func() { logx.SetOutput(os.Stderr); logx.SetLevel(prev) })

	agentLogger("").Debug("unset")
	agentLogger("debug").Debug("debug floor")
	agentLogger("info").Debug("info floor")
	agentLogger("bogus").Debug("bogus floor")
	logx.SetLevel(slog.LevelWarn)
	agentLogger("debug").Info("process warn")

	out := buf.String()
	for _, want := range []string{"msg=unset", `msg="debug floor"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %s in %q", want, out)
		}
	}
	for _, drop := range []string{"info floor", "bogus floor", "process warn"} {
		if strings.Contains(out, drop) {
			t.Fatalf("%s was written: %q", drop, out)
		}
	}
}
