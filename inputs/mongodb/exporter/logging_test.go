package exporter

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"flashcat.cloud/categraf/pkg/logx"
)

// With the process at debug, the instance log_level still decides what the
// exporter writes.
func TestInstanceLogLevelNarrowsProcessLevel(t *testing.T) {
	var buf bytes.Buffer
	prev := logx.GetLevel()
	logx.SetOutput(&buf)
	logx.SetLevel(slog.LevelDebug)
	t.Cleanup(func() { logx.SetOutput(os.Stderr); logx.SetLevel(prev) })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI("mongodb://127.0.0.1:1").SetServerSelectionTimeout(100*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Disconnect(context.Background()) }()

	strict := logx.Logrus(logx.Plugin("mongodb"), logrus.ErrorLevel)
	newTopologyInfo(ctx, client, strict)
	debugResult(strict, bson.M{"ok": 1})
	if buf.Len() != 0 {
		t.Fatalf("instance level error let records through: %s", buf.String())
	}

	wide := logx.Logrus(logx.Plugin("mongodb"), logrus.DebugLevel)
	newTopologyInfo(ctx, client, wide)
	debugResult(wide, bson.M{"ok": 1})
	out := buf.String()
	if !strings.Contains(out, `level=WARN msg="cannot load topology labels:`) || !strings.Contains(out, "level=DEBUG") || !strings.Contains(out, "plugin=mongodb") {
		t.Fatalf("instance level debug dropped records: %s", out)
	}
}
