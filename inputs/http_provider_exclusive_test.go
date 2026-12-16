package inputs

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/cfg"
)

const exclusiveTestKey = "exclusive_test"

// exclusiveTestInput binds port during Init, like snmp_trap.
type exclusiveTestInput struct {
	config.PluginConfig
	Port string `toml:"port"`
}

func (*exclusiveTestInput) Clone() Input                 { return &exclusiveTestInput{} }
func (*exclusiveTestInput) Name() string                 { return exclusiveTestKey }
func (*exclusiveTestInput) ExclusiveInitKey() string     { return "" }
func (*exclusiveTestInput) GetInstances() []Instance     { return nil }
func (*exclusiveTestInput) HoldsExclusiveResource() bool { return true }

// portOperation runs inputs that hold their port until deregistered.
type portOperation struct {
	mu      sync.Mutex
	held    map[string]string // port -> checksum
	running map[string]string // checksum -> port
	stops   int
}

const exclusiveTestName = "http." + exclusiveTestKey

func (o *portOperation) RegisterInput(name string, configs []cfg.ConfigWithFormat) {
	_ = o.TryRegisterInput(name, configs)
}

func (o *portOperation) TryRegisterInput(name string, configs []cfg.ConfigWithFormat) error {
	if name != exclusiveTestName {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, c := range configs {
		in := &exclusiveTestInput{}
		if err := cfg.LoadSingleConfig(c, in); err != nil {
			return err
		}
		if in.Port == "busy" || o.held[in.Port] != "" {
			return errors.New("initialization failed: address already in use")
		}
		o.held[in.Port] = c.CheckSum()
		o.running[c.CheckSum()] = in.Port
	}
	return nil
}

func (o *portOperation) DeregisterInput(name string, sum string) {
	if name != exclusiveTestName {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stops++
	if port, ok := o.running[sum]; ok {
		delete(o.held, port)
		delete(o.running, sum)
	}
}

func (o *portOperation) state() (map[string]string, int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return maps.Clone(o.running), o.stops
}

// A changed remote configuration of an exclusive input stops the running
// one before the new one binds, restores it when the new one fails, and does
// not retry the failed configuration on later polls.
func TestHTTPProviderReplacesExclusiveInput(t *testing.T) {
	InputCreators[exclusiveTestKey] = func() Input { return &exclusiveTestInput{} }
	t.Cleanup(func() { delete(InputCreators, exclusiveTestKey) })
	host := config.HostInfo
	config.HostInfo = &config.HostInfoCache{}
	prev := config.Config.Load()
	config.Config.Store(&config.ConfigType{})
	t.Cleanup(func() { config.HostInfo = host; config.Config.Store(prev) })

	var mu sync.Mutex
	var body []byte
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = w.Write(body)
	}))
	defer remote.Close()
	version := 0
	// serve publishes the remote configuration of the test input, plus an
	// unrelated input whose change forces a new version.
	serve := func(other string, fragments map[string]string) {
		version++
		configs := map[string]map[string]cfg.ConfigWithFormat{"mem": {"m-" + other: {Config: "", Format: cfg.TomlFormat}}}
		configs[exclusiveTestKey] = map[string]cfg.ConfigWithFormat{}
		for sum, port := range fragments {
			configs[exclusiveTestKey][sum] = cfg.ConfigWithFormat{Config: "port='" + port + "'", Format: cfg.TomlFormat}
		}
		data, err := json.Marshal(map[string]any{"version": fmt.Sprint(version), "configs": configs})
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		body = data
		mu.Unlock()
	}
	op := &portOperation{held: map[string]string{}, running: map[string]string{}}
	p := &HTTPProvider{RemoteUrl: remote.URL, client: remote.Client(), cache: newInnerCache(), op: op}
	poll := func() {
		t.Helper()
		changed, err := p.LoadConfig(&config.ConfigType{})
		if err != nil {
			t.Fatal(err)
		}
		if changed {
			p.applyChanges()
		}
	}
	expect := func(running map[string]string, stopped bool) {
		t.Helper()
		_, before := op.state()
		poll()
		got, after := op.state()
		if !maps.Equal(got, running) {
			t.Fatalf("running %v, want %v", got, running)
		}
		if (after != before) != stopped {
			t.Fatalf("stopped=%v, want %v", after != before, stopped)
		}
		names, _ := p.GetInputConfig(exclusiveTestKey)
		if len(names) != len(running) {
			t.Fatalf("provider serves %d configurations, %d running", len(names), len(running))
		}
		for _, c := range names {
			if _, ok := running[c.CheckSum()]; !ok {
				t.Fatalf("provider serves %s, which is not running", c.CheckSum())
			}
		}
	}

	serve("a", map[string]string{"s1": "161"})
	expect(map[string]string{"s1": "161"}, false)
	// Same port, new configuration: only applies if s1 stops first.
	serve("a", map[string]string{"s2": "161"})
	expect(map[string]string{"s2": "161"}, true)
	// The new configuration fails: s2 is restored.
	serve("a", map[string]string{"s3": "busy"})
	expect(map[string]string{"s2": "161"}, true)
	// An unrelated change offers s3 again: the listener is not stopped.
	serve("b", map[string]string{"s3": "busy"})
	expect(map[string]string{"s2": "161"}, false)
	// Back to the running configuration, then s3 is tried once more.
	serve("c", map[string]string{"s2": "161"})
	expect(map[string]string{"s2": "161"}, false)
	serve("d", map[string]string{"s3": "busy"})
	expect(map[string]string{"s2": "161"}, true)
	// A different configuration is tried and applies.
	serve("d", map[string]string{"s4": "162"})
	expect(map[string]string{"s4": "162"}, true)
	// Removal still stops it.
	serve("e", nil)
	expect(map[string]string{}, true)
}
