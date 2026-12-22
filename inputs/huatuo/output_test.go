package huatuo

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/pkg/logx"
)

// Wait returns soon after huatuo exits even when a process it started keeps
// the output pipe open, and the output reaches the debug log.
func TestLogOutputWaitReturns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	var buf bytes.Buffer
	prev, delay := logx.GetLevel(), outputWaitDelay
	logx.SetOutput(&buf)
	logx.SetLevel(slog.LevelDebug)
	outputWaitDelay = 200 * time.Millisecond
	t.Cleanup(func() { logx.SetOutput(os.Stderr); logx.SetLevel(prev); outputWaitDelay = delay })

	cmd := exec.Command("sh", "-c", "echo started; sleep 3 &")
	logOutput(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_ = cmd.Wait()
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Wait took %v", d)
	}
	if !strings.Contains(buf.String(), "level=DEBUG msg=started plugin=huatuo") {
		t.Fatalf("output not logged: %q", buf.String())
	}
}
