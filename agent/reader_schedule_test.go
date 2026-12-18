package agent

import (
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/types"
)

const scheduleInput = "zz_schedule"

type scheduleEvent struct {
	kind, tag string
	at        time.Time
}

type scheduleLog struct {
	mu     sync.Mutex
	events []scheduleEvent
}

func (l *scheduleLog) add(kind, tag string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, scheduleEvent{kind, tag, time.Now()})
}

func (l *scheduleLog) get() []scheduleEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

func (l *scheduleLog) find(kind, tag string) (scheduleEvent, bool) {
	for _, e := range l.get() {
		if e.kind == kind && e.tag == tag {
			return e, true
		}
	}
	return scheduleEvent{}, false
}

type scheduleTestInput struct {
	config.PluginConfig
	Tag     string `toml:"tag"`
	SleepMs int    `toml:"sleep_ms"`
	log     *scheduleLog
}

func (s *scheduleTestInput) Clone() inputs.Input { return &scheduleTestInput{log: s.log} }
func (s *scheduleTestInput) Name() string        { return scheduleInput }
func (s *scheduleTestInput) Gather(sl *types.SampleList) {
	s.log.add("gather", s.Tag)
	if s.SleepMs > 0 {
		time.Sleep(time.Duration(s.SleepMs) * time.Millisecond)
	}
	sl.PushSample("zz_schedule", "counter", 1)
}
func (s *scheduleTestInput) ProcessWithConfig(sl *types.SampleList, c *config.ConfigType) *types.SampleList {
	s.log.add("forward", s.Tag)
	return s.PluginConfig.ProcessWithConfig(sl, c)
}

const scheduleInterval = time.Second

func startScheduleAgent(t *testing.T, input string) (*Agent, *scheduleLog, string, string) {
	l := &scheduleLog{}
	inputs.InputCreators[scheduleInput] = func() inputs.Input { return &scheduleTestInput{log: l} }
	t.Cleanup(func() { delete(inputs.InputCreators, scheduleInput) })
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "config.toml")
	inPath := filepath.Join(dir, "input."+scheduleInput, "a.toml")
	writeFile(t, mainPath, "[global]\n")
	writeFile(t, inPath, "interval='1s'\n"+input)
	a := startAgent(t, dir, scheduleInput)
	waitFor(t, "first gather", func() bool { _, ok := l.find("gather", "v1"); return ok })
	return a, l, mainPath, inPath
}

// The replacement must gather one interval after the replaced reader did,
// not at once.
func checkContinuesSchedule(t *testing.T, l *scheduleLog) {
	t.Helper()
	first, _ := l.find("gather", "v1")
	waitFor(t, "gather of the replacement", func() bool { _, ok := l.find("gather", "v2"); return ok })
	next, _ := l.find("gather", "v2")
	// Timers may fire a little early relative to the recorded wall time.
	if gap := next.at.Sub(first.at); gap < scheduleInterval-50*time.Millisecond {
		t.Fatalf("replacement gathered %v after the previous gather, interval %v", gap, scheduleInterval)
	}
	for _, e := range l.get() {
		if e.kind == "gather" && e.tag == "v1" && e.at.After(first.at) {
			t.Fatalf("replaced reader gathered again at %v", e.at.Sub(first.at))
		}
	}
}

func TestReplacedInputKeepsSchedule(t *testing.T) {
	a, l, _, inPath := startScheduleAgent(t, "tag='v1'")
	time.Sleep(200 * time.Millisecond)
	writeFile(t, inPath, "interval='1s'\ntag='v2'")
	if err := a.agents[metricsModule].(*MetricsAgent).reloadLocalInputs([]string{scheduleInput}); err != nil {
		t.Fatal(err)
	}
	checkContinuesSchedule(t, l)
}

