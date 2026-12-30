//go:build !no_logs && (linux || darwin)

package kafka

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/IBM/sarama"

	"flashcat.cloud/categraf/logs/internal/spool"
)

// Exercise the disk boundary with the live processor's encoded output and
// Kafka's record builder. No live configuration enables disk delivery yet.
func TestSpoolReplayChecksIdentityAndPreservesDLQ(t *testing.T) {
	d, bad, good := routedMessages(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	open := func() *spool.Queue {
		q, err := spool.Open(dir, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = q.Close() })
		return q
	}
	alerts, dead := spool.ID{1}, spool.ID{2}
	main, archive := spool.ID{3}, spool.ID{4}
	q := open()
	for _, b := range []spool.Batch{
		{Policy: alerts, Targets: []spool.ID{main, archive}, Records: [][]byte{good.Content}},
		{Policy: dead, Targets: []spool.ID{archive}, Records: [][]byte{bad.Content}},
	} {
		if err := q.Append(b); err != nil {
			t.Fatal(err)
		}
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 2 {
		t.Fatal("missing disk batches", err)
	}
	for _, file := range files {
		body, err := os.ReadFile(filepath.Join(dir, file.Name()))
		if err != nil || bytes.Contains(body, []byte("SECRET")) || bytes.Contains(body, []byte("CREDENTIAL")) {
			t.Fatal("unexpected raw body or credentials in spool")
		}
	}
	primary, secondary := &recordProducer{}, &recordProducer{err: sarama.ErrTopicAuthorizationFailed}
	registry := map[spool.ID]*recordProducer{main: primary, archive: secondary}
	resolve := func(policy, target spool.ID) spool.Deliver {
		p := registry[target]
		if p == nil || policy != alerts && (policy != dead || target != archive) {
			return nil
		}
		return func(_ context.Context, records [][]byte) error {
			d.client = &SyncProducerWrapper{p}
			return d.unconditionalSend(records[0])
		}
	}
	ctx := t.Context()
	if err := q.ReplayOne(ctx, resolve); err != nil {
		t.Fatal(err)
	}
	assertRecord(t, primary.last, "alerts")
	primary.last = nil
	if err := q.ReplayOne(ctx, resolve); !errors.Is(err, sarama.ErrTopicAuthorizationFailed) {
		t.Fatal(err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	q = open()
	delete(registry, archive)
	registry[spool.ID{5}] = secondary // same registry position, different identity
	secondary.err, secondary.last = nil, nil
	if err := q.ReplayOne(ctx, resolve); !errors.Is(err, spool.ErrRevoked) || secondary.last != nil || primary.last != nil {
		t.Fatal("replayed into a revoked or already acknowledged destination")
	}
	registry[archive] = secondary
	for _, topic := range []string{"alerts", "dead"} {
		if err := q.ReplayOne(ctx, resolve); err != nil {
			t.Fatal(err)
		}
		assertRecord(t, secondary.last, topic)
	}
	if n, used := q.Usage(); n != 0 || used != 0 || primary.last != nil {
		t.Fatal("incomplete or duplicated delivery")
	}
}
