package aop

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/gin-gonic/gin"

	"flashcat.cloud/categraf/pkg/logx"
)

// The recovery log names the route but none of the request's credentials.
func TestRecoveryLogOmitsCredentials(t *testing.T) {
	var buf bytes.Buffer
	logx.SetOutput(&buf)
	t.Cleanup(func() { logx.SetOutput(os.Stderr) })
	mode := gin.Mode()
	gin.SetMode(gin.DebugMode)
	t.Cleanup(func() { gin.SetMode(mode) })

	r := gin.New()
	r.Use(Recovery())
	r.GET("/panic/:id", func(*gin.Context) { panic("boom") })
	r.GET("/broken/:id", func(*gin.Context) {
		panic(&net.OpError{Op: "write", Err: os.NewSyscallError("write", syscall.EPIPE)})
	})

	for _, path := range []string{"/panic/path-secret", "/broken/path-secret"} {
		req := httptest.NewRequest(http.MethodGet, path+"?token=query-secret", nil)
		req.Header.Set("Authorization", "Bearer auth-secret")
		req.Header.Set("Cookie", "session=cookie-secret")
		req.Header.Set("X-Api-Key", "key-secret")
		r.ServeHTTP(httptest.NewRecorder(), req)
	}

	out := buf.String()
	for _, secret := range []string{"path-secret", "query-secret", "auth-secret", "cookie-secret", "key-secret"} {
		if strings.Contains(out, secret) {
			t.Fatalf("recovery log contains %s:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, `msg="panic recovered" error=boom method=GET route=/panic/:id`) ||
		!strings.Contains(out, `msg="connection broken while handling request"`) || !strings.Contains(out, "route=/broken/:id") {
		t.Fatalf("recovery log misses the route:\n%s", out)
	}
}