// A global change that rebuilds an unchanged input, here the hostname that
// Init may expand, keeps its schedule too.
func TestRebuiltInputKeepsSchedule(t *testing.T) {
	a, l, mainPath, _ := startScheduleAgent(t, "tag='v1'")
	before := localReader(a, scheduleInput)
	atomic.StoreUint64(&before.runCounter, 7)
	time.Sleep(200 * time.Millisecond)
	writeFile(t, mainPath, "[global]\nhostname='h2'")
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	after := localReader(a, scheduleInput)
	if after == before {
		t.Fatal("hostname change did not rebuild the input")
	}
	// interval_times counts runs across the rebuild, keeping its phase.
	if got := atomic.LoadUint64(&after.runCounter); got < 7 {
		t.Fatalf("runCounter=%d, want 7 carried over", got)
	}
	// The rebuilt reader reads the same files: its first gather is the
	// second one in the log, one interval after the first.
	waitFor(t, "gather of the rebuilt reader", func() bool { return len(gathers(l)) >= 2 })
	g := gathers(l)
	if gap := g[1].Sub(g[0]); gap < scheduleInterval-50*time.Millisecond {
		t.Fatalf("rebuilt reader gathered %v after the previous gather, interval %v", gap, scheduleInterval)
	}
}

func gathers(l *scheduleLog) []time.Time {
	var at []time.Time
	for _, e := range l.get() {
		if e.kind == "gather" {
			at = append(at, e.at)
		}
	}
	return at
}

// The HTTP provider starts a changed input before it stops the running
// reader, which the new reader continues.
func TestReplacementStartedBeforeStopKeepsSchedule(t *testing.T) {
	a, l, _, _ := startScheduleAgent(t, "tag='v1'")
	ma := a.agents[metricsModule].(*MetricsAgent)
	name := "local." + scheduleInput
	old := localReader(a, scheduleInput)
	atomic.StoreUint64(&old.runCounter, 7)
	in := &scheduleTestInput{log: l, Tag: "v2"}
	in.Interval = config.Duration(scheduleInterval)
	r := ma.startReader(name, "v2", in, nil)
	ma.DeregisterInput(name, "default")
	if got := atomic.LoadUint64(&r.runCounter); got < 7 {
		t.Fatalf("runCounter=%d, want 7 carried over", got)
	}
	checkContinuesSchedule(t, l)
}

// The replacement's first gather comes after the replaced reader's gather in
// progress has forwarded its samples.
func TestReplacementWaitsForInFlightGather(t *testing.T) {
	a, l, _, inPath := startScheduleAgent(t, "tag='v1'\nsleep_ms=600")
	time.Sleep(100 * time.Millisecond) // the v1 gather is in progress
	writeFile(t, inPath, "interval='1s'\ntag='v2'")
	if err := a.agents[metricsModule].(*MetricsAgent).reloadLocalInputs([]string{scheduleInput}); err != nil {
		t.Fatal(err)
	}
	checkContinuesSchedule(t, l)
	fwd, ok := l.find("forward", "v1")
	next, _ := l.find("gather", "v2")
	if !ok || next.at.Before(fwd.at) {
		t.Fatalf("replacement gathered before the in-flight gather forwarded: %+v", l.get())
	}
}

// A reload that replaces the metrics agent, for example to change
// global.providers, hands the schedules over.
func TestReplacedAgentHandsOverSchedules(t *testing.T) {
	a, l, _, _ := startScheduleAgent(t, "tag='v1'")
	ma := a.agents[metricsModule].(*MetricsAgent)
	old := localReader(a, scheduleInput)
	atomic.StoreUint64(&old.runCounter, 7)
	ma.DeregisterInput("local."+scheduleInput, "")
	next := &MetricsAgent{InputReaders: NewReaders()}
	next.inheritSchedules(ma)
	in := &scheduleTestInput{log: l, Tag: "v2"}
	in.Interval = config.Duration(scheduleInterval)
	r := next.startReader("local."+scheduleInput, "default", in, nil)
	t.Cleanup(func() {
		next.DeregisterInput("local."+scheduleInput, "")
		next.WaitStopped(5 * time.Second)
	})
	if got := atomic.LoadUint64(&r.runCounter); got < 7 {
		t.Fatalf("runCounter=%d, want 7 carried over", got)
	}
	checkContinuesSchedule(t, l)
}
