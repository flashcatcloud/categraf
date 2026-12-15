package agent

import (
	"bytes"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/toolkits/pkg/file"

	"flashcat.cloud/categraf/config"
)

// watchSource is the reload trigger reported for file changes.
const watchSource = "file_watch"

// Saving one file emits several events (truncate, write, an editor's rename),
// and distribution tools write several files in a row. Reload once after the
// directory has been quiet, but no later than watchMaxDelay after the first
// event so continuous writes cannot postpone it indefinitely.
var (
	watchQuiet    = 2 * time.Second
	watchMaxDelay = 10 * time.Second
)

const inputDirPrefix = "input."

type configWatcher struct {
	w               *fsnotify.Watcher
	dir             string
	done            chan struct{}
	dirs            chan dirChange
	quiet, maxDelay time.Duration
}

type dirChange struct {
	path  string
	added bool
}

// syncWatch starts or stops file watching to match the current snapshot.
// Callers hold a.mu.
func (a *Agent) syncWatch() {
	c := config.Config.Load()
	want := a.running && c.Global.WatchConfigs
	switch {
	case want && a.watch == nil:
		cw, err := newConfigWatcher(c.ConfigDir)
		if err != nil {
			log.Printf("E! config file watch unavailable: %v", err)
			return
		}
		a.watch = cw
		go cw.run(func() { a.reloadFromWatch(cw) })
		log.Printf("I! config file watch enabled dir=%s", cw.dir)
	case !want && a.watch != nil:
		a.watch.stop()
		a.watch = nil
		log.Println("I! config file watch disabled")
	}
}

var errIncomplete = errors.New("configuration file incomplete")

// reloadFromWatch reloads for cw only while it is still the active watcher:
// an explicit reload may have stopped it while this call waited for the lock.
// A file-triggered reload never starts or stops watching, so a truncated file
// cannot switch it off; the switch follows restarts and explicit reloads.
func (a *Agent) reloadFromWatch(cw *configWatcher) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.running || a.watch != cw {
		return
	}
	if a.reloadLocked(watchSource, true) == nil && !config.Config.Load().Global.WatchConfigs {
		log.Println("W! config file watch stays on until the next explicit reload or restart")
	}
}

// prepareWatchedMetrics also rejects files caught in the middle of a write, which an
// explicit trigger would apply as they are: an empty main configuration, or a
// running local input whose files no longer decode. The previous inputs and
// the watcher keep running, and finishing the write triggers another reload.
func (a *Agent) prepareWatchedMetrics(old, next *config.ConfigType) (preparedMetrics, error) {
	main, err := os.ReadFile(filepath.Join(next.ConfigDir, "config.toml"))
	if err != nil || len(bytes.TrimSpace(main)) == 0 {
		log.Println("W! config file watch: config.toml is empty")
		return preparedMetrics{}, errIncomplete
	}
	prepared, err := a.prepareMetrics(old, next)
	if err != nil {
		return preparedMetrics{}, err
	}
	running, _ := a.agents[metricsModule].(*MetricsAgent)
	if bad := prepared.agent.undecodable(running, prepared.inputs); len(bad) > 0 {
		log.Printf("W! config file watch: cannot decode running inputs %v", bad)
		if prepared.agent != running {
			_ = prepared.agent.Stop()
		}
		return preparedMetrics{}, errIncomplete
	}
	return prepared, nil
}

func newConfigWatcher(dir string) (*configWatcher, error) {
	dir = filepath.Clean(dir)
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	if err := w.Add(dir); err != nil {
		_ = w.Close()
		return nil, err
	}
	names, err := file.DirsUnder(dir)
	if err != nil {
		_ = w.Close()
		return nil, err
	}
	var initial []string
	for _, name := range names {
		if strings.HasPrefix(name, inputDirPrefix) {
			initial = append(initial, filepath.Join(dir, name))
		}
	}
	cw := &configWatcher{w: w, dir: dir, done: make(chan struct{}), dirs: make(chan dirChange, 1024), quiet: watchQuiet, maxDelay: watchMaxDelay}
	go cw.trackDirs(initial)
	return cw, nil
}

// trackDirs adds and removes directory watches away from the event loop. On
// Windows, Add and Remove wait for the backend, which can be blocked sending
// events until the event loop reads them.
func (cw *configWatcher) trackDirs(initial []string) {
	add := func(path string) {
		if err := cw.w.Add(path); err != nil {
			log.Printf("W! config file watch skipped %s: %v", filepath.Base(path), err)
		}
	}
	for _, path := range initial {
		add(path)
	}
	for {
		select {
		case <-cw.done:
			return
		case c := <-cw.dirs:
			if c.added {
				add(c.path)
			} else {
				_ = cw.w.Remove(c.path)
			}
		}
	}
}

func (cw *configWatcher) queueDir(c dirChange) {
	select {
	case cw.dirs <- c:
	default:
		log.Printf("W! config file watch: too many directory changes, %s not tracked", filepath.Base(c.path))
	}
}

// stop must not wait for run, which may be blocked waiting for the agent lock
// that the caller holds.
func (cw *configWatcher) stop() {
	close(cw.done)
	_ = cw.w.Close()
}

func (cw *configWatcher) run(reload func()) {
	// Since Go 1.23 Stop and Reset discard a pending tick, so no drain is needed.
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	var first time.Time
	pending := false
	schedule := func() {
		now := time.Now()
		if !pending {
			first, pending = now, true
		}
		timer.Reset(min(cw.quiet, first.Add(cw.maxDelay).Sub(now)))
	}
	for {
		select {
		case <-cw.done:
			return
		case err, ok := <-cw.w.Errors:
			if !ok {
				return
			}
			log.Printf("W! config file watch: %v", err)
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				schedule()
			}
		case ev, ok := <-cw.w.Events:
			if !ok {
				return
			}
			if cw.relevant(ev) {
				schedule()
			}
		case <-timer.C:
			pending = false
			select {
			case <-cw.done:
				return
			default:
			}
			reload()
		}
	}
}

// relevant reports whether ev touches a file the main configuration or a local
// input reads. It also tracks input directories as they appear and disappear.
func (cw *configWatcher) relevant(ev fsnotify.Event) bool {
	if ev.Op == fsnotify.Chmod {
		return false
	}
	name := filepath.Clean(ev.Name)
	parent, base := filepath.Dir(name), filepath.Base(name)
	if parent == cw.dir && strings.HasPrefix(base, inputDirPrefix) {
		switch {
		case ev.Has(fsnotify.Create):
			if fi, err := os.Stat(name); err == nil && fi.IsDir() {
				cw.queueDir(dirChange{name, true})
			}
		case ev.Has(fsnotify.Rename):
			// A moved directory keeps its watch and would report its old path.
			cw.queueDir(dirChange{name, false})
		}
		return true
	}
	if parent != cw.dir && (filepath.Dir(parent) != cw.dir || !strings.HasPrefix(filepath.Base(parent), inputDirPrefix)) {
		return false
	}
	return configFile(base)
}

// configFile matches the files the loaders read. Hidden files are editor swap
// files or temporary files that are renamed into place afterwards, except
// "..data", the symlink Kubernetes swaps to update a mounted ConfigMap.
func configFile(base string) bool {
	if base == "..data" {
		return true
	}
	if strings.HasPrefix(base, ".") {
		return false
	}
	switch filepath.Ext(base) {
	case ".toml", ".json", ".yaml", ".yml":
		return true
	}
	return false
}
