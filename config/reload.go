package config

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"flashcat.cloud/categraf/pkg/cfg"
	"flashcat.cloud/categraf/pkg/logx"
)

var reloadMu sync.Mutex

// Log senders can still be draining while a replacement connects. Keep
// their identity stable until the entire change commits or rolls back.
var logHost struct {
	sync.RWMutex
	previous *string
}

// Serialize the two transitions with hostname reads, never with pipeline I/O.
func setPreviousLogHost(name *string) {
	logHost.Lock()
	logHost.previous = name
	logHost.Unlock()
}

func LogHostname() string {
	logHost.RLock()
	defer logHost.RUnlock()
	if logHost.previous != nil {
		return *logHost.previous
	}
	return Config.Load().GetHostname()
}

type ReloadStats struct {
	Success, Failure, LastSuccess, Degraded int64
}

var stats atomic.Pointer[ReloadStats]

func ReloadMetrics() ReloadStats {
	if s := stats.Load(); s != nil {
		return *s
	}
	return ReloadStats{}
}

const WatchSource = "file_watch"

var ErrFileRead = errors.New("failed to read configuration")

// The watcher schedules I/O retries outside the reload locks. Only the
// final failed read counts against the reload failure counter.
func WatchReadFailed(keys []string) {
	reloadMu.Lock()
	defer reloadMu.Unlock()
	recordReload(WatchSource, keys, nil, ErrFileRead, ReloadMetrics().Degraded)
}

func recordReload(source string, changed, deferred []string, err error, degraded int64) {
	s := ReloadMetrics()
	s.Degraded = degraded
	level, result, reason := slog.LevelInfo, "success", "-"
	if err != nil {
		level, result, reason = slog.LevelError, "failure", err.Error()
		s.Failure++
	} else {
		s.Success++
		s.LastSuccess = time.Now().Unix()
	}
	stats.Store(&s)
	logx.Logger().Log(context.Background(), level, "config reload", "source", source, "result", result, "reason", reason, "changed", changed, "deferred", deferred, "degraded", s.Degraded)
}

// ReloadInputs audits a local-only batch without reading or publishing the
// main configuration. It cannot recover a degraded module from a full reload.
func ReloadInputs(names []string, apply func() error) error {
	reloadMu.Lock()
	defer reloadMu.Unlock()
	err := apply()
	if !errors.Is(err, ErrFileRead) {
		recordReload(WatchSource, names, nil, err, ReloadMetrics().Degraded)
	}
	return err
}

