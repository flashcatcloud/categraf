//go:build !no_logs && (linux || darwin)

package agent

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/IBM/sarama"

	"flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
)

func TestLogsSpoolRunPathTransition(t *testing.T) {
	dir := t.TempDir()
	active := func(path string) *config.ConfigType {
		c := &config.ConfigType{}
		c.Logs.Enable = true
		c.Logs.Items = []*logsconfig.LogsConfig{{Type: logsconfig.FileType, Path: "app.log"}}
		c.Logs.Spool = map[string]any{"enable": true}
		c.Logs.RunPath = path
		return c
	}
	for _, alias := range []string{dir + "/", dir + "/.", dir + "//"} {
		for _, paths := range [][2]string{{dir, alias}, {alias, dir}} {
			if err := validateSpoolTransition(active(paths[0]), active(paths[1])); err != nil {
				t.Errorf("equivalent paths %q and %q rejected: %v", paths[0], paths[1], err)
			}
		}
	}
	if err := validateSpoolTransition(active(dir+"/"), active(filepath.Join(dir, "other"))); err == nil {
		t.Fatal("accepted a different spool directory")
	}
}

func TestLogsSpoolReloadAndRevoke(t *testing.T) {
	broker := func() *sarama.MockBroker {
		b := sarama.NewMockBroker(t, 0)
		t.Cleanup(b.Close)
		return b
	}
	configure := func(b *sarama.MockBroker, code sarama.KError) {
		b.SetHandlerByMap(map[string]sarama.MockResponse{
			"ApiVersionsRequest": sarama.NewMockApiVersionsResponse(t),
			"MetadataRequest":    sarama.NewMockMetadataResponse(t).SetBroker(b.Addr(), 0).SetLeader("alerts", 0, 0).SetLeader("dead", 0, 0),
			"ProduceRequest":     sarama.NewMockProduceResponse(t).SetError("alerts", 0, code),
		})
	}
	produced := func(b *sarama.MockBroker, topic string) int {
		n := 0
		for _, pair := range b.History() {
			if r, ok := pair.Response.(*sarama.ProduceResponse); ok && r.Blocks[topic] != nil {
				n++
			}
		}
		return n
	}
	main, archive := broker(), broker()
	configure(main, 0)
	configure(archive, sarama.ErrTopicAuthorizationFailed)
	f := newLogFixture(t)
	f.sink = main.Addr()
	path := filepath.Join(f.dir, "input.log")
	dir := filepath.Join(f.dir, "run", "log-spool")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const header = "send_type='kafka'\ntopic='static'\n"
	items := routingConfig(path) + fmt.Sprintf(`
[logs.pipelines.secure.delivery]
static=["main"]
alerts=["main","archive"]
dead=["archive"]
[logs.outputs.archive]
send_to=%q
allowed_topics=["alerts","dead"]
`, archive.Addr())
	const disk = `
[logs.spool]
enable=true
max_bytes=8388608
batch_records=1
sources={app="v1"}
targets={main="primary/service",archive="backup/service"}
`
	f.configure(header, items+disk)
	const line = "{\"msg\":\"send\",\"lvl\":\"ERROR\"}\n"
	f.append(line)
	a := startAgent(t, f.dir, "mem")
	current := func() *LogsAgent { return a.agents[logsModule].(*LogsAgent) }
	wait := func(cond func() bool) {
		t.Helper()
		limit := time.Now().Add(10 * time.Second)
		for !cond() {
			if time.Now().After(limit) {
				t.Fatal("delivery did not converge")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitLogOffset(t, a, path, len(line), 8*time.Second)
	wait(func() bool { return current().retryDelivery() })
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 || !strings.Contains(files[0].Name(), "-02-") || produced(main, "alerts") != 1 || produced(archive, "alerts") != 1 {
		t.Fatal("missing durable per-target checkpoint", files, err)
	}
	reload := func(body string) {
		t.Helper()
		f.configure(header, body)
		if err := a.Reload(); err != nil {
			t.Fatal(err)
		}
	}
	configure(archive, 0)
	for _, body := range []string{
		items + strings.Replace(disk, "backup/service", "backup/revoked", 1),
		items + strings.Replace(disk, "v1", "v2", 1),
		items, // cannot silently switch back to direct delivery
	} {
		reload(body)
		if !current().spoolBlocked || current().delivery != nil || len(current().active) > 0 || produced(archive, "alerts") != 1 {
			t.Fatal("replayed or read past a revoked backlog")
		}
	}
	reload(items + disk)
	wait(func() bool { files, err := os.ReadDir(dir); return err == nil && len(files) == 0 })
	if produced(archive, "alerts") != 2 || produced(main, "alerts") != 1 {
		t.Fatal("successful copy replayed or missing archive retry")
	}
	f.append("SECRET\n")
	waitLogOffset(t, a, path, len(line)+len("SECRET\n"), 8*time.Second)
	wait(func() bool { return produced(archive, "dead") == 1 })
	if produced(main, "dead") != 0 {
		t.Fatal("wrong DLQ target")
	}
	wait(func() bool { files, err := os.ReadDir(dir); return err == nil && len(files) == 0 })
	reload(items)
	if current().spoolBlocked || current().delivery == nil {
		t.Fatal("empty queue prevented opt-out")
	}
}

func TestLogsSpoolOfflinePrimary(t *testing.T) {
	f := newLogFixture(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.sink = listener.Addr().String()
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.dir, "input.log")
	dir := filepath.Join(f.dir, "run", "log-spool")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	items := routingConfig(path) + `
[logs.pipelines.secure.delivery]
static=["main"]
alerts=["main"]
dead=["main"]
[logs.spool]
enable=true
max_bytes=8388608
sources={app="v1"}
targets={main="primary/service"}
`
	f.configure("send_type='kafka'\ntopic='static'", items)
	const row = "{\"msg\":\"send\",\"lvl\":\"ERROR\"}\n"
	f.append(row)
	a := startAgent(t, f.dir, "mem")
	current := a.agents[logsModule].(*LogsAgent)
	if !current.spoolOnly || current.pipelineProvider.Ready() || current.delivery == nil {
		t.Fatal("started an eager ordinary sender")
	}
	waitLogOffset(t, a, path, len(row), 5*time.Second)
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 || !strings.Contains(files[0].Name(), "-01-") {
		t.Fatal("offline backlog missing", files, err)
	}
	// A path switch cannot evade the local backlog check on reload.
	conf := filepath.Join(f.dir, "config.toml")
	data, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, conf, strings.Replace(string(data), filepath.Join(f.dir, "run"), filepath.Join(f.dir, "other"), 1))
	if err := a.Reload(); err == nil {
		t.Fatal("changed spool directory on reload")
	}
}
