package logx

import (
	"bytes"
	"log"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"testing"

	kitlevel "github.com/go-kit/log/level"
	"github.com/sirupsen/logrus"
)

// capture directs the process log to a buffer at level l for one test.
func capture(t *testing.T, l slog.Level) *bytes.Buffer {
	t.Helper()
	prev := GetLevel()
	var buf bytes.Buffer
	SetOutput(&buf)
	SetLevel(l)
	t.Cleanup(func() {
		SetOutput(os.Stderr)
		SetLevel(prev)
	})
	return &buf
}

var lineRe = regexp.MustCompile(`^time=\S+ level=(DEBUG|INFO|WARN|ERROR) msg=`)

func lines(t *testing.T, buf *bytes.Buffer) []string {
	t.Helper()
	s := strings.TrimSuffix(buf.String(), "\n")
	if s == "" {
		return nil
	}
	ls := strings.Split(s, "\n")
	for _, l := range ls {
		if !lineRe.MatchString(l) {
			t.Fatalf("not a slog text line: %q", l)
		}
	}
	return ls
}

func TestParseLevel(t *testing.T) {
	for in, want := range map[string]slog.Level{
		"": slog.LevelInfo, "debug": slog.LevelDebug, "INFO": slog.LevelInfo,
		" warn ": slog.LevelWarn, "error": slog.LevelError,
	} {
		got, err := ParseLevel(in)
		if err != nil || got != want {
			t.Fatalf("ParseLevel(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"verbose", "warning", "trace", "fatal"} {
		_, err := ParseLevel(in)
		if err == nil || !strings.Contains(err.Error(), "debug, info, warn, error") {
			t.Fatalf("ParseLevel(%q) error = %v", in, err)
		}
	}
}

func TestLevelFilter(t *testing.T) {
	for _, tc := range []struct {
		level slog.Level
		want  []string
	}{
		{slog.LevelDebug, []string{"DEBUG", "INFO", "WARN", "ERROR"}},
		{slog.LevelInfo, []string{"INFO", "WARN", "ERROR"}},
		{slog.LevelWarn, []string{"WARN", "ERROR"}},
		{slog.LevelError, []string{"ERROR"}},
	} {
		buf := capture(t, tc.level)
		Debug("d")
		Infof("i %d", 1)
		Warn("w", "k", "v")
		Errorf("e %s", "x")
		var got []string
		for _, l := range lines(t, buf) {
			got = append(got, lineRe.FindStringSubmatch(l)[1])
		}
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Fatalf("level %v wrote %v, want %v", tc.level, got, tc.want)
		}
		if Enabled(slog.LevelDebug) != (tc.level == slog.LevelDebug) {
			t.Fatalf("Enabled(debug) wrong at %v", tc.level)
		}
	}
}

func TestFormat(t *testing.T) {
	buf := capture(t, slog.LevelInfo)
	Infof("loaded %d files", 3)
	Warn("slow gather", "duration", "2s")
	ls := lines(t, buf)
	if len(ls) != 2 || !strings.Contains(ls[0], `level=INFO msg="loaded 3 files"`) ||
		!strings.Contains(ls[1], `level=WARN msg="slow gather" duration=2s`) {
		t.Fatalf("unexpected lines: %q", ls)
	}
}

func TestPluginAttribute(t *testing.T) {
	buf := capture(t, slog.LevelInfo)
	Plugin("mysql").Info("connected")
	Plugin("mysql").With(PluginKey, "x").Info("no duplicate")
	ls := lines(t, buf)
	if !strings.HasSuffix(ls[0], `msg=connected plugin=mysql`) {
		t.Fatalf("plugin attribute missing: %q", ls[0])
	}
	if strings.Count(ls[1], "plugin=") != 2 {
		// With adds attributes; the handler itself must not add a third.
		t.Fatalf("unexpected plugin attributes: %q", ls[1])
	}
	for fn, want := range map[string]string{
		"flashcat.cloud/categraf/inputs/mysql.(*Instance).Gather":             "mysql",
		"flashcat.cloud/categraf/inputs/mongodb/exporter.(*Exporter).Collect": "mongodb",
		"flashcat.cloud/categraf/inputs/node_exporter/collector.init.func1":   "node_exporter",
		"flashcat.cloud/categraf/inputs.Add":                                  "",
		"flashcat.cloud/categraf/agent.(*Agent).Start":                        "",
	} {
		if got := pluginOfFunc(fn); got != want {
			t.Fatalf("pluginOfFunc(%q) = %q, want %q", fn, got, want)
		}
	}
}

func TestWithMinLevel(t *testing.T) {
	buf := capture(t, slog.LevelDebug)
	l := WithMinLevel(Plugin("kafka"), slog.LevelWarn)
	l.Info("dropped by component level")
	l.Warn("kept")
	ls := lines(t, buf)
	if len(ls) != 1 || !strings.Contains(ls[0], "level=WARN msg=kept plugin=kafka") {
		t.Fatalf("unexpected lines: %q", ls)
	}

	buf = capture(t, slog.LevelError)
	l.Warn("dropped by process level")
	if ls := lines(t, buf); len(ls) != 0 {
		t.Fatalf("process level not applied: %q", ls)
	}
}

func TestStandardLogRouted(t *testing.T) {
	buf := capture(t, slog.LevelInfo)
	log.Printf("from a dependency %d", 1)
	ls := lines(t, buf)
	if len(ls) != 1 || !strings.Contains(ls[0], `level=INFO msg="from a dependency 1"`) {
		t.Fatalf("unexpected lines: %q", ls)
	}
}

// Lines of the standard log package are written at every process level.
func TestStandardLogNotFiltered(t *testing.T) {
	buf := capture(t, slog.LevelInfo)
	for l, want := range map[slog.Level]string{
		slog.LevelDebug: "level=INFO", slog.LevelInfo: "level=INFO",
		slog.LevelWarn: "level=WARN", slog.LevelError: "level=ERROR",
	} {
		buf.Reset()
		SetLevel(l)
		log.Print("from a dependency")
		ls := lines(t, buf)
		if len(ls) != 1 || !strings.Contains(ls[0], want+` msg="from a dependency"`) {
			t.Fatalf("at %v: unexpected lines: %q", l, ls)
		}
	}
}

func TestLogrusBridge(t *testing.T) {
	buf := capture(t, slog.LevelInfo)
	l := Logrus(Plugin("mongodb"), logrus.DebugLevel)
	l.Debug("dropped by process level")
	l.WithField("db", "admin").Info("connected")
	l.WithError(os.ErrNotExist).Error("failed")
	ls := lines(t, buf)
	if len(ls) != 2 ||
		!strings.Contains(ls[0], "level=INFO msg=connected plugin=mongodb db=admin") ||
		!strings.Contains(ls[1], `level=ERROR msg=failed plugin=mongodb error="file does not exist"`) {
		t.Fatalf("unexpected lines: %q", ls)
	}

	// The logrus level stays stricter than a debug process level.
	buf = capture(t, slog.LevelDebug)
	l = Logrus(Plugin("mongodb"), logrus.WarnLevel)
	l.Info("dropped by plugin level")
	l.Warn("kept")
	if ls := lines(t, buf); len(ls) != 1 || !strings.Contains(ls[0], "level=WARN msg=kept") {
		t.Fatalf("unexpected lines: %q", ls)
	}

	// The global logrus logger follows the process level.
	buf = capture(t, slog.LevelWarn)
	logrus.Info("dropped")
	logrus.Warn("global")
	if ls := lines(t, buf); len(ls) != 1 || !strings.Contains(ls[0], "level=WARN msg=global") {
		t.Fatalf("unexpected lines: %q", ls)
	}
}

func TestGoKitBridge(t *testing.T) {
	buf := capture(t, slog.LevelInfo)
	l := kitlevel.NewFilter(GoKit(Plugin("kafka")), kitlevel.AllowDebug())
	_ = kitlevel.Debug(l).Log("msg", "dropped by process level")
	_ = kitlevel.Warn(l).Log("msg", "lag high", "group", "g1")
	_ = kitlevel.Error(l).Log("msg", "fetch failed", "err", os.ErrClosed)
	_ = l.Log("msg", "no level")
	ls := lines(t, buf)
	if len(ls) != 3 ||
		!strings.Contains(ls[0], `level=WARN msg="lag high" plugin=kafka group=g1`) ||
		!strings.Contains(ls[1], `level=ERROR msg="fetch failed" plugin=kafka err="file already closed"`) ||
		!strings.Contains(ls[2], `level=INFO msg="no level" plugin=kafka`) {
		t.Fatalf("unexpected lines: %q", ls)
	}

	buf = capture(t, slog.LevelDebug)
	l = kitlevel.NewFilter(GoKit(Plugin("apache")), kitlevel.AllowError())
	_ = kitlevel.Warn(l).Log("msg", "dropped by plugin level")
	_ = kitlevel.Error(l).Log("msg", "kept")
	if ls := lines(t, buf); len(ls) != 1 || !strings.Contains(ls[0], "level=ERROR msg=kept") {
		t.Fatalf("unexpected lines: %q", ls)
	}
}

func TestPrinterAndWriter(t *testing.T) {
	buf := capture(t, slog.LevelInfo)
	p := NewPrinter(Plugin("snmp"), slog.LevelDebug)
	p.Printf("dropped %d", 1)
	w := NewWriter(Plugin("huatuo"), slog.LevelInfo)
	_, _ = w.Write([]byte("first line\nsecond "))
	_, _ = w.Write([]byte("line\r\n\n"))
	SetLevel(slog.LevelDebug)
	p.Printf("packet %d\n", 2)
	ls := lines(t, buf)
	if len(ls) != 3 ||
		!strings.Contains(ls[0], `level=INFO msg="first line" plugin=huatuo`) ||
		!strings.Contains(ls[1], `level=INFO msg="second line" plugin=huatuo`) ||
		!strings.Contains(ls[2], `level=DEBUG msg="packet 2" plugin=snmp`) {
		t.Fatalf("unexpected lines: %q", ls)
	}
}
