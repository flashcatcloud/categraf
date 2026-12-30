//go:build !no_logs

package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/IBM/sarama"

	"flashcat.cloud/categraf/logs/status"
)

func routingConfig(path string) string {
	return fmt.Sprintf(`chan_size=1
batch_max_size=1
batch_max_concurrence=1
[[logs.items]]
type="file"
path=%q
name="app"
start_position="beginning"
pipeline="secure"
topic="static"
[logs.pipelines.secure]
sensitive=true
allowed_topics=["static","alerts","dead"]
processors=[
  {type="use",fragment="parse"},
  {type="route",rules=[{when={field="lvl",eq="ERROR"},topic="alerts"}]},
  {type="standard",message="msg"},
]
[logs.pipelines.secure.dead_letter]
enable=true
topic="dead"
[logs.fragments.parse]
processors=[{type="json"}]
`, path)
}

func TestLogsRevokedStaticTopic(t *testing.T) {
	for _, transport := range []string{"http", "kafka"} {
		t.Run(transport, func(t *testing.T) {
			f := newLogFixture(t)
			path := filepath.Join(f.dir, "input.log")
			var broker *sarama.MockBroker
			if transport == "kafka" {
				broker = sarama.NewMockBroker(t, 0)
				t.Cleanup(broker.Close)
				broker.SetHandlerByMap(map[string]sarama.MockResponse{
					"ApiVersionsRequest": sarama.NewMockApiVersionsResponse(t),
					"MetadataRequest":    sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), 0).SetLeader("static", 0, 0).SetLeader("alerts", 0, 0).SetLeader("dead", 0, 0),
					"ProduceRequest":     sarama.NewMockProduceResponse(t),
				})
				f.sink = broker.Addr()
			}
			out := "send_type='" + transport + "'\ntopic='alerts'"
			good := routingConfig(path)
			const first = "{\"msg\":\"before\"}\n"
			f.append(first)
			f.configure(out, good)
			a := startAgent(t, f.dir, "mem")
			current := func() *LogsAgent { return a.agents[logsModule].(*LogsAgent) }
			waitOffset := func(n int) {
				t.Helper()
				deadline := time.Now().Add(7 * time.Second)
				for current().auditor.GetOffset("file:"+path) != strconv.Itoa(n) {
					if time.Now().After(deadline) {
						t.Fatalf("missing offset %d: %v", n, current().auditor.GetAllEntries())
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			waitOffset(len(first))
			if broker == nil {
				f.expect(`"topic":"static"`, "SECRET")
			}
			reload := func(items string) {
				t.Helper()
				f.configure(out, items)
				if err := a.Reload(); err != nil {
					t.Fatal(err)
				}
			}
			// The only revoked target belongs to the old item. Its route and
			// DLQ remain allowed, but a broken nested fragment prevents binding.
			revised := strings.Replace(good, `topic="static"`, `topic="alerts"`, 1)
			revised = strings.Replace(revised, `["static","alerts","dead"]`, `["alerts","dead"]`, 1)
			reload(strings.Replace(revised, `type="json"`, `type="broken"`, 1))
			if len(current().active) != 0 || len(current().sources.GetSources()) != 0 || len(status.Get().Errors) == 0 {
				t.Fatal("revoked source did not pause")
			}
			const after = "{\"msg\":\"after\"}\nSECRET\n"
			f.append(after)
			reload(revised)
			waitOffset(len(first) + len(after))
			if broker == nil {
				f.expect(`"topic":"alerts"`, "SECRET")
				f.expect(`"topic":"dead"`, "SECRET")
			} else {
				counts := map[string]int{}
				for _, pair := range broker.History() {
					if res, ok := pair.Response.(*sarama.ProduceResponse); ok {
						for topic := range res.Blocks {
							counts[topic]++
						}
					}
				}
				if counts["static"] != 1 || counts["alerts"] != 1 || counts["dead"] != 1 {
					t.Fatal(counts)
				}
			}
		})
	}
}

func TestLogsHTTPDeadLetterRecovery(t *testing.T) {
	f := newLogFixture(t)
	healthy := f.sink
	rejected := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rows []map[string]any
		if err := json.NewDecoder(r.Body).Decode(&rows); err != nil || len(rows) != 1 {
			t.Error("bad request")
			return
		}
		switch rows[0]["topic"] {
		case "alerts":
			if rows[0]["message"] != "ok" {
				t.Error("unexpected normal message")
			}
		case "dead":
			if rows[0]["message"] != "" || rows[0]["dlq_error_kind"] != "parse_error" {
				t.Error("unsafe DLQ")
			}
			w.WriteHeader(http.StatusForbidden)
			select {
			case rejected <- struct{}{}:
			default:
			}
		default:
			t.Error("unexpected topic")
		}
	}))
	t.Cleanup(server.Close)
	f.sink = strings.TrimPrefix(server.URL, "http://")
	path := filepath.Join(f.dir, "input.log")
	items := routingConfig(path)
	const first = "{\"msg\":\"ok\",\"lvl\":\"ERROR\"}\n"
	f.append(first + "SECRET\n{\"msg\":\"later\"}\n")
	a := f.start(items)
	old := a.agents[logsModule].(*LogsAgent)
	select {
	case <-rejected:
	case <-time.After(6 * time.Second):
		t.Fatal("no DLQ refusal")
	}
	f.sink = healthy
	f.configure("send_type='http'", items)
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	if offset := old.auditor.GetOffset("file:" + path); offset != strconv.Itoa(len(first)) {
		t.Fatal("advanced after refusal", offset)
	}
	f.expect(`"topic":"dead"`, "SECRET")
	f.expect("later", "SECRET")
}
