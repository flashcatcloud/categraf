package agent

import (
	"errors"
	"reflect"
	"slices"
	"sync"
	"time"

	"flashcat.cloud/categraf/api"
	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/heartbeat"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/pkg/logoutput"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/writer"
)

type Agent struct {
	mu     sync.Mutex
	agents []AgentModule
	// applied is the configuration each module was last reconciled with. A
	// failed reload stops part way, so recovery starts from these.
	applied     []*config.ConfigType
	heartbeat   *heartbeat.Worker
	unavailable map[int]bool
	retired     []*MetricsAgent
	stoppedLogs *LogsAgent
	// deadBefore records, for the duration of one reload, the configuration
	// of each retryDead module that was already not running when the reload
	// began.
	deadBefore map[int]*config.ConfigType
	shutdown   chan struct{}
	running    bool
	watch      *configWatcher
}

// AgentModule is the interface for agent modules
// Use NewXXXAgent() to create a new agent module
// if the agent module is not needed, return nil
type AgentModule interface {
	Start() error
	Stop() error
}

type moduleSpec struct {
	enabled func(*config.ConfigType) bool
	create  func() AgentModule
	// rebuild reports a change that a running module applies by restarting.
	rebuild func(old, next *config.ConfigType) bool
	// retryDead makes restarting a module that was already not running
	// before the reload best effort while its section is unchanged: a
	// failure is logged and neither fails nor rolls back the reload.
	retryDead bool
	// name identifies the module in reload errors.
	name string
	// excluded is set when a build tag leaves the module out of the binary.
	excluded bool
}

// reconfigurer is a running module that applies a changed section in place.
type reconfigurer interface {
	Reconfigure(old, next *config.ConfigType)
}

// Stopping a Prometheus instance that is still replaying its WAL can time
// out, so a rollback must never have to undo a Prometheus restart because a
// later module failed. Only ibex follows it: it cannot fail to apply once
// checkBuilt has accepted the change. ibex comes last so that a reload that
// fails at any other module never connects it to the new servers.
const (
	metricsModule = iota
	logsModule
	prometheusModule
	ibexModule
)

var logsNetworkModules = []string{config.ModuleLogsHTTP, config.ModuleLogsTCP, config.ModuleLogsKafka, config.ModuleLogsDocker, config.ModuleLogsKubelet}

// Keep constructor order stable for startup, reconciliation and shutdown.
var modules = []moduleSpec{
	metricsModule: {name: "metrics", enabled: func(c *config.ConfigType) bool { return len(c.Global.Providers) > 0 }, create: NewMetricsAgent},
	logsModule: {
		name:     "logs",
		excluded: !logsBuilt,
		enabled:  func(c *config.ConfigType) bool { return c.Logs.Enabled() },
		create:   NewLogsAgent,
		rebuild: func(old, next *config.ConfigType) bool {
			return slices.ContainsFunc(logsNetworkModules, func(name string) bool { return config.ModuleFamilyChanged(old, next, name) })
		},
	},
	prometheusModule: {
		name:     "prometheus",
		excluded: !prometheusBuilt,
		enabled:  func(c *config.ConfigType) bool { return c.Prometheus != nil && c.Prometheus.Enable },
		create:   NewPrometheusAgent,
		rebuild: func(old, next *config.ConfigType) bool {
			return !reflect.DeepEqual(old.Prometheus, next.Prometheus) || config.ModuleFamilyChanged(old, next, config.ModuleAgentPrometheus)
		},
		retryDead: true,
	},
	ibexModule: {name: "ibex", excluded: !ibexBuilt, enabled: func(c *config.ConfigType) bool { return c.Ibex != nil && c.Ibex.Enable }, create: NewIbexAgent},
}

