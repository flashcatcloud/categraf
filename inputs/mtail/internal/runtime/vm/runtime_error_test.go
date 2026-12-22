package vm

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/inputs/mtail/internal/logline"
	"flashcat.cloud/categraf/inputs/mtail/internal/runtime/code"
	"flashcat.cloud/categraf/pkg/logx"
)

// Runtime errors of an mtail program are visible at the default level.
func TestRuntimeErrorLoggedAtWarn(t *testing.T) {
	var buf bytes.Buffer
	prev := logx.GetLevel()
	logx.SetOutput(&buf)
	logx.SetLevel(slog.LevelInfo)
	t.Cleanup(func() { logx.SetOutput(os.Stderr); logx.SetLevel(prev) })

	v := New("app.mtail", &code.Object{Program: []code.Instr{{Opcode: code.Strptime}}}, false, time.UTC, true, false)
	v.t = &thread{pc: 1}
	v.input = logline.New(context.Background(), "app.log", "bad-time-line")
	v.errorf("strptime failed: %s", "bad-time")

	out := buf.String()
	for _, want := range []string{"level=WARN", "app.mtail: Runtime error: strptime failed: bad-time", "bad-time-line"} {
		if !strings.Contains(out, want) {
			t.Fatalf("log does not contain %q: %s", want, out)
		}
	}
	if strings.Contains(out, "-v1") {
		t.Fatalf("log contains a hint for an unavailable flag: %s", out)
	}
}
