package supervisor

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"

	"github.com/kolo/xmlrpc"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/pkg/filter"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/types"
)

const inputName = "supervisor"

type (
	Supervisor struct {
		config.PluginConfig

		Instances []*Instance `toml:"instances"`
	}

	Instance struct {
		config.InstanceConfig

		Url            string   `toml:"url"`
		MetricsInclude []string `toml:"metrics_include"`
		MetricsExclude []string `toml:"metrics_exclude"`

		gatherMu    sync.Mutex
		rpcClient   *xmlrpc.Client
		transport   *rpcTransport
		cancel      context.CancelFunc
		fieldFilter filter.Filter
	}

	processInfo struct {
		Name          string `xmlrpc:"name"`
		Group         string `xmlrpc:"group"`
		Description   string `xmlrpc:"description"`
		Start         int32  `xmlrpc:"start"`
		Stop          int32  `xmlrpc:"stop"`
		Now           int32  `xmlrpc:"now"`
		State         int16  `xmlrpc:"state"`
		Statename     string `xmlrpc:"statename"`
		StdoutLogfile string `xmlrpc:"stdout_logfile"`
		StderrLogfile string `xmlrpc:"stderr_logfile"`
		SpawnErr      string `xmlrpc:"spawnerr"`
		ExitStatus    int8   `xmlrpc:"exitstatus"`
		Pid           int32  `xmlrpc:"pid"`
	}

	supervisorInfo struct {
		StateCode int8   `xmlrpc:"statecode"`
		StateName string `xmlrpc:"statename"`
		Ident     string
	}
)

func init() {
	inputs.Add(inputName, func() inputs.Input {
		return &Supervisor{}
	})
}

func (s *Supervisor) Clone() inputs.Input {
	return &Supervisor{}
}

func (s *Supervisor) Name() string {
	return inputName
}

var _ inputs.SampleGatherer = new(Instance)
var _ inputs.Input = new(Supervisor)
var _ inputs.InstancesGetter = new(Supervisor)
var _ inputs.Dropper = new(Supervisor)

func (s *Supervisor) Drop() {
	for _, ins := range s.Instances {
		ins.Drop()
	}
}

// xmlrpc.Client does not expose a context on Call. Tie both the request and
// response body to the instance lifetime so Drop can interrupt either one.
type rpcTransport struct {
	*http.Transport
	ctx context.Context
}

func (t *rpcTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.Transport.RoundTrip(req.WithContext(t.ctx))
}

func (s *Supervisor) GetInstances() []inputs.Instance {
	ret := make([]inputs.Instance, len(s.Instances))
	for i := range s.Instances {
		ret[i] = s.Instances[i]
	}
	return ret
}

func (ins *Instance) Init() error {
	if ins.Url == "" {
		return types.ErrInstancesEmpty
	}
	fieldFilter, err := filter.NewIncludeExcludeFilter(ins.MetricsInclude, ins.MetricsExclude)
	if err != nil {
		return fmt.Errorf("metrics filter setup failed: %w", err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	ins.FamilyPolicy().ConfigureHTTPTransport(transport)
	ctx, cancel := context.WithCancel(context.Background())
	rt := &rpcTransport{Transport: transport, ctx: ctx}
	client, err := xmlrpc.NewClient(ins.Url, rt)
	if err != nil {
		cancel()
		return fmt.Errorf("XML-RPC client initialization failed: %w", err)
	}
	ins.fieldFilter = fieldFilter
	ins.transport, ins.cancel, ins.rpcClient = rt, cancel, client
	return nil
}

func (ins *Instance) Drop() {
	if ins.cancel == nil {
		return // Init failed or was skipped.
	}
	// Stop HTTP first. Closing the XML-RPC codec while a call is handing
	// its response to the reader can leave the caller blocked forever.
	ins.cancel()
	ins.gatherMu.Lock()
	defer ins.gatherMu.Unlock()
	if ins.rpcClient != nil {
		_ = ins.rpcClient.Close()
		ins.transport.CloseIdleConnections()
		ins.rpcClient = nil
	}
}

func (ins *Instance) call(method string, reply any) bool {
	err := ins.rpcClient.Call(method, nil, reply)
	if ins.transport.ctx.Err() != nil {
		return false // Normal shutdown, not a collection error.
	}
	if err != nil {
		logx.Errorf("%s failed: %v", method, err)
		return false
	}
	return true
}

func (ins *Instance) Gather(slist *types.SampleList) {
	ins.gatherMu.Lock()
	defer ins.gatherMu.Unlock()
	if ins.rpcClient == nil || ins.transport.ctx.Err() != nil {
		return
	}
	// API call to get information about all running processes
	var rawProcessData []processInfo
	if !ins.call("supervisor.getAllProcessInfo", &rawProcessData) {
		return
	}

	// API call to get information about instance status
	var status supervisorInfo
	if !ins.call("supervisor.getState", &status) {
		return
	}

	// API call to get identification string
	if !ins.call("supervisor.getIdentification", &status.Ident) {
		return
	}

	// Iterating through array of structs with processes info and adding fields to accumulator
	for _, process := range rawProcessData {
		processTags, processFields, err := ins.parseProcessData(process, status)
		if err != nil {
			logx.Errorf("failed to parse process data: %v", err)
			continue
		}
		slist.PushSamples("supervisor_processes", processFields, processTags)
	}

	// Adding instance info fields to accumulator
	instanceTags, instanceFields, err := ins.parseInstanceData(status)
	if err != nil {
		logx.Errorf("failed to parse instance data: %v", err)
		return
	}
	slist.PushSamples("supervisor_instance", instanceFields, instanceTags)
	return
}

func (ins *Instance) parseProcessData(pInfo processInfo, status supervisorInfo) (map[string]string, map[string]any, error) {
	source, port, err := parseServer(ins.Url)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse server string: %w", err)
	}

	tags := map[string]string{
		"process": pInfo.Name,
		"group":   pInfo.Group,
		"id":      status.Ident,
		"source":  source,
		"port":    port,
	}
	fields := map[string]any{
		"uptime": pInfo.Now - pInfo.Start,
		"state":  pInfo.State,
	}
	if ins.fieldFilter.Match("pid") {
		fields["pid"] = pInfo.Pid
	}
	if ins.fieldFilter.Match("exitCode") {
		fields["exitCode"] = pInfo.ExitStatus
	}

	return tags, fields, nil
}

func (ins *Instance) parseInstanceData(status supervisorInfo) (map[string]string, map[string]any, error) {
	source, port, err := parseServer(ins.Url)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse server string: %w", err)
	}

	tags := map[string]string{
		"id":     status.Ident,
		"source": source,
		"port":   port,
	}
	fields := map[string]any{
		"state": status.StateCode,
	}

	return tags, fields, nil
}

// parseServer get only address and port from URL
func parseServer(rowUrl string) (source, port string, err error) {
	parsedURL, err := url.Parse(rowUrl)
	if err != nil {
		return "", "", err
	}
	host, port, splitErr := net.SplitHostPort(parsedURL.Host)
	if splitErr != nil {
		if parsedURL.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return host, port, nil
}