func NewAgent() (*Agent, error) {
	agent := &Agent{shutdown: make(chan struct{}), agents: make([]AgentModule, len(modules)), applied: make([]*config.ConfigType, len(modules)), unavailable: map[int]bool{}}
	for i, m := range modules {
		agent.applied[i] = config.Config.Load()
		if m.enabled(config.Config.Load()) {
			agent.agents[i] = m.create()
			if agent.agents[i] == nil {
				agent.unavailable[i] = true
			}
		}
	}
	for _, ag := range agent.agents {
		if ag != nil {
			return agent, nil
		}
	}
	return nil, errors.New("no valid running agents, please check configuration")
}

func (a *Agent) Start() {
	a.mu.Lock()
	defer a.mu.Unlock()

	logx.Info("agent starting")
	h, err := heartbeat.Prepare(config.Config.Load().Heartbeat)
	if err != nil {
		logx.Errorf("failed to create heartbeat client: %v", err)
	}
	a.heartbeat = h
	h.Start()
	for _, agent := range a.agents {
		if agent == nil {
			continue
		}
		if err := agent.Start(); err != nil {
			logx.Errorf("start [%T] err: [%+v]", agent, err)
		} else {
			logx.Infof("[%T] started", agent)
		}
	}
	a.running = true
	a.syncWatch()
	logx.Info("agent started")
}

func (a *Agent) Stop() {
	a.mu.Lock()
	defer a.mu.Unlock()

	logx.Info("agent stopping")
	if a.running && a.shutdown != nil {
		close(a.shutdown)
	}
	a.running = false
	a.syncWatch()
	a.heartbeat.Stop()
	for _, agent := range a.agents {
		if agent == nil {
			continue
		}
		if err := agent.Stop(); err != nil {
			logx.Errorf("stop [%T] err: [%+v]", agent, err)
		} else {
			logx.Infof("[%T] stopped", agent)
		}
	}
	logx.Info("agent stopped")
}

func (a *Agent) Reload() error { return a.ReloadFrom("SIGHUP") }

// ReloadFrom reloads the main configuration; source names the trigger in the
// audit log. A trigger that arrives before Start or after Stop is ignored.
func (a *Agent) ReloadFrom(source string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.running {
		logx.Warnf("config reload source=%s ignored: agent is not running", source)
		return errNotRunning
	}
	before := a.agents[metricsModule]
	err := a.reloadLocked(source, false)
	if ma, ok := before.(*MetricsAgent); err == nil && (source == "SIGHUP" || source == "paramchange") && ok && ma == a.agents[metricsModule] {
		for _, p := range ma.InputProviders {
			if r, ok := p.(interface{ Refresh() }); ok {
				r.Refresh()
			}
		}
	}
	a.syncWatch()
	return err
}

// Both triggers hold a.mu. Apply and recovery share the last stopped log
// pipeline, even when a failed replacement left the module slot empty.
func (a *Agent) reloadLocked(source string, watched bool) error {
	a.deadBefore = a.notRunning()
	defer func() { a.stoppedLogs, a.deadBefore = nil, nil }()
	rollback := false
	return config.Reload(source, func(_, next *config.ConfigType) (func() error, error) {
		// Only the change itself is refused; a rollback must restore what
		// the change already touched.
		if !rollback {
			rollback = true
			if err := a.checkBuilt(config.Config.Load(), next); err != nil {
				return nil, err
			}
			if err := a.checkReplaying(config.Config.Load(), next); err != nil {
				return nil, err
			}
		}
		// Heartbeat and writers commit only after all modules succeed. On
		// rollback the published snapshot already matches those components.
		return a.prepare(config.Config.Load(), next, watched)
	})
}

var errNotRunning = errors.New("agent is not running")

// notRunning returns the configuration of each retryDead module that is
// enabled but has no running instance.
func (a *Agent) notRunning() map[int]*config.ConfigType {
	dead := map[int]*config.ConfigType{}
	for i, m := range modules {
		if !m.retryDead || i >= len(a.agents) || i >= len(a.applied) || a.applied[i] == nil || a.unavailable[i] || !m.enabled(a.applied[i]) {
			continue
		}
		s, ok := a.agents[i].(interface{ stopping() bool })
		if a.agents[i] == nil || ok && s.stopping() {
			dead[i] = a.applied[i]
		}
	}
	return dead
}

