package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"flashcat.cloud/categraf/pkg/cfg"
)

func TestParseByteSize(t *testing.T) {
	cases := map[string]int64{
		"5GiB":    5 << 30,
		"100MiB":  100 << 20,
		"1048576": 1 << 20,
		" 64KiB ": 64 << 10,
	}
	for in, want := range cases {
		got, err := ParseByteSize(in)
		if err != nil || got != want {
			t.Errorf("ParseByteSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "0", "-1", "abc", "5XB"} {
		if _, err := ParseByteSize(in); err == nil {
			t.Errorf("ParseByteSize(%q) should fail", in)
		}
	}
}

func loadTOML(t *testing.T, content string) *ConfigType {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &ConfigType{}
	if err := cfg.LoadConfigByDir(dir, c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestPersistDisabledByDefault(t *testing.T) {
	c := loadTOML(t, `
[writer_opt]
batch = 1000
chan_size = 1000000

[[writers]]
url = "http://127.0.0.1:17000/prometheus/v1/write"
`)
	if err := c.WriterOpt.Persist.normalize(); err != nil {
		t.Fatal(err)
	}
	p := c.WriterOpt.Persist
	if p.Enable || p.DataDir != "" || p.MaxDiskUsageBytes != 0 {
		t.Fatalf("persist must stay disabled and untouched: %+v", p)
	}
}

func TestPersistDefaults(t *testing.T) {
	c := loadTOML(t, `
[writer_opt.persist]
enable = true

[[writers]]
url = "http://a/write"

[[writers]]
url = "http://b/write"
persist_max_disk_usage = "100MiB"
`)
	if err := c.WriterOpt.Persist.normalize(); err != nil {
		t.Fatal(err)
	}
	p := c.WriterOpt.Persist
	if p.DataDir != DefaultPersistDataDir || p.MaxDiskUsageBytes != 5<<30 ||
		*p.MaxInmemoryBlocks != DefaultPersistMaxInmemoryBlocks || time.Duration(p.FlushInterval) != time.Second {
		t.Fatalf("unexpected defaults: %+v", p)
	}
	if c.Writers[1].PersistMaxDiskUsage != "100MiB" {
		t.Fatalf("per writer override not loaded: %+v", c.Writers[1])
	}
}

func TestPersistExplicitValues(t *testing.T) {
	c := loadTOML(t, `
[writer_opt.persist]
enable = true
data_dir = "/var/lib/categraf/queue"
max_disk_usage_per_writer = "1GiB"
max_inmemory_blocks = 0
flush_interval = "500ms"
`)
	if err := c.WriterOpt.Persist.normalize(); err != nil {
		t.Fatal(err)
	}
	p := c.WriterOpt.Persist
	if p.DataDir != "/var/lib/categraf/queue" || p.MaxDiskUsageBytes != 1<<30 || *p.MaxInmemoryBlocks != 0 ||
		time.Duration(p.FlushInterval) != 500*time.Millisecond {
		t.Fatalf("unexpected values: %+v", p)
	}

	bad := WriterPersist{Enable: true, MaxDiskUsagePerWriter: "lots"}
	if err := bad.normalize(); err == nil {
		t.Fatal("invalid size must fail")
	}
	neg := -1
	bad = WriterPersist{Enable: true, MaxInmemoryBlocks: &neg}
	if err := bad.normalize(); err == nil {
		t.Fatal("negative max_inmemory_blocks must fail")
	}
}
