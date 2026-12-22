package http_response

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/types"
)

// The debug dump of a request and its response keeps credentials out of
// the log.
func TestDebugDumpRedacted(t *testing.T) {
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

	target, err := url.Parse(withLocalhostTarget(t, server.URL))
	if err != nil {
		t.Fatal(err)
	}
	target.User = url.UserPassword("probe", "userinfo-secret")
	target.Path = "/login"
	target.RawQuery = "token=query-secret&page=2"

	ins := &Instance{Targets: []string{target.String()}}
	ins.Method = http.MethodPost
	ins.Body = `{"password":"body-secret"}`
	ins.Headers = []string{
		"Authorization", "Bearer auth-secret",
		"Cookie", "id=cookie-secret",
		"X-Api-Key", "key-secret",
		"X-Access-Key", "access-key-secret",
		"X-Auth-Token", "token-secret",
		"X-Session-Id", "session-secret",
		"X-Trace", "visible-value",
	}
	if err := ins.Init(); err != nil {
		t.Fatal(err)
	}
	ins.Gather(types.NewSampleList())

	out := buf.String()
	for _, secret := range []string{
		"auth-secret", "cookie-secret", "key-secret", "access-key-secret", "token-secret",
		"session-secret", "set-cookie-secret", "userinfo-secret", "query-secret", "body-secret",
	} {
		if strings.Contains(out, secret) {
			t.Fatalf("debug log contains %s: %s", secret, out)
		}
	}
	for _, want := range []string{"<redacted>", "visible-value", "/login?token=xxxxx&page=xxxxx", "Request Body: 26 bytes"} {
		if !strings.Contains(out, want) {
			t.Fatalf("debug log does not contain %q: %s", want, out)
		}
	}
}

func TestRedactedURL(t *testing.T) {
	cases := map[string]string{
		"https://example.com/health":                        "https://example.com/health",
		"https://user:pass@example.com/health":              "https://xxxxx@example.com/health",
		"https://token@example.com/":                        "https://xxxxx@example.com/",
		"http://example.com/api?token=abc&page=2":           "http://example.com/api?token=xxxxx&page=xxxxx",
		"http://example.com/api?abc123":                     "http://example.com/api?xxxxx",
		"http://example.com/cb#access_token=abc":            "http://example.com/cb",
		"http://user:pass@example.com:8080/a?k=v&&x=1#frag": "http://xxxxx@example.com:8080/a?k=xxxxx&&x=xxxxx",
	}
	for in, want := range cases {
		if got := redactedURL(in).String(); got != want {
			t.Errorf("redactedURL(%q) = %q, want %q", in, got, want)
		}
	}
}
