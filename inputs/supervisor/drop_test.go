package supervisor

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/rpc"
	"testing"
	"time"

	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/types"
)

func TestSupervisorDrop(t *testing.T) {
	first := &Instance{Url: "http://localhost/RPC2"}
	second := &Instance{Url: first.Url}
	invalid := &Instance{Url: first.Url, MetricsInclude: []string{"["}}
	s := &Supervisor{Instances: []*Instance{first, invalid, second}}
	defer s.Drop()
	for _, ins := range []*Instance{first, second} {
		if err := ins.Init(); err != nil {
			t.Fatal(err)
		}
	}
	if err := invalid.Init(); err == nil || invalid.rpcClient != nil {
		t.Fatal("invalid filter should fail before creating an RPC client")
	}
	a, b := first.rpcClient, second.rpcClient
	inputs.MayDrop(s)
	inputs.MayDrop(s)
	if a.Close() != rpc.ErrShutdown || b.Close() != rpc.ErrShutdown {
		t.Fatal("plugin drop did not close both clients")
	}
	first.Gather(types.NewSampleList()) // A scheduled gather may start after Stop.
}

func TestDropInterruptsGather(t *testing.T) {
	for _, phase := range []string{"headers", "body"} {
		t.Run(phase, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if phase == "body" {
					_, _ = io.WriteString(w, "<methodResponse>")
					w.(http.Flusher).Flush()
				}
				close(started)
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}))
			defer server.Close()
			defer close(release)
			ins := &Instance{Url: server.URL + "/RPC2"}
			if err := ins.Init(); err != nil {
				t.Fatal(err)
			}
			s := &Supervisor{Instances: []*Instance{ins}}
			gathered := make(chan struct{})
			go func() {
				ins.Gather(types.NewSampleList())
				close(gathered)
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("RPC did not start")
			}
			dropped := make(chan struct{})
			go func() {
				inputs.MayDrop(s)
				close(dropped)
			}()
			for _, done := range []chan struct{}{dropped, gathered} {
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("Drop did not unblock the pending RPC")
				}
			}
		})
	}
}
