//go:build !no_logs

package auditor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRegistryFileIDRoundTrip(t *testing.T) {
	dir := t.TempDir()
	a := New(dir, "registry.json", time.Hour)
	a.registry = make(map[string]*RegistryEntry)
	a.updateRegistry("file:/var/log/app.log", "42", "beginning", "2049:1234", 0)
	a.updateRegistry("file:/var/log/old.log", "7", "beginning", "", 0)
	if entry, ok := a.GetEntry("file:/var/log/app.log"); !ok || entry.FileID != "2049:1234" || entry.Offset != "42" || entry.TailingMode != "beginning" {
		t.Fatalf("GetEntry() = %+v, %v", entry, ok)
	}
	if _, ok := a.GetEntry("file:/var/log/missing.log"); ok {
		t.Fatal("GetEntry() found a missing identifier")
	}
	if err := a.flushRegistry(); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "registry.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(raw), `"FileID"`) != 1 {
		t.Fatalf("an empty FileID must be omitted: %s", raw)
	}

	restored := New(dir, "registry.json", time.Hour)
	restored.registry = restored.recoverRegistry()
	if got := restored.GetOffset("file:/var/log/app.log"); got != "42" {
		t.Fatalf("restored offset = %q, want 42", got)
	}
	if entry, _ := restored.GetEntry("file:/var/log/app.log"); entry.FileID != "2049:1234" {
		t.Fatalf("restored FileID = %q, want 2049:1234", entry.FileID)
	}
	if entry, _ := restored.GetEntry("file:/var/log/old.log"); entry.FileID != "" {
		t.Fatalf("restored FileID = %q, want empty", entry.FileID)
	}
}

// Registries written before FileID existed must still load.
func TestRegistryWithoutFileIDLoads(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"Version":2,"Registry":{"file:/var/log/app.log":{"LastUpdated":"2026-12-01T00:00:00Z","Offset":"42","TailingMode":"beginning"}}}`
	if err := os.WriteFile(filepath.Join(dir, "registry.json"), []byte(legacy), 0644); err != nil {
		t.Fatal(err)
	}
	a := New(dir, "registry.json", time.Hour)
	a.registry = a.recoverRegistry()
	if got := a.GetOffset("file:/var/log/app.log"); got != "42" {
		t.Fatalf("offset = %q, want 42", got)
	}
	if entry, _ := a.GetEntry("file:/var/log/app.log"); entry.FileID != "" {
		t.Fatalf("FileID = %q, want empty", entry.FileID)
	}
}

func TestLateAckAfterReopen(t *testing.T) {
	a := New(t.TempDir(), "registry.json", time.Hour)
	a.registry = make(map[string]*RegistryEntry)
	a.updateRegistry("f", "123", "end", "old", 1)
	a.updateRegistry("f", "20", "end", "new", 2)
	a.updateRegistry("f", "12", "end", "new", 2)
	a.updateRegistry("f", "999", "end", "old", 1)
	if got := a.GetOffset("f"); got != "20" {
		t.Fatal(got)
	}
}
