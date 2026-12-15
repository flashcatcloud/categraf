//go:build !no_logs

package message

import (
	"encoding/json"
	"strings"
	"testing"

	logsconfig "flashcat.cloud/categraf/config/logs"
)

func TestOriginTagsIncludeGlobalTags(t *testing.T) {
	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{
		Tags: []string{"env:item", "service:demo"},
	})
	source.SetGlobalTags([]string{"env:pre", "namespace:global", "profile:pre"})

	origin := NewOrigin(source)
	origin.SetTags([]string{"env:runtime", "filename:app.log"})

	var tags map[string]string
	if err := json.Unmarshal([]byte(origin.TagsToJsonString()), &tags); err != nil {
		t.Fatalf("TagsToJsonString() is not valid JSON: %v", err)
	}
	for key, want := range map[string]string{
		"env":       "item",
		"namespace": "global",
		"profile":   "pre",
		"service":   "demo",
		"filename":  "app.log",
	} {
		if got := tags[key]; got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}

	all := origin.Tags()
	for _, want := range []string{"env:pre", "env:runtime", "env:item", "namespace:global", "profile:pre", "service:demo", "filename:app.log"} {
		if !containsTag(all, want) {
			t.Errorf("Tags() = %v, missing %q", all, want)
		}
	}
}

func TestOriginSourceAndServicePreferConfig(t *testing.T) {
	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{
		Source:  "config-source",
		Service: "config-service",
		Tags:    []string{"source:item-source", "service:item-service"},
	})
	origin := NewOrigin(source)

	if got, want := origin.Source(), "config-source"; got != want {
		t.Fatalf("Source() = %q, want %q", got, want)
	}
	if got, want := origin.Service(), "config-service"; got != want {
		t.Fatalf("Service() = %q, want %q", got, want)
	}
}

func TestOriginSourceAndServiceFallback(t *testing.T) {
	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{
		Tags: []string{"source:item-source", "service:item-service"},
	})
	source.SetGlobalTags([]string{"source:global-source", "service:global-service"})
	origin := NewOrigin(source)
	origin.SetSource("runtime-source")
	origin.SetService("runtime-service")
	if origin.Source() != "item-source" || origin.Service() != "item-service" {
		t.Fatalf("want item tags, got %q / %q", origin.Source(), origin.Service())
	}

	source = logsconfig.NewLogSource("file", &logsconfig.LogsConfig{})
	source.SetGlobalTags([]string{"source=global-source", "service:global-service"})
	origin = NewOrigin(source)
	origin.SetTags([]string{"source:runtime-tag"})
	if origin.Source() != "runtime-tag" || origin.Service() != "global-service" {
		t.Fatalf("want runtime and global tags, got %q / %q", origin.Source(), origin.Service())
	}

	origin = NewOrigin(logsconfig.NewLogSource("journal", &logsconfig.LogsConfig{}))
	origin.SetSource("runtime-source")
	origin.SetService("runtime-service")
	if origin.Source() != "runtime-source" || origin.Service() != "runtime-service" {
		t.Fatalf("want runtime defaults, got %q / %q", origin.Source(), origin.Service())
	}
}

func containsTag(tags []string, want string) bool {
	for _, tag := range tags {
		if tag == want {
			return true
		}
	}
	return false
}

func TestOriginTagsPayloadAndHelpers(t *testing.T) {
	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{Source: "spring", SourceCategory: "cat", Tags: []string{"a:b"}})
	source.SetGlobalTags([]string{"g:v"})
	o := NewOrigin(source)
	o.SetTags([]string{"r:v"})
	payload := string(o.TagsPayload())
	for _, want := range []string{`[fc fcsource="spring"]`, `[fc fcsourcecategory="cat"]`, `[fc fctags="g:v,r:v,a:b"]`} {
		if !strings.Contains(payload, want) {
			t.Fatalf("payload %q missing %q", payload, want)
		}
	}
	if got := o.TagsToString(); !strings.Contains(got, "sourcecategory:cat") {
		t.Fatalf("TagsToString() = %q", got)
	}
	if rt := o.RuntimeTags(); len(rt) != 1 || rt[0] != "r:v" {
		t.Fatalf("RuntimeTags() = %v", rt)
	}
}

func TestRefreshTagsNilSource(t *testing.T) {
	o := &Origin{}
	o.SetTags([]string{"a:b"})
	if len(o.mergedTags) != 1 || o.mergedTags[0] != "a:b" {
		t.Fatalf("mergedTags = %v", o.mergedTags)
	}
}

func TestSplitTagBranches(t *testing.T) {
	cases := []struct {
		in    string
		ok    bool
		key   string
		value string
	}{
		{"", false, "", ""},
		{"novalue", false, "", ""},
		{"k=v", true, "k", "v"},
		{"k:v", true, "k", "v"},
		{"k=v:more", true, "k", "v:more"},
		{"k:v=more", true, "k", "v=more"},
		{" =v", false, "", ""},
	}
	for _, tc := range cases {
		k, v, ok := splitTag(tc.in)
		if ok != tc.ok || k != tc.key || v != tc.value {
			t.Fatalf("splitTag(%q) = (%q,%q,%v), want (%q,%q,%v)", tc.in, k, v, ok, tc.key, tc.value, tc.ok)
		}
	}
}

func TestOriginEmptyTags(t *testing.T) {
	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{})
	o := NewOrigin(source)
	if got := string(o.TagsPayload()); got != "" {
		t.Fatalf("TagsPayload() = %q, want empty", got)
	}
	if got := o.TagsToString(); got != "" {
		t.Fatalf("TagsToString() = %q, want empty", got)
	}
	if got := o.TagsToJsonString(); got != "" {
		t.Fatalf("TagsToJsonString() = %q, want empty", got)
	}
}
