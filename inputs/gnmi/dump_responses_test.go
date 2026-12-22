package gnmi

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/types"
	g "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// dump_responses alone writes the received messages at the default level.
func TestDumpResponsesAtInfo(t *testing.T) {
	var buf lockedBuffer
	prev := logx.GetLevel()
	logx.SetOutput(&buf)
	logx.SetLevel(slog.LevelInfo)
	t.Cleanup(func() { logx.SetOutput(os.Stderr); logx.SetLevel(prev) })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	s := &healthServer{responses: make(chan *g.SubscribeResponse, 1), end: make(chan error), ready: make(chan struct{})}
	g.RegisterGNMIServer(server, s)
	go server.Serve(ln)
	defer server.Stop()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := &handler{address: ln.Addr().String(), trace: true, tagStore: newTagStore(nil)}
	go h.subscribeGNMI(ctx, types.NewSampleList(), nil, &g.SubscribeRequest{Request: &g.SubscribeRequest_Subscribe{Subscribe: &g.SubscriptionList{}}})
	select {
	case <-s.ready:
	case <-time.After(3 * time.Second):
		t.Fatal("no subscribe")
	}
	s.responses <- &g.SubscribeResponse{Response: &g.SubscribeResponse_Update{Update: &g.Notification{Timestamp: 42}}}

	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(buf.String(), "Got update_42") {
		if time.Now().After(deadline) {
			t.Fatalf("response not dumped: %s", buf.String())
		}
		time.Sleep(time.Millisecond)
	}
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "Got update_42") && !strings.Contains(line, "level=INFO") {
			t.Fatalf("dump not written at INFO: %s", line)
		}
	}
}
