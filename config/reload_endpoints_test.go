package config

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"

	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/pkg/netx"
)

func TestReloadPublishesEndpointSections(t *testing.T) {
	write := setupReload(t, `[http]
enable=true
address=":9100"
[ibex]
enable=false
servers=["127.0.0.1:20090"]
`)
	write(`[http]
enable=true
address="127.0.0.1:9101"
read_timeout=3
[log]
file_name="next.log"
max_size=7
[ibex]
enable=true
interval="2s"
servers=["10.0.0.1:20090"]
[prometheus]
enable=true
log_level="warn"
[http_provider]
remote_url="https://user:hidden-value@provider.example/v1?token=hidden-value"
reload_interval=30
`)
	var buf bytes.Buffer
	defer logx.SetOutput(os.Stderr)
	logx.SetOutput(&buf)
	if err := Reload("SIGHUP", prepareNoop); err != nil {
		t.Fatal(err)
	}
	c := Config.Load()
	if c.HTTP.Address != "127.0.0.1:9101" || c.HTTP.ReadTimeout != 3 || c.Log.FileName != "next.log" || c.Log.MaxSize != 7 ||
		!c.Ibex.Enable || c.Ibex.Servers[0] != "10.0.0.1:20090" || c.Ibex.MetaDir != "tasks.d" ||
		!c.Prometheus.Enable || c.HTTPProviderConfig.ReloadInterval != 30 {
		t.Fatalf("sections not published: %+v %+v %+v", c.HTTP, c.Ibex, c.Log)
	}
	for _, key := range []string{"field=http.address\n", "field=ibex.enable\n", "field=ibex.servers\n", "field=http_provider.remote_url\n", `level=INFO msg="config reload" source=SIGHUP result=success`, "deferred=[] degraded=0"} {
		if !strings.Contains(buf.String(), key) {
			t.Errorf("missing %q in %s", key, buf.String())
		}
	}
	if strings.Contains(buf.String(), "hidden-value") {
		t.Fatal("credential leaked")
	}
	write("[prometheus]\nenable=true\nretention_size='many'")
	if Reload("SIGHUP", prepareNoop) == nil {
		t.Fatal("accepted invalid prometheus.retention_size")
	}
}

func TestReloadPrepareErrorReason(t *testing.T) {
	write := setupReload(t, "[global]\ninterval=2")
	write("[global]\ninterval=3")
	err := Reload("SIGHUP", func(*ConfigType, *ConfigType) (func() error, error) {
		return nil, fmt.Errorf("wrapped: %w", &PrepareError{Reason: "cannot listen on http.address"})
	})
	if err == nil || err.Error() != "cannot listen on http.address" {
		t.Fatalf("unexpected reason: %v", err)
	}
	err = Reload("SIGHUP", func(*ConfigType, *ConfigType) (func() error, error) {
		return nil, errors.New("hidden-value")
	})
	if err == nil || strings.Contains(err.Error(), "hidden-value") {
		t.Fatalf("unsafe reason: %v", err)
	}
}

func TestReloadAddressFamily(t *testing.T) {
	resetNetworkFamily(t)
	t.Setenv("PREFER_IPV4_STACK", "")
	write := setupReload(t, "[global]\nip_family='ipv4'")
	if err := FreezeNetworkFamily(Config.Load().Global); err != nil {
		t.Fatal(err)
	}
	tr := NewFamilyTransport(ModuleAgentWriter, &http.Transport{}, &net.Dialer{})
	family := func() (netx.Family, netx.Family) {
		tr.mu.RLock()
		defer tr.mu.RUnlock()
		return MustModuleFamily(ModuleAgentWriter).Family(), tr.policy.Family()
	}
	if active, dial := family(); active != netx.FamilyIPv4 || dial != netx.FamilyIPv4 {
		t.Fatal("unexpected start-up family")
	}

	write("[global]\nip_family='ipv6'")
	if err := Reload("SIGHUP", prepareNoop); err != nil {
		t.Fatal(err)
	}
	if active, dial := family(); active != netx.FamilyIPv6 || dial != netx.FamilyIPv6 {
		t.Fatalf("family not reloaded: active=%v transport=%v", active, dial)
	}

	for _, s := range []string{
		"[global]\nip_family='IPv4'",
		"[global]\n[global.network_overrides]\n'agent.unknown'='ipv4'",
	} {
		write(s)
		if Reload("SIGHUP", prepareNoop) == nil {
			t.Fatalf("accepted %q", s)
		}
	}
	write("[global]\nip_family='ipv4'\nip_family_strict=false")
	calls := 0
	if Reload("SIGHUP", func(*ConfigType, *ConfigType) (func() error, error) {
		return func() error {
			if calls++; calls == 1 {
				return errors.New("apply failed")
			}
			return nil
		}, nil
	}) == nil {
		t.Fatal("apply failure accepted")
	}
	if active, dial := family(); active != netx.FamilyIPv6 || dial != netx.FamilyIPv6 || !IPFamilyStrict() || ReloadMetrics().Degraded != 0 {
		t.Fatalf("failed reload kept new family: active=%v transport=%v", active, dial)
	}
}

