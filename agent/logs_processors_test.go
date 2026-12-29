//go:build !no_logs

package agent

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/logs/status"
)

func TestLogsProcessorsReloadAndFilteredEOF(t *testing.T) {
	f := newLogFixture(t)
	const records = "{\"msg\":\"kept\",\"token\":\"SECRET\"}\n{\"msg\":\"health\",\"token\":\"SECRET\"}\n"
	f.append(records)
	path := filepath.Join(f.dir, "input.log")
	good := fmt.Sprintf(`[[logs.items]]
type="file"
name="app"
start_position="beginning"
path=%q
pipeline="secure"
[logs.pipelines.secure]
sensitive=true
[[logs.pipelines.secure.processors]]
type="json"
[[logs.pipelines.secure.processors]]
type="drop"
when={field="msg",eq="health"}
[[logs.pipelines.secure.processors]]
type="standard"
message="msg"
`, path)
	a := f.start(good)
	f.expect("kept", "SECRET")
	current := func() *LogsAgent { return a.agents[logsModule].(*LogsAgent) }
	deadline := time.Now().Add(3 * time.Second)
	for current().auditor.GetOffset("file:"+path) != strconv.Itoa(len(records)) {
		if time.Now().After(deadline) {
			t.Fatalf("dropped EOF not committed: %+v", current().auditor.GetAllEntries())
		}
		time.Sleep(time.Millisecond * 10)
	}
	reload := func(items string) {
		f.configure("send_type='http'", items)
		if err := a.Reload(); err != nil {
			t.Fatal(err)
		}
	}
	bad := strings.Replace(good, `message="msg"`, `message="@raw"`, 1)
	extra := fmt.Sprintf("[[logs.items]]\ntype='file'\npath=%q\npipeline='missing'\n", filepath.Join(f.dir, "extra.log"))
	reload(extra + bad)
	if len(current().active) != 1 || len(status.Get().Errors) == 0 {
		t.Fatal("expected only last valid app snapshot")
	}
	f.append("{\"msg\":\"reloaded\",\"token\":\"SECRET\"}\n")
	f.expect("reloaded", "SECRET")
	reload(strings.Replace(good, `pipeline="secure"`, `pipeline="missing"`, 1))
	if len(current().sources.GetSources()) != 0 {
		t.Fatal("unresolved reference must pause")
	}
	reload(good)
	f.append("{\"msg\":\"resumed\",\"token\":\"SECRET\"}\n")
	f.expect("resumed", "SECRET")
	if len(status.Get().Errors) != 0 {
		t.Fatal("stale errors after recovery")
	}
}
