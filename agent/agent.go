package agent

import (
	"errors"
	"log"
	"reflect"
	"slices"
	"sync"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/heartbeat"
	"flashcat.cloud/categraf/writer"
)

type Agent struct {
	mu          sync.Mutex
	agents      []AgentModule
	heartbeat   *heartbeat.Worker
	unavailable map[int]bool
	retired     []*MetricsAgent
	stoppedLogs *LogsAgent
	running     bool
	watch       *configWatcher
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
}

const (
	metricsModule = iota
	logsModule
)

// Keep constructor order stable for startup, reconciliation and shutdown.
var modules = []moduleSpec{
	metricsModule: {func(c *config.ConfigType) bool { return len(c.Global.Providers) > 0 }, NewMetricsAgent},
	{func(c *config.ConfigType) bool { return c.Logs.Enabled() }, NewLogsAgent},
	{func(c *config.ConfigType) bool { return c.Prometheus != nil && c.Prometheus.Enable }, NewPrometheusAgent},
	{func(c *config.ConfigType) bool { return c.Ibex != nil && c.Ibex.Enable }, NewIbexAgent},
}

func NewAgent() (*Agent, error) {
	agent := &Agent{agents: make([]AgentModule, len(modules)), unavailable: map[int]bool{}}
	for i, m := range modules {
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

	log.Println("I! agent starting")
	h, err := heartbeat.Prepare(config.Config.Load().Heartbeat)
	if err != nil {
		log.Print("E! failed to create heartbeat client")
	}
	a.heartbeat = h
	h.Start()
	for _, agent := range a.agents {
		if agent == nil {
			continue
		}
		if err := agent.Start(); err != nil {
			log.Printf("E! start [%T] err: [%+v]", agent, err)
		} else {
			log.Printf("I! [%T] started", agent)
		}
	}
	a.running = true
	a.syncWatch()
	log.Println("I! agent started")
}

func (a *Agent) Stop() {
	a.mu.Lock()
	defer a.mu.Unlock()

	log.Println("I! agent stopping")
	a.running = false
	a.syncWatch()
	a.heartbeat.Stop()
	for _, agent := range a.agents {
		if agent == nil {
			continue
		}
		if err := agent.Stop(); err != nil {
			log.Printf("E! stop [%T] err: [%+v]", agent, err)
		} else {
			log.Printf("I! [%T] stopped", agent)
		}
	}
	log.Println("I! agent stopped")
}

func (a *Agent) Reload() error { return a.ReloadFrom("SIGHUP") }

// ReloadFrom reloads the main configuration; source names the trigger in the
// audit log. A trigger that arrives before Start or after Stop is ignored.
func (a *Agent) ReloadFrom(source string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.running {
		log.Printf("W! config reload source=%s ignored: agent is not running", source)
		return errNotRunning
	}
	err := a.reloadLocked(source, false)
	a.syncWatch()
	return err
}

// Both triggers hold a.mu. Apply and recovery share the last stopped log
// pipeline, even when a failed replacement left the module slot empty.
func (a *Agent) reloadLocked(source string, watched bool) error {
	defer func() { a.stoppedLogs = nil }()
	return config.Reload(source, func(old, next *config.ConfigType) (func() error, error) {
		return a.prepare(old, next, watched)
	})
}

var errNotRunning = errors.New("agent is not running")

type preparedMetrics struct {
	agent  *MetricsAgent
	inputs []inputConfig
}

func (a *Agent) prepare(old, next *config.ConfigType, watched bool) (func() error, error) {
	logsChanged := !reflect.DeepEqual(old.Logs, next.Logs)
	if logsChanged && next.Logs.Enabled() {
		if err := validateLogs(next); err != nil {
			return nil, err
		}
	}
	heartbeatChanged := !reflect.DeepEqual(old.Heartbeat, next.Heartbeat)
	var h *heartbeat.Worker
	if heartbeatChanged {
		var err error
		h, err = heartbeat.Prepare(next.Heartbeat)
		if err != nil {
			return nil, err
		}
	}
	prepareMetrics := a.prepareMetrics
	if watched {
		prepareMetrics = a.prepareWatchedMetrics
	}
	prepared, err := prepareMetrics(old, next)
	if err != nil {
		return nil, err
	}
	var finish func(bool)
	if !reflect.DeepEqual(old.Writers, next.Writers) || !reflect.DeepEqual(old.WriterOpt, next.WriterOpt) {
		finish, err = writer.PrepareReload(next)
		if err != nil {
			if prepared.agent != nil && prepared.agent != a.agents[metricsModule] {
				_ = prepared.agent.Stop()
			}
			return nil, err
		}
	}
	return func() error {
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

func (a *Agent) prepareMetrics(old, next *config.ConfigType) (preparedMetrics, error) {
	var prepared preparedMetrics
	if len(next.Global.Providers) > 0 {
		ma, _ := a.agents[metricsModule].(*MetricsAgent)
		replacing := ma == nil || !slices.Equal(old.Global.Providers, next.Global.Providers)
		if replacing {
			var err error
			ma, err = newMetricsAgent(next)
			if err != nil {
				return preparedMetrics{}, err
			}
		}
		configs, err := ma.prepareInputs(next, replacing)
		if err != nil {
			if replacing {
				_ = ma.Stop()
			}
			return preparedMetrics{}, err
		}
		prepared = preparedMetrics{agent: ma, inputs: configs}
	}
	return prepared, nil
}

func (a *Agent) reconcile(old, next *config.ConfigType, prepared preparedMetrics) error {
	// Discard retired agents only once their last in-flight gather has exited.
	a.retired = slices.DeleteFunc(a.retired, func(ma *MetricsAgent) bool { return ma.drained() })
	for i, m := range modules {
		active := a.agents[i]
		was, want := m.enabled(old), m.enabled(next)
		ma, metrics := active.(*MetricsAgent)
		rebuild := metrics && ma != prepared.agent
		if i == logsModule && !reflect.DeepEqual(old.Logs, next.Logs) {
			rebuild = true
			delete(a.unavailable, i)
		}
		if active != nil && (!want || rebuild) {
			if err := active.Stop(); err != nil {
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
			continue
		}
		if i == metricsModule && prepared.agent != nil {
			prepared.agent.applyInputs(prepared.inputs, ma != prepared.agent, old.Interval() != next.Interval())
			a.agents[i] = prepared.agent
			delete(a.unavailable, i)
			continue
		}
		if a.agents[i] == nil {
			// A disabled build tag can make a configured module unavailable.
			// Do not retry unchanged, unavailable modules on every signal.
			if was && a.unavailable[i] {
				continue
			}
			replacement := m.create()
			if replacement == nil {
				return errors.New("cannot create module")
			}
			if logs, ok := replacement.(*LogsAgent); ok {
				logs.prepareReload(a.stoppedLogs)
			}
			if err := replacement.Start(); err != nil {
				_ = replacement.Stop()
				return err
			}
			a.agents[i] = replacement
			delete(a.unavailable, i)
		}
	}
	for _, m := range a.agents {
		if m != nil {
			return nil
		}
	}
	return errors.New("no running modules")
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