// moduleError names the module in a preparation failure for the reload
// audit log. Callers pass errors that carry no URLs or credentials.
func moduleError(module string, err error) error {
	if _, ok := errors.AsType[*config.PrepareError](err); ok {
		return err
	}
	return &config.PrepareError{Reason: module + ": " + err.Error()}
}

// checkBuilt refuses a reload that enables a module this binary was built
// without, before any module changes. A module enabled since startup stays
// tolerated, as it was at startup.
func (a *Agent) checkBuilt(old, next *config.ConfigType) error {
	for i, m := range modules {
		if !m.excluded || !m.enabled(next) {
			continue
		}
		base := old
		if i < len(a.applied) && a.applied[i] != nil {
			base = a.applied[i]
		}
		if !m.enabled(base) {
			return &config.PrepareError{Reason: m.name + ": not included in this build, cannot enable it"}
		}
	}
	return nil
}

// checkReplaying refuses a reload that would have to stop a module still
// replaying its storage: the replay cannot be interrupted, and a new instance
// must not open the same storage before it ends.
func (a *Agent) checkReplaying(old, next *config.ConfigType) error {
	for i, m := range modules {
		if i >= len(a.agents) || m.rebuild == nil {
			continue
		}
		r, ok := a.agents[i].(interface{ replaying() bool })
		if !ok {
			continue
		}
		base := old
		if i < len(a.applied) && a.applied[i] != nil {
			base = a.applied[i]
		}
		if (!m.enabled(next) || m.rebuild(base, next)) && r.replaying() {
			return &config.PrepareError{Reason: "prometheus: embedded instance is still replaying its WAL, retry the reload once it is ready"}
		}
	}
	return nil
}

type preparedMetrics struct {
	agent  *MetricsAgent
	inputs []inputConfig
	// family re-registers the inputs of remote providers under new
	// address-family settings.
	family    bool
	providers []func()
}

// prepare builds everything a reload needs while the previous configuration
// stays active, and returns the function applying it after the switch.
func (a *Agent) prepare(old, next *config.ConfigType, watched bool) (func() error, error) {
	commitLog, err := logoutput.Prepare(next.Log, next.LogLevel())
	if err != nil {
		return nil, &config.PrepareError{Reason: err.Error()}
	}
	logsChanged := !reflect.DeepEqual(old.Logs, next.Logs)
	if logsChanged && next.Logs.Enabled() {
		if err := validateSpoolTransition(old, next); err != nil {
			return nil, moduleError("logs", err)
		}
		if err := validateLogs(next); err != nil {
			return nil, moduleError("logs", err)
		}
	}
	heartbeatChanged := !reflect.DeepEqual(old.Heartbeat, next.Heartbeat)
	var h *heartbeat.Worker
	if heartbeatChanged {
		var err error
		h, err = heartbeat.Prepare(next.Heartbeat)
		if err != nil {
			return nil, moduleError("heartbeat", err)
		}
	}
	// A failed rollback can leave the metrics agent on a different provider,
	// endpoint or address family from the published snapshot.
	metricsBase := old
	if len(a.applied) > metricsModule && a.applied[metricsModule] != nil {
		metricsBase = a.applied[metricsModule]
	}
	prepared, err := a.prepareMetrics(metricsBase, next, watched)
	if err != nil {
		return nil, err
	}
	discard := func() {
		if prepared.agent != nil && prepared.agent != a.agents[metricsModule] {
			_ = prepared.agent.Stop()
		}
	}
	var finish func(bool)
	if !reflect.DeepEqual(old.Writers, next.Writers) || !reflect.DeepEqual(old.WriterOpt, next.WriterOpt) {
		finish, err = writer.PrepareReload(next)
		if err != nil {
			discard()
			return nil, err
		}
	}
	commitHTTP, _, err := api.Prepare(old, next)
	if err != nil {
		discard()
		if finish != nil {
			finish(false)
		}
		return nil, err
	}
	return func() error {
		commitLog()
		commitHTTP()
		err := a.reconcile(old, next, prepared)
		if err == nil && heartbeatChanged {
			a.heartbeat.Stop()
			a.heartbeat = h
			h.Start()
		}
		if finish != nil {
			finish(err == nil)
		}
		return err
	}, nil
}

