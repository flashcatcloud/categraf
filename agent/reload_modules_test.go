package agent

import (
	"errors"
	"strings"
	"testing"

	"flashcat.cloud/categraf/config"
)

// A rollback cannot reliably stop a Prometheus instance that is replaying its
// WAL, so only modules that cannot fail to apply may follow it. Review the
// reasoning at prometheusModule before adding one.
func TestOnlyIbexFollowsPrometheus(t *testing.T) {
	var after []string
	for _, m := range modules[prometheusModule+1:] {
		after = append(after, m.name)
	}
	if modules[prometheusModule].name != "prometheus" || len(after) != 1 || after[0] != "ibex" {
		t.Fatalf("modules applied after prometheus: %v", after)
	}
}

// Enabling a module the binary was built without is refused before any
// module changes; one enabled since startup stays tolerated.
func TestReloadRefusesModuleNotBuilt(t *testing.T) {
	orig := modules
	defer func() { modules = orig }()
	modules = []moduleSpec{
		{name: "prometheus", enabled: orig[prometheusModule].enabled, rebuild: orig[prometheusModule].rebuild},
		{name: "ibex", excluded: true, enabled: orig[ibexModule].enabled},
	}
	base := &config.ConfigType{Prometheus: &config.Prometheus{Enable: true, LogLevel: "error"}}
	a := &Agent{applied: []*config.ConfigType{base, base}, unavailable: map[int]bool{}}

	next := *base
	next.Prometheus = &config.Prometheus{Enable: true, LogLevel: "warn"}
	next.Ibex = &config.IbexConfig{Enable: true, Servers: []string{"127.0.0.1:1"}}
	err := a.checkBuilt(base, &next)
	var reason *config.PrepareError
	if !errors.As(err, &reason) || !strings.HasPrefix(reason.Reason, "ibex: not included in this build") {
		t.Fatalf("enabling a module left out of the build not refused: %v", err)
	}

	// Started with [ibex] enabled: later reloads keep ignoring it.
	enabled := *base
	enabled.Ibex = next.Ibex
	a.applied = []*config.ConfigType{&enabled, &enabled}
	if err := a.checkBuilt(&enabled, &next); err != nil {
		t.Fatalf("module enabled since startup refused: %v", err)
	}
	labels := *base
	labels.Global.Labels = map[string]string{"region": "west"}
	a.applied = []*config.ConfigType{base, base}
	if err := a.checkBuilt(base, &labels); err != nil {
		t.Fatal(err)
	}
}
