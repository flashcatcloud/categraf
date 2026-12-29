//go:build !no_logs

package file

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/processor/pipeline"
)

func TestContainerDecodingBeforeProcessors(t *testing.T) {
	chain, err := pipeline.Compile(pipeline.Spec{"sensitive": true, "processors": []any{pipeline.Spec{"type": "json"}, pipeline.Spec{"type": "standard", "message": "msg"}}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{
		"cri": `2026-01-01T00:00:01Z stdout P {"msg":"sa
2026-01-01T00:00:02Z stdout F fe","token":"SECRET"}
`,
		"docker": `{"log":"{\"msg\":\"safe\",\"token\":\"SECRET\"}\n","stream":"stdout","time":"2026-01-01T00:00:02Z"}
`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "0.log")
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			src := logsconfig.NewLogSource("pod", &logsconfig.LogsConfig{Type: "file", Path: path, Identifier: "abc"})
			src.SetSourceType(logsconfig.KubernetesSourceType)
			src.Pipeline = chain
			if name == "cri" {
				src.SetcontainerdFlg("Y")
			}
			out := make(chan *message.Message, 4)
			tailer := NewTailerWithCloseTimeout(out, NewFile(path, src, false), time.Millisecond, NewDecoderFromSource(src), time.Second)
			if err := tailer.Start(0, 0); err != nil {
				t.Fatal(err)
			}
			defer tailer.Stop()
			select {
			case m := <-out:
				res := m.Origin.LogSource.Pipeline.Run(m.Content, m.GetStatus(), m.Timestamp, nil)
				if string(res.Body) != "safe" || len(res.Fields) != 0 || m.Origin.Generation == 0 {
					t.Fatal("container decode or projection failed", res.Drop)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("no decoded event")
			}
		})
	}
}
