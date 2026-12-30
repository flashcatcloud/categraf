//go:build !no_logs

package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/IBM/sarama"
)

// Opt-in only. Both disposable brokers need an exclusive single-partition
// topic called cg1562. This test writes synthetic records and checks end offsets.
func TestLogsKafkaDeliveryLive(t *testing.T) {
	mainAddr, archiveAddr := os.Getenv("CATEGRAF_TEST_KAFKA_MAIN"), os.Getenv("CATEGRAF_TEST_KAFKA_ARCHIVE")
	if mainAddr == "" || archiveAddr == "" {
		t.Skip("set CATEGRAF_TEST_KAFKA_MAIN and CATEGRAF_TEST_KAFKA_ARCHIVE to disposable Kafka brokers")
	}
	offset := func(addr string) func() int64 {
		c, err := sarama.NewClient([]string{addr}, sarama.NewConfig())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return func() int64 {
			n, err := c.GetOffset("cg1562", 0, sarama.OffsetNewest)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	mainEnd, archiveEnd := offset(mainAddr), offset(archiveAddr)
	for _, mode := range []string{"legacy", "single", "dual"} {
		t.Run(mode, func(t *testing.T) {
			f := newLogFixture(t)
			f.sink = mainAddr
			path := filepath.Join(f.dir, "input.log")
			conf := fmt.Sprintf(`send_type="kafka"
topic="cg1562"
batch_max_concurrence=4
chan_size=256
[[logs.items]]
type="file"
path=%q
start_position="beginning"
pipeline="app"
[logs.pipelines.app]
allowed_topics=["cg1562"]
processors=[{type="json"}]
`, path)
			if mode != "legacy" {
				names := `["main"]`
				if mode == "dual" {
					names = `["main","archive"]`
				}
				conf += fmt.Sprintf("[logs.pipelines.app.delivery]\ncg1562=%s\n", names)
				if mode == "dual" {
					conf += fmt.Sprintf("[logs.outputs.archive]\nsend_to=%q\nallowed_topics=['cg1562']\n", archiveAddr)
				}
			}
			f.configure(conf, "")
			const n = 50000
			line := `{"message":"` + strings.Repeat("x", 113) + "\"}\n"
			payload := strings.Repeat(line, n)
			before, beforeArchive := mainEnd(), archiveEnd()
			f.append(line)
			t.Run("ingest", func(t *testing.T) {
				a := startAgent(t, f.dir, "mem")
				waitLogOffset(t, a, path, len(line), 15*time.Second)
				start := time.Now()
				f.append(payload)
				audit := a.agents[logsModule].(*LogsAgent).auditor
				cursor := strconv.Itoa(len(line))
				for cursor == strconv.Itoa(len(line)) {
					if time.Since(start) > 60*time.Second {
						t.Fatal("no progress after warmup")
					}
					time.Sleep(time.Millisecond)
					cursor = audit.GetOffset("file:" + path)
				}
				first := time.Now()
				waitLogOffset(t, a, path, len(line)+len(payload), 90*time.Second)
				end := time.Now()
				offset, err := strconv.Atoi(cursor)
				if err != nil {
					t.Fatal(err)
				}
				// Exclude the idle tailer's polling delay and any records already
				// committed at our first observation from the active rate.
				remaining := n + 1 - offset/len(line)
				t.Logf("mode=%s rows=%d row_bytes=%d append_to_ack=%v active_rows=%d active_time=%v rows_per_second=%.0f", mode, n, len(line), end.Sub(start), remaining, end.Sub(first), float64(remaining)/end.Sub(first).Seconds())
			})
			f.append(line)
			t.Run("restart", func(t *testing.T) {
				a := startAgent(t, f.dir, "mem")
				waitLogOffset(t, a, path, 2*len(line)+len(payload), 15*time.Second)
			})
			wantArchive := int64(0)
			if mode == "dual" {
				wantArchive = n + 2
			}
			if m, b := mainEnd()-before, archiveEnd()-beforeArchive; m != n+2 || b != wantArchive {
				t.Fatalf("unexpected record counts after restart: main=%d archive=%d", m, b)
			}
		})
	}
}