func (a *Agent) prepareMetrics(old, next *config.ConfigType, watched bool) (prepared preparedMetrics, err error) {
	if len(next.Global.Providers) == 0 {
		return prepared, nil
	}
	ma, _ := a.agents[metricsModule].(*MetricsAgent)
	replacing := ma == nil || !slices.Equal(old.Global.Providers, next.Global.Providers)
	if replacing {
		if ma, err = newMetricsAgent(next); err != nil {
			return prepared, err
		}
		defer func() {
			if err != nil {
				_ = ma.Stop()
			}
		}()
	}
	family := !replacing && config.PluginFamilyChanged(old, next)
	configs, err := ma.prepareInputs(next, replacing, family)
	if err != nil {
		return prepared, err
	}
	if watched && a.watch != nil {
		for _, c := range configs {
			if c.readFailed {
				_, key := inputs.ParseInputName(c.name)
				a.watch.retryInput(key)
			}
		}
	}
	if config.PluginFamilyChanged(old, next) {
		if err = ma.checkFamily(configs, next); err != nil {
			return prepared, err
		}
	}
	prepared = preparedMetrics{agent: ma, inputs: configs, family: family}
	if replacing || reflect.DeepEqual(old.HTTPProviderConfig, next.HTTPProviderConfig) && !config.ModuleFamilyChanged(old, next, config.ModuleAgentHTTPProvider) {
		return prepared, nil
	}
	for _, p := range ma.InputProviders {
		if r, ok := p.(interface {
			PrepareReconfigure(*config.ConfigType) (func(), error)
		}); ok {
			apply, err := r.PrepareReconfigure(next)
			if err != nil {
				return prepared, &config.PrepareError{Reason: "invalid http_provider settings"}
			}
			prepared.providers = append(prepared.providers, apply)
		}
	}
	return prepared, nil
}

func (a *Agent) reconcile(old, next *config.ConfigType, prepared preparedMetrics) error {
	// Discard retired agents only once their last in-flight gather has exited.
	a.retired = slices.DeleteFunc(a.retired, func(ma *MetricsAgent) bool { return ma.drained() })
	if len(a.applied) != len(modules) {
		a.applied = make([]*config.ConfigType, len(modules))
	}
	for i, m := range modules {
		if a.applied[i] == nil {
			a.applied[i] = old
		}
		if err := a.reconcileModule(i, m, next, prepared); err != nil {
			return err
		}
		a.applied[i] = next
	}
	for _, m := range a.agents {
		if m != nil {
			return nil
		}
	}
	return errors.New("no running modules")
}

