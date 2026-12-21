package http_response

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/types"
)

// The debug dump of a request and its response keeps credentials out of
// the log.
func TestDebugHeadersRedacted(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "set-cookie-secret"})
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	var buf bytes.Buffer
	prev := logx.GetLevel()
	logx.SetOutput(&buf)
	logx.SetLevel(slog.LevelDebug)
	t.Cleanup(func() { logx.SetOutput(os.Stderr); logx.SetLevel(prev) })

	ins := &Instance{Targets: []string{withLocalhostTarget(t, server.URL)}}
	ins.Headers = []string{
		"Authorization", "Bearer auth-secret",
		"Cookie", "id=cookie-secret",
		"X-Api-Key", "key-secret",
		"X-Auth-Token", "token-secret",
		"X-Trace", "visible-value",
	}
	if err := ins.Init(); err != nil {
		t.Fatal(err)
	}
	ins.Gather(types.NewSampleList())

	out := buf.String()
	for _, secret := range []string{"auth-secret", "cookie-secret", "key-secret", "token-secret", "set-cookie-secret"} {
		if strings.Contains(out, secret) {
			t.Fatalf("debug log contains %s: %s", secret, out)
		}
	}
	if !strings.Contains(out, "<redacted>") || !strings.Contains(out, "visible-value") {
		t.Fatalf("headers not logged as expected: %s", out)
	}
}
