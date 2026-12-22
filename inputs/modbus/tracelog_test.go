package modbus

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	mb "github.com/grid-x/modbus"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/logx"
)

// A client created at info level writes connection traces once a reload
// switches the process to debug, and stops after it switches back.
func TestConnectionTraceFollowsLevel(t *testing.T) {
	var buf bytes.Buffer
	prev := logx.GetLevel()
	logx.SetOutput(&buf)
	logx.SetLevel(slog.LevelInfo)
	t.Cleanup(func() { logx.SetOutput(os.Stderr); logx.SetLevel(prev) })

	ins := &Instance{Controller: "tcp://127.0.0.1:502", Timeout: config.Duration(time.Second)}
	if err := ins.initClient(); err != nil {
		t.Fatal(err)
	}
	trace := ins.handler.(*mb.TCPClientHandler).Logger
	if trace == nil {
		t.Fatal("no connection trace logger at info level")
	}
	for _, step := range []struct {
		level slog.Level
		msg   string
	}{{slog.LevelInfo, "trace 1"}, {slog.LevelDebug, "trace 2"}, {slog.LevelInfo, "trace 3"}} {
		logx.SetLevel(step.level)
		trace.Printf("%s", step.msg)
	}
	out := buf.String()
	if strings.Contains(out, "trace 1") || strings.Contains(out, "trace 3") ||
		!strings.Contains(out, `level=DEBUG msg="trace 2" plugin=modbus`) {
		t.Fatalf("connection trace did not follow the level: %q", out)
	}
}