// reconcileModule moves one module from the configuration it was last
// reconciled with to next.
func (a *Agent) reconcileModule(i int, m moduleSpec, next *config.ConfigType, prepared preparedMetrics) error {
	old := a.applied[i]
	active := a.agents[i]
	was, want := m.enabled(old), m.enabled(next)
	ma, metrics := active.(*MetricsAgent)
	rebuild := metrics && ma != prepared.agent || !metrics && was && want && m.rebuild != nil && m.rebuild(old, next)
	if logs, ok := active.(*LogsAgent); ok && logs.retryDelivery() {
		rebuild = true
	}
	if i == logsModule && !reflect.DeepEqual(old.Logs, next.Logs) {
		rebuild = true
		delete(a.unavailable, i)
	}
	var pending *LogsAgent
	// A timed-out stop cannot be undone by restoring the old snapshot.
	if m, ok := active.(interface{ stopping() bool }); ok && m.stopping() {
		rebuild = true
	}
	// Retrying a module that was not running before this reload, with the
	// section it failed with, must not fail the reload or its rollback.
	dead, known := a.deadBefore[i]
	known = known && m.retryDead && !m.rebuild(dead, next)
	// A pipeline still stopping owns the registry. Let Stop below
	// report that state without connecting a producer we cannot use.
	if logs, ok := active.(*LogsAgent); ok && !logs.stopping() && want && rebuild {
		var ok bool
		pending, ok = m.create().(*LogsAgent)
		if !ok {
			return errors.New("cannot create log pipeline")
		}
		if err := pending.connect(); err != nil {
			pending.discard()
			return err
		}
	}
	if r, ok := active.(reconfigurer); ok && was && want && !rebuild {
		r.Reconfigure(old, next)
	}
	if active != nil && (!want || rebuild) {
		if err := active.Stop(); err != nil {
			if known && want {
				logx.Warnf("[%T] is still stopping, will retry on the next reload: %v", active, err)
				return nil
			}
			if logs, ok := active.(*LogsAgent); ok {
				logs.resumeAfterStop(a)
			}
			if pending != nil {
				pending.discard()
			}
			return err
		}
		if logs, ok := active.(*LogsAgent); ok {
			a.stoppedLogs = logs
		}
		if metrics && !ma.drained() {
			a.retired = append(a.retired, ma)
		}
		a.agents[i] = nil
	}
	if !want {
		return nil
	}
	if i == metricsModule && prepared.agent != nil {
		if ma == prepared.agent && old == next {
			return nil
		}
		if prepared.family && config.IPFamilyStrict() {
			if err := ma.stageFamilyInputs(prepared.inputs); err != nil {
				return err
			}
		}
		for _, apply := range prepared.providers {
			apply()
		}
		if ma != nil && ma != prepared.agent {
			prepared.agent.inheritSchedules(ma)
		}
		prepared.agent.applyInputs(prepared.inputs, ma != prepared.agent, old.Interval() != next.Interval(), prepared.family)
		a.agents[i] = prepared.agent
		delete(a.unavailable, i)
		return nil
	}
	if a.agents[i] == nil {
		// A disabled build tag can make a configured module unavailable.
		// Do not retry unchanged, unavailable modules on every signal.
		if was && a.unavailable[i] {
			return nil
		}
		var replacement AgentModule
		if pending != nil {
			replacement = pending
		} else {
			replacement = m.create()
		}
		if replacement == nil {
			return errors.New("cannot create module")
		}
		if logs, ok := replacement.(*LogsAgent); ok {
			logs.prepareReload(a.stoppedLogs)
		}
		start := replacement.Start
		if r, ok := replacement.(interface{ StartForReload() error }); ok {
			start = r.StartForReload
		}
		if err := start(); err != nil {
			stopErr := replacement.Stop()
			if known {
				// Keep the instance: it reports stopping, so the next
				// reload retries it.
				logx.Errorf("[%T] is still not running, will retry on the next reload: %v", replacement, err)
				a.agents[i] = replacement
				return nil
			}
			if stopErr != nil {
				a.agents[i] = replacement
				return stopErr
			}
			return err
		}
		a.agents[i] = replacement
		delete(a.unavailable, i)
	}
	return nil
}

// WaitStopped waits, at most timeout, for the inputs signalled by Stop to
// finish the gather in progress, so their samples reach the writer before it
// is closed.
func (a *Agent) WaitStopped(timeout time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	deadline := time.Now().Add(timeout)
	for _, ma := range a.retired {
		ma.WaitStopped(time.Until(deadline))
	}
	for _, agent := range a.agents {
		if agent == nil {
			continue
		}
		if w, ok := agent.(interface{ WaitStopped(time.Duration) }); ok {
			w.WaitStopped(time.Until(deadline))
		}
	}
}
