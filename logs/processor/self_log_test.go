//go:build !no_logs

package processor

import (
	"bytes"
	"log/slog"
	"os"
	"testing"

	"flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/pkg/logx"
)

// Collected lines are not written to the process log at any level, so
// collecting categraf's own log never feeds back into itself.
func TestProcessMessageDoesNotLogContent(t *testing.T) {
	oldConfig, oldHost := config.Config.Load(), config.HostInfo
	t.Cleanup(func() {
		config.Config.Store(oldConfig)
		config.HostInfo = oldHost
	})
	config.Config.Store(&config.ConfigType{})
	config.HostInfo = &config.HostInfoCache{}
	config.HostInfo.SetHostname("test-agent")

	var buf bytes.Buffer
	prev := logx.GetLevel()
	logx.SetOutput(&buf)
	logx.SetLevel(slog.LevelDebug)
	t.Cleanup(func() { logx.SetOutput(os.Stderr); logx.SetLevel(prev) })

	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{Path: "categraf.log"})
	msg := message.NewMessageWithSource([]byte("collected-line"), message.StatusInfo, source, 0)
	out := make(chan *message.Message, 1)
	p := &Processor{
		outputChan:                out,
		encoder:                   NewJSONEncoder(config.Logs{}),
		diagnosticMessageReceiver: noopDiag{},
	}
	p.processMessage(msg)
	<-out

	if buf.Len() != 0 {
		t.Fatalf("processing a message wrote to the process log: %s", buf.String())
	}
}