func TestReloadProbesHostIP(t *testing.T) {
	resetNetworkFamily(t)
	t.Setenv("PREFER_IPV4_STACK", "")
	want, err := outboundIP(nil, netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceGlobal))
	if err != nil {
		t.Skipf("no IPv4 address to probe: %v", err)
	}
	prev := HostInfo
	t.Cleanup(func() { HostInfo = prev })
	write := setupReload(t, "[global]\nip_family='auto'")
	if err := FreezeNetworkFamily(Config.Load().Global); err != nil {
		t.Fatal(err)
	}

	HostInfo = &HostInfoCache{ip: "stale"}
	t.Setenv("HOSTIP", "192.0.2.1")
	write("[global]\nip_family='ipv4'")
	if err := Reload("SIGHUP", prepareNoop); err != nil {
		t.Fatal(err)
	}
	if got := HostInfo.GetIP(); got != "stale" {
		t.Fatalf("HOSTIP lost precedence: %s", got)
	}

	t.Setenv("HOSTIP", "")
	write("[global]\nip_family='auto'")
	if err := Reload("SIGHUP", prepareNoop); err != nil {
		t.Fatal(err)
	}
	HostInfo.SetIP("stale")
	write("[global]\nip_family='ipv4'")
	if err := Reload("SIGHUP", func(prev, next *ConfigType) (func() error, error) {
		// Preparation expands $ip with the probed IP; the active snapshot
		// keeps the cached one until the switch.
		if got := next.Expand("$ip"); got != want.String() {
			t.Errorf("candidate expands $ip to %s, want %s", got, want)
		}
		if got := prev.GetHostIP(); got != "stale" {
			t.Errorf("active snapshot sees %s before the switch", got)
		}
		return prepareNoop(prev, next)
	}); err != nil {
		t.Fatal(err)
	}
	if got := HostInfo.GetIP(); got != want.String() {
		t.Fatalf("host ip %s, want %s", got, want)
	}

	// A writer change probes towards the new writer address.
	writers := []WriterOption{{Url: "http://192.0.2.10:9090/write"}}
	viaWriter, err := outboundIP(writers, netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceGlobal))
	if err != nil {
		t.Fatal(err)
	}
	HostInfo.SetIP("stale")
	write("[global]\nip_family='ipv4'\n[[writers]]\nurl='" + writers[0].Url + "'")
	if err := Reload("SIGHUP", prepareNoop); err != nil {
		t.Fatal(err)
	}
	if got := HostInfo.GetIP(); got != viaWriter.String() {
		t.Fatalf("host ip %s after writers change, want %s", got, viaWriter)
	}
	write("[global]\nip_family='ipv4'")
	if err := Reload("SIGHUP", prepareNoop); err != nil {
		t.Fatal(err)
	}

	HostInfo.SetIP("stale")
	write("[global]\nip_family='auto'")
	calls := 0
	if Reload("SIGHUP", func(*ConfigType, *ConfigType) (func() error, error) {
		return func() error {
			if calls++; calls == 1 {
				return errors.New("apply failed")
			}
			return nil
		}, nil
	}) == nil {
		t.Fatal("apply failure accepted")
	}
	if got := HostInfo.GetIP(); got != "stale" {
		t.Fatalf("failed reload kept probed ip %s", got)
	}
}