// Reload prepares the change while readers still see the last good snapshot.
// Only the returned apply function runs with the new snapshot installed.
func Reload(source string, prepare func(previous, target *ConfigType) (apply func() error, err error)) (err error) {
	reloadMu.Lock()
	defer reloadMu.Unlock()
	hostIPMu.Lock()
	defer hostIPMu.Unlock()
	var changed, deferred []string
	degraded := ReloadMetrics().Degraded
	defer func() {
		if source != WatchSource || !errors.Is(err, ErrFileRead) {
			recordReload(source, changed, deferred, err, degraded)
		}
	}()

	old := Config.Load()
	candidate, err := startup.readMain(source == WatchSource)
	if err != nil {
		var pathErr *fs.PathError
		if errors.Is(err, ErrFileRead) || errors.As(err, &pathErr) {
			return ErrFileRead
		}
		if errors.Is(err, cfg.ErrEmptyMain) {
			return cfg.ErrEmptyMain
		}
		// Parser diagnostics can quote credentials.
		return errors.New("cannot read or decode main configuration")
	}
	// The running writer queues keep their startup storage settings. Report
	// a change to them as deferred, and validate the rest of the candidate
	// against the pinned values.
	p := &candidate.WriterOpt.Persist
	pinned := old.WriterOpt.Persist
	enabledInFile := p.Enable
	if p.Enable != pinned.Enable {
		deferred = append(deferred, "writer_opt.persist.enable")
		p.Enable = pinned.Enable
	}
	if p.Enable && strings.TrimSpace(p.DataDir) == "" {
		p.DataDir = DefaultPersistDataDir
	}
	if p.DataDir != pinned.DataDir {
		deferred = append(deferred, "writer_opt.persist.data_dir")
		p.DataDir = pinned.DataDir
	}
	changed = append(changed, deferred...)
	if len(deferred) > 0 {
		logx.Warnf("%v 需重启生效", deferred)
	}
	validation := candidate.validate()
	if validation == nil {
		validation = candidate.checkPersistLimits(enabledInFile)
	}
	fields := changedFields(old, candidate)
	changed = append(changed, fields...)
	if validation != nil {
		return validation
	}
	if !candidate.hasModule() {
		return errors.New("no enabled agent modules")
	}
	// Start from the live snapshot so the command-line settings carry over,
	// then publish every file-backed section of the candidate. Only the pinned
	// persist settings above keep their startup values; they are in deferred.
	next := *old
	next.Writers, next.WriterOpt = candidate.Writers, candidate.WriterOpt
	next.Heartbeat, next.Logs = candidate.Heartbeat, candidate.Logs
	next.Global = candidate.Global
	next.HTTP = candidate.HTTP
	next.Log = candidate.Log
	next.Ibex = candidate.Ibex
	next.Prometheus = candidate.Prometheus
	next.HTTPProviderConfig = candidate.HTTPProviderConfig
	if !next.hasModule() {
		return errors.New("no enabled agent modules")
	}
	if err := next.validateProviders(); err != nil {
		return err
	}
	family, err := NetworkFamilyOf(next.Global)
	if err != nil {
		return errors.New("invalid global.ip_family or global.network_overrides")
	}
	// These fields are applied by this reload when it succeeds; none of them
	// is deferred to a restart.
	for _, key := range fields {
		switch key {
		case "ibex.enable", "ibex.servers", "http.address", "writers.url", "writers", "heartbeat.url", "http_provider.remote_url", "global.providers":
			logx.Warn("config reload high impact", "field", key)
		}
	}
	familyChanged := PluginFamilyChanged(old, &next) || slices.ContainsFunc(NetworkModules, func(name string) bool {
		return ModuleFamilyChanged(old, &next, name)
	})
	// Probe before preparation so components that expand $ip, such as the
	// HTTP push entry, bind with the IP that becomes active with next.
	ip, probed := "", false
	if familyChanged || !reflect.DeepEqual(old.Writers, next.Writers) {
		if ip, probed = probeHostIP(&next, family); probed {
			candidateIP.Store(&hostIPCandidate{c: &next, ip: ip})
			defer candidateIP.Store(nil)
		}
	}
	apply, err := prepare(old, &next)
	if err != nil {
		var reason *PrepareError
		if errors.As(err, &reason) {
			return reason
		}
		return errors.New("module preparation failed, previous configuration retained")
	}
	if old.Logs.Enabled() && HostInfo != nil {
		host := old.GetHostname()
		setPreviousLogHost(&host)
		defer setPreviousLogHost(nil)
	}
	oldFamily := networkFamily.Load()
	networkFamily.Store(family.s)
	restoreIP := func() {}
	if probed {
		restoreIP = setHostIP(ip)
	}
	Config.Store(&next)
	if familyChanged {
		refreshFamilyTransports()
	}
	if err := apply(); err != nil {
		networkFamily.Store(oldFamily)
		Config.Store(old)
		if familyChanged {
			refreshFamilyTransports()
		}
		restoreIP()
		restore, restoreErr := prepare(&next, old)
		if restoreErr != nil || restore() != nil {
			degraded = 1
			return errors.New("apply and recovery failed, 当前配置未完全生效")
		}
		return errors.New("module apply failed, previous configuration restored")
	}
	degraded = 0
	if familyChanged {
		LogNetworkFamilies()
	}
	return nil
}

