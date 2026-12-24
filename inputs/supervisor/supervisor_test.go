package supervisor

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flashcat.cloud/categraf/types"
)

// An exit status goes up to 255. One such process must not hide the others.
func TestGatherLargeExitStatus(t *testing.T) {
	process := func(name string, state, exitStatus int) string {
		return fmt.Sprintf(`<value><struct>
<member><name>name</name><value><string>%s</string></value></member>
<member><name>state</name><value><int>%d</int></value></member>
<member><name>exitstatus</name><value><int>%d</int></value></member>
</struct></value>`, name, state, exitStatus)
	}
	replies := map[string]string{
		"supervisor.getAllProcessInfo": `<value><array><data>` + process("web", 20, 0) + process("job", 100, 255) + `</data></array></value>`,
		"supervisor.getState":          `<value><struct><member><name>statecode</name><value><int>1</int></value></member></struct></value>`,
		"supervisor.getIdentification": `<value><string>supervisor</string></value>`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		for method, reply := range replies {
			if strings.Contains(string(body), method) {
				w.Header().Set("Content-Type", "text/xml")
				fmt.Fprintf(w, `<?xml version="1.0"?><methodResponse><params><param>%s</param></params></methodResponse>`, reply)
			}
		}
	}))
	defer server.Close()

	ins := &Instance{Url: server.URL + "/RPC2"}
	if err := ins.Init(); err != nil {
		t.Fatal(err)
	}
	defer ins.rpcClient.Close()
	slist := types.NewSampleList()
	ins.Gather(slist)

	exitCodes := map[string]string{}
	for _, s := range slist.PopBackAll() {
		if s.Metric == "supervisor_processes_exitCode" {
			exitCodes[s.Labels["process"]] = fmt.Sprint(s.Value)
		}
	}
	if exitCodes["web"] != "0" || exitCodes["job"] != "255" {
		t.Errorf("exit codes: got %v, want web=0 and job=255", exitCodes)
	}
}
