package api

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/logx"
)

// A push that drops samples answers 200, so the default level must show it,
// without the request body.
func TestDroppedPushSamplesLogged(t *testing.T) {
	old := config.Config.Load()
	config.Config.Store(&config.ConfigType{})
	var buf bytes.Buffer
	prev := logx.GetLevel()
	logx.SetOutput(&buf)
	logx.SetLevel(slog.LevelInfo)
	t.Cleanup(func() {
		config.Config.Store(old)
		logx.SetOutput(os.Stderr)
		logx.SetLevel(prev)
	})

	for _, tc := range []struct {
		name    string
		handler gin.HandlerFunc
		body    string
	}{
		{"opentsdb", openTSDB, `[{"metric":"","timestamp":1,"value":1,"tags":{"k":"body-value"}},{"metric":"bad name","timestamp":1,"value":1,"tags":{"k":"body-value"}}]`},
		{"falcon", openFalcon, `[{"metric":"","endpoint":"body-value","timestamp":1,"value":1,"step":10},{"metric":"bad name","endpoint":"body-value","timestamp":1,"value":1,"step":10}]`},
	} {
		buf.Reset()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/?ignore_hostname=true&ignore_global_labels=true", strings.NewReader(tc.body))
		tc.handler(c)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "fail:2") {
			t.Fatalf("%s: response %d %s", tc.name, w.Code, w.Body.String())
		}
		out := buf.String()
		if !strings.Contains(out, "level=WARN") || !strings.Contains(out, tc.name+" push: dropped 2 of 2 samples, first error: ") || strings.Contains(out, "<nil>") {
			t.Fatalf("%s: dropped samples not logged: %s", tc.name, out)
		}
		if strings.Contains(out, "body-value") {
			t.Fatalf("%s: log contains the request body: %s", tc.name, out)
		}
	}
}