// PrepareError is a preparation failure whose message contains only
// configuration names and is safe for the reload audit log.
type PrepareError struct{ Reason string }

func (e *PrepareError) Error() string { return e.Reason }

func (c *ConfigType) hasModule() bool {
	return len(c.Global.Providers) > 0 || c.Logs.Enabled() || c.Ibex != nil && c.Ibex.Enable || c.Prometheus != nil && c.Prometheus.Enable
}

// Traverse the schema, never user-provided map keys, URLs or array contents.
// A change to any writer's field is reported once under writers.<field>.
func changedFields(a, b *ConfigType) []string {
	var keys []string
	var walk func(string, reflect.Value, reflect.Value)
	walk = func(prefix string, x, y reflect.Value) {
		if reflect.DeepEqual(x.Interface(), y.Interface()) {
			return
		}
		if x.Kind() == reflect.Pointer && x.Type().Elem().Kind() == reflect.Struct {
			if x.IsNil() {
				x = reflect.New(x.Type().Elem())
			}
			if y.IsNil() {
				y = reflect.New(y.Type().Elem())
			}
			x, y = x.Elem(), y.Elem()
		}
		if prefix == "writers" && x.Kind() == reflect.Slice && x.Len() == y.Len() {
			for i := 0; i < x.Len(); i++ {
				walk(prefix, x.Index(i), y.Index(i))
			}
			return
		}
		if x.Kind() != reflect.Struct {
			keys = append(keys, prefix)
			return
		}
		for i := 0; i < x.NumField(); i++ {
			f := x.Type().Field(i)
			if !f.IsExported() {
				continue
			}
			tag := f.Tag.Get("toml")
			if tag == "-" {
				continue
			}
			if tag == "" && f.Anonymous {
				if f.Type.Kind() == reflect.Struct {
					walk(prefix, x.Field(i), y.Field(i))
				}
				continue
			}
			if tag == "" {
				tag = strings.ToLower(f.Name)
			}
			if prefix != "" {
				tag = prefix + "." + tag
			}
			walk(tag, x.Field(i), y.Field(i))
		}
	}
	walk("", reflect.ValueOf(*a), reflect.ValueOf(*b))
	slices.Sort(keys)
	return slices.Compact(keys)
}

// checkPersistLimits keeps reload consistent with startup, which validates
// the persist limits only when writer_opt.persist.enable is set. They are
// errors when persistence runs now or will run after the next restart because
// the file enables it; otherwise, as at startup, they are ignored with a
// warning. Test mode never opens the queues, so it only warns.
func (c *ConfigType) checkPersistLimits(enabledInFile bool) error {
	strict := (enabledInFile || c.WriterOpt.Persist.Enable) && !c.TestMode
	if p := c.WriterOpt.Persist; strict && !p.Enable {
		// Validate what the next restart will use.
		p.Enable = true
		if err := p.normalize(); err != nil {
			return errors.New("invalid writer_opt.persist limits")
		}
	}
	var bad []string
	if limit := c.WriterOpt.Persist.MaxDiskUsagePerWriter; strings.TrimSpace(limit) != "" {
		if _, err := ParseByteSize(limit); err != nil {
			bad = append(bad, "writer_opt.persist.max_disk_usage_per_writer")
		}
	}
	for _, w := range c.Writers {
		if w.PersistMaxDiskUsage != "" {
			if _, err := ParseByteSize(w.PersistMaxDiskUsage); err != nil {
				bad = append(bad, "writers.persist_max_disk_usage")
				break
			}
		}
	}
	if len(bad) == 0 {
		return nil
	}
	if strict {
		return errors.New("invalid " + bad[0])
	}
	logx.Warnf("ignoring invalid %s: writer_opt.persist is disabled", strings.Join(bad, ", "))
	return nil
}
