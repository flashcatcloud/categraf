//go:build !no_logs

package tcp

import (
	"bytes"
	"io"
	"net"
	"testing"

	"flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/diagnostic"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/processor"
)

func TestStructuredEventUsesOneTCPFrame(t *testing.T) {
	oldConfig, oldHost := config.Config.Load(), config.HostInfo
	t.Cleanup(func() {
		config.Config.Store(oldConfig)
		config.HostInfo = oldHost
	})
	config.Config.Store(&config.ConfigType{})
	config.HostInfo = &config.HostInfoCache{}
	config.HostInfo.SetHostname("test-agent")

	const line = `{"@timestamp":"2026-01-01T00:00:00Z","message":"one\r\ntwo","stack_trace":"boom\nat demo.App"}`
	keep := false
	for _, tc := range []struct{ format, want string }{
		{"", line},
		{logsconfig.LogFormatLogstash, `one\r\ntwo\nboom\nat demo.App`},
		{logsconfig.LogFormatSpringBoot, `one\r\ntwo\nboom\nat demo.App`},
	} {
		t.Run(tc.format, func(t *testing.T) {
			source := logsconfig.NewLogSource("app", &logsconfig.LogsConfig{LogFormat: tc.format, KeepRawContent: &keep})
			in, out := make(chan *message.Message, 1), make(chan *message.Message, 1)
			in <- message.NewMessageWithSource([]byte(line), "", source, 0)
			processor.New(in, out, nil, processor.RawEncoder, diagnostic.NewBufferedMessageReceiver()).Flush(t.Context())
			if len(out) != 1 {
				t.Fatal("expected one encoded message")
			}

			dest := NewDestination(logsconfig.Endpoint{APIKey: "test"}, false, nil)
			writer, reader := net.Pipe()
			dest.conn = writer
			defer reader.Close()
			sent := make(chan error, 1)
			go func() {
				defer dest.Close()
				sent <- dest.Send((<-out).Content)
			}()
			frame, err := io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			if err := <-sent; err != nil {
				t.Fatal(err)
			}
			if bytes.Count(frame, []byte("\n")) != 1 || !bytes.HasSuffix(frame, []byte(tc.want+"\n")) {
				t.Fatalf("expected a single frame ending with %q, got %q", tc.want, frame)
			}
		})
	}
}
