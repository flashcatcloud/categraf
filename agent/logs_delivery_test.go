//go:build !no_logs

package agent

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/IBM/sarama"

	"flashcat.cloud/categraf/logs/status"
)

func waitLogOffset(t *testing.T, a *Agent, path string, n int, timeout time.Duration) {
	t.Helper()
	audit := a.agents[logsModule].(*LogsAgent).auditor
	deadline := time.Now().Add(timeout)
	for audit.GetOffset("file:"+path) != strconv.Itoa(n) {
		if time.Now().After(deadline) {
			t.Fatalf("missing offset %d: %v", n, audit.GetAllEntries())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestLogsKafkaDeliveryIsolationAndReload(t *testing.T) {
	broker := func(code sarama.KError) *sarama.MockBroker {
		b := sarama.NewMockBroker(t, 0)
		t.Cleanup(b.Close)
		b.SetHandlerByMap(map[string]sarama.MockResponse{
			"ApiVersionsRequest": sarama.NewMockApiVersionsResponse(t),
			"MetadataRequest":    sarama.NewMockMetadataResponse(t).SetBroker(b.Addr(), 0).SetLeader("static", 0, 0).SetLeader("alerts", 0, 0).SetLeader("dead", 0, 0),
			"ProduceRequest":     sarama.NewMockProduceResponse(t).SetError("alerts", 0, code),
		})
		return b
	}
	count := func(b *sarama.MockBroker, topic string) int {
		n := 0
		for _, pair := range b.History() {
			if res, ok := pair.Response.(*sarama.ProduceResponse); ok && res.Blocks[topic] != nil {
				n++
			}
		}
		return n
	}
	main, denied, fixed := broker(0), broker(sarama.ErrTopicAuthorizationFailed), broker(0)
	f := newLogFixture(t)
	f.sink = main.Addr()
	input, plain := filepath.Join(f.dir, "input.log"), filepath.Join(f.dir, "plain.log")
	writeFile(t, plain, "")
	const row = "{\"msg\":\"send\",\"lvl\":\"ERROR\"}\n"
	f.append(row)
	items := routingConfig(input) + fmt.Sprintf(`
[logs.pipelines.secure.delivery]
static=["main"]
alerts=["main","archive"]
dead=["archive"]
[[logs.items]]
type="file"
start_position="beginning"
path=%q
`, plain)
	output := func(addr string) string {
		return fmt.Sprintf("[logs.outputs.archive]\nsend_to=%q\nallowed_topics=['alerts','dead']\n", addr)
	}
	const global = "send_type='kafka'\ntopic='static'"
	f.configure(global, items+output(denied.Addr()))
	a := startAgent(t, f.dir, "mem")
	current := func() *LogsAgent { return a.agents[logsModule].(*LogsAgent) }
	deadline := time.Now().Add(8 * time.Second)
	for !current().retryDelivery() {
		if time.Now().After(deadline) {
			t.Fatal("no archive request", status.Get().Errors)
		}
		time.Sleep(10 * time.Millisecond)
	}
	writeFile(t, plain, "regular\n")
	waitLogOffset(t, a, plain, len("regular\n"), 8*time.Second)
	if current().auditor.GetOffset("file:"+input) != "" || count(main, "alerts") != 1 || count(denied, "static") != 0 {
		t.Fatal("premature delivery or ordinary source crossed into archive")
	}
	reload := func(s string) {
		t.Helper()
		f.configure(global, s)
		if err := a.Reload(); err != nil {
			t.Fatal(err)
		}
	}
	// ACL changes do not necessarily change the file. An explicit reload
	// must retry a paused delivery generation even with unchanged settings.
	old := current()
	reload(items + output(denied.Addr()))
	if old == current() {
		t.Fatal("did not retry paused delivery")
	}
	deadline = time.Now().Add(8 * time.Second)
	for !current().retryDelivery() {
		if time.Now().After(deadline) {
			t.Fatal("missing second refusal")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Neither removing a referenced output nor a new client construction
	// failure may reuse the old route or fall back to main.
	for _, invalid := range []string{items, items + output(fixed.Addr()) + "send_with_tls=true\ntls_ca='missing-ca.pem'\n"} {
		reload(invalid)
		if len(current().active) != 0 || len(current().sources.GetSources()) != 1 || len(status.Get().Errors) == 0 {
			t.Fatal("delivery did not pause independently")
		}
	}
	f.append("SECRET\n")
	reload(items + output(fixed.Addr()))
	waitLogOffset(t, a, input, len(row)+len("SECRET\n"), 8*time.Second)
	if count(fixed, "alerts") != 1 || count(fixed, "dead") != 1 || count(main, "dead") != 0 || count(denied, "alerts") != 2 || count(main, "alerts") != 3 {
		t.Fatal("unexpected replay or DLQ routing")
	}
	healthy := current()
	reload(items + output(fixed.Addr()))
	if healthy != current() {
		t.Fatal("restarted healthy unchanged delivery")
	}
	reload(strings.Replace(items, `type="json"`, `type="bad"`, 1) + output(fixed.Addr()))
	if current().delivery != nil || len(current().active) != 0 {
		t.Fatal("revived old delivery snapshot")
	}
}
