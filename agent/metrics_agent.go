package agent

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/pkg/cfg"
	"flashcat.cloud/categraf/types"

	// auto registry
	_ "flashcat.cloud/categraf/inputs/aliyun"
	_ "flashcat.cloud/categraf/inputs/apache"
	_ "flashcat.cloud/categraf/inputs/appdynamics"
	_ "flashcat.cloud/categraf/inputs/arp_packet"
	_ "flashcat.cloud/categraf/inputs/bind"
	_ "flashcat.cloud/categraf/inputs/cadvisor"
	_ "flashcat.cloud/categraf/inputs/chrony"
	_ "flashcat.cloud/categraf/inputs/clickhouse"
	_ "flashcat.cloud/categraf/inputs/cloudwatch"
	_ "flashcat.cloud/categraf/inputs/conntrack"
	_ "flashcat.cloud/categraf/inputs/consul"
	_ "flashcat.cloud/categraf/inputs/cpu"
	_ "flashcat.cloud/categraf/inputs/dcgm"
	_ "flashcat.cloud/categraf/inputs/disk"
	_ "flashcat.cloud/categraf/inputs/diskio"
	_ "flashcat.cloud/categraf/inputs/dmesg"
	_ "flashcat.cloud/categraf/inputs/dns_query"
	_ "flashcat.cloud/categraf/inputs/docker"
	_ "flashcat.cloud/categraf/inputs/elasticsearch"
	_ "flashcat.cloud/categraf/inputs/emc_unity"
	_ "flashcat.cloud/categraf/inputs/ethtool"
	_ "flashcat.cloud/categraf/inputs/exec"
	_ "flashcat.cloud/categraf/inputs/filecount"
	_ "flashcat.cloud/categraf/inputs/gnmi"
	_ "flashcat.cloud/categraf/inputs/googlecloud"
	_ "flashcat.cloud/categraf/inputs/greenplum"
	_ "flashcat.cloud/categraf/inputs/hadoop"
	_ "flashcat.cloud/categraf/inputs/haproxy"
	_ "flashcat.cloud/categraf/inputs/http_response"
	_ "flashcat.cloud/categraf/inputs/huatuo"
	_ "flashcat.cloud/categraf/inputs/hy_smi"
	_ "flashcat.cloud/categraf/inputs/influxdb"
	_ "flashcat.cloud/categraf/inputs/ipmi"
	_ "flashcat.cloud/categraf/inputs/iptables"
	_ "flashcat.cloud/categraf/inputs/ipvs"
	_ "flashcat.cloud/categraf/inputs/jenkins"
	_ "flashcat.cloud/categraf/inputs/jolokia_agent"
	_ "flashcat.cloud/categraf/inputs/jolokia_proxy"
	_ "flashcat.cloud/categraf/inputs/json_exporter"
	_ "flashcat.cloud/categraf/inputs/kafka"
	_ "flashcat.cloud/categraf/inputs/keepalived"
	_ "flashcat.cloud/categraf/inputs/kernel"
	_ "flashcat.cloud/categraf/inputs/kernel_vmstat"
	_ "flashcat.cloud/categraf/inputs/kubernetes"
	_ "flashcat.cloud/categraf/inputs/ldap"
	_ "flashcat.cloud/categraf/inputs/linux_sysctl_fs"
	_ "flashcat.cloud/categraf/inputs/logstash"
	_ "flashcat.cloud/categraf/inputs/mem"
	_ "flashcat.cloud/categraf/inputs/modbus"
	_ "flashcat.cloud/categraf/inputs/mongodb"
	_ "flashcat.cloud/categraf/inputs/mtail"
	_ "flashcat.cloud/categraf/inputs/mysql"
	_ "flashcat.cloud/categraf/inputs/nats"
	_ "flashcat.cloud/categraf/inputs/net"
	_ "flashcat.cloud/categraf/inputs/net_response"
	_ "flashcat.cloud/categraf/inputs/netstat"
	_ "flashcat.cloud/categraf/inputs/netstat_filter"
	_ "flashcat.cloud/categraf/inputs/nfsclient"
	_ "flashcat.cloud/categraf/inputs/nginx"
	_ "flashcat.cloud/categraf/inputs/nginx_upstream_check"
	_ "flashcat.cloud/categraf/inputs/node_exporter"
	_ "flashcat.cloud/categraf/inputs/nsq"
	_ "flashcat.cloud/categraf/inputs/ntp"
	_ "flashcat.cloud/categraf/inputs/nvidia_smi"
	_ "flashcat.cloud/categraf/inputs/oracle"
	_ "flashcat.cloud/categraf/inputs/phpfpm"
	_ "flashcat.cloud/categraf/inputs/ping"
	_ "flashcat.cloud/categraf/inputs/postgresql"
	_ "flashcat.cloud/categraf/inputs/processes"
	_ "flashcat.cloud/categraf/inputs/procstat"
	_ "flashcat.cloud/categraf/inputs/prometheus"
	_ "flashcat.cloud/categraf/inputs/rabbitmq"
	_ "flashcat.cloud/categraf/inputs/redfish"
	_ "flashcat.cloud/categraf/inputs/redis"
	_ "flashcat.cloud/categraf/inputs/redis_sentinel"
	_ "flashcat.cloud/categraf/inputs/rocketmq_offset"
	_ "flashcat.cloud/categraf/inputs/self_metrics"
	_ "flashcat.cloud/categraf/inputs/smart"
	_ "flashcat.cloud/categraf/inputs/snmp"
	_ "flashcat.cloud/categraf/inputs/snmp_trap"
	_ "flashcat.cloud/categraf/inputs/snmp_zabbix"
	_ "flashcat.cloud/categraf/inputs/sockstat"
	_ "flashcat.cloud/categraf/inputs/sqlserver"
	_ "flashcat.cloud/categraf/inputs/supervisor"
	_ "flashcat.cloud/categraf/inputs/switch_legacy"
	_ "flashcat.cloud/categraf/inputs/system"
	_ "flashcat.cloud/categraf/inputs/systemd"
	_ "flashcat.cloud/categraf/inputs/tengine"
	_ "flashcat.cloud/categraf/inputs/tomcat"
	_ "flashcat.cloud/categraf/inputs/traffic_server"
	_ "flashcat.cloud/categraf/inputs/vsphere"
	_ "flashcat.cloud/categraf/inputs/whois"
	_ "flashcat.cloud/categraf/inputs/x509_cert"
	_ "flashcat.cloud/categraf/inputs/xskyapi"
	_ "flashcat.cloud/categraf/inputs/zookeeper"
)

type MetricsAgent struct {
	InputFilters   map[string]struct{}
	InputReaders   *Readers
	InputProviders []inputs.Provider

	// readers that were told to stop and may still be gathering, for
	// WaitStopped. Entries are removed once the reader has exited, so readers
	// stopped by an earlier Reload are still waited for at shutdown.
	stoppedMu sync.Mutex
	stopped   map[*InputReader]string

	// schedules keeps, per input name, the gather schedule of the readers
	// stopped last, so that a replacement continues it. Guarded by stoppedMu.
	schedules map[string]readerSchedule
}

type readerSchedule struct {
	lastStart  int64
	runCounter uint64
}

type Readers struct {
	lock   *sync.RWMutex
	record map[string]map[string]*InputReader
}

func NewReaders() *Readers {
	return &Readers{
		lock:   new(sync.RWMutex),
		record: make(map[string]map[string]*InputReader),
	}
}

func (r *Readers) Add(name string, sum string, reader *InputReader) {
	r.lock.Lock()
	defer r.lock.Unlock()
	if _, ok := r.record[name]; !ok {
		r.record[name] = make(map[string]*InputReader)
	}
	r.record[name][sum] = reader
}

func (r *Readers) Del(name string, sum string) {
	r.lock.Lock()
	defer r.lock.Unlock()
	if len(sum) == 0 {
		delete(r.record, name)
		return
	}
	if _, ok := r.record[name]; ok {
		delete(r.record[name], sum)
	}
}

func (r *Readers) GetInput(name string) (map[string]*InputReader, bool) {
	r.lock.RLock()
	defer r.lock.RUnlock()
	m, has := r.record[name]
	return maps.Clone(m), has
}

func (r *Readers) Iter() map[string]map[string]*InputReader {
	r.lock.RLock()
	defer r.lock.RUnlock()
	snapshot := make(map[string]map[string]*InputReader, len(r.record))
	for name, readers := range r.record {
		snapshot[name] = maps.Clone(readers)
	}
	return snapshot
}

func NewMetricsAgent() AgentModule {
	ma, err := newMetricsAgent(config.Config.Load())
	if err != nil {
		log.Println("E! failed to initialize input providers")
		return nil
	}
	return ma
}

func newMetricsAgent(c *config.ConfigType) (*MetricsAgent, error) {
	if len(c.Global.Providers) == 0 {
		return nil, errors.New("no input providers")
	}
	agent := &MetricsAgent{
		InputFilters: parseFilter(c.InputFilters),
		InputReaders: NewReaders(),
	}

	provider, err := inputs.NewProvider(c, agent)
	if err != nil {
		return nil, err
	}
	agent.InputProviders = provider
	return agent, nil
}

func (ma *MetricsAgent) FilterPass(inputKey string) bool {
	if len(ma.InputFilters) > 0 {
		// do filter
		if _, has := ma.InputFilters[inputKey]; !has {
			return false
		}
	}
	return true
}

type inputConfig struct {
	name       string
	files      []cfg.ConfigWithFormat
	skip       bool
	readFailed bool
	local      inputs.Provider
	staged     inputs.Input
	disabled   bool
}

// Collect the initial inputs without registering readers or starting pollers.
// Only process startup tolerates an unavailable provider and retries by polling.
func (ma *MetricsAgent) readProvider(p inputs.Provider, snapshot *config.ConfigType, startup bool) ([]inputConfig, error) {
	if _, err := p.LoadConfig(snapshot); err != nil {
		if !startup {
			return nil, err
		}
		log.Println("E! failed to load input provider configuration")
	}
	names, err := p.GetInputs()
	if err != nil {
		return nil, err
	}
	var configs []inputConfig
	for _, name := range names {
		_, inputKey := inputs.ParseInputName(name)
		if !ma.FilterPass(inputKey) {
			continue
		}
		c := inputConfig{name: inputs.FormatInputName(p.Name(), name)}
		if p.Name() == "local" {
			c.local = p
		}
		c.files, err = p.GetInputConfig(name)
		if err != nil {
			log.Printf("E! failed to read %s, skipping new plugin configuration", c.name)
			c.skip = true
			c.readFailed = p.Name() == "local"
		}
		configs = append(configs, c)
	}
	return configs, nil
}

func (ma *MetricsAgent) Start() error {
	snapshot := config.Config.Load()
	for _, p := range ma.InputProviders {
		configs, err := ma.readProvider(p, snapshot, true)
		if err != nil {
			return err
		}
		for _, c := range configs {
			if !c.skip {
				ma.RegisterInput(c.name, c.files)
			}
		}
		p.StartReloader()
	}
	return nil
}

func (ma *MetricsAgent) Stop() error {
	for idx := range ma.InputProviders {
		ma.InputProviders[idx].StopReloader()
	}
	for name, inputs := range ma.InputReaders.Iter() {
		for sum, r := range inputs {
			r.Stop()
			ma.InputReaders.Del(name, sum)
			ma.trackStopped(r, name, name+"/"+sum)
		}
	}
	return nil
}

// A provider switch prepares every source. Otherwise only rescan local
// files and leave HTTP polling and its version cache untouched; with changed
// address-family settings, the inputs of remote providers are read from
// their cache for the strict check.
func (ma *MetricsAgent) prepareInputs(next *config.ConfigType, replacing, family bool) ([]inputConfig, error) {
	var configs []inputConfig
	for _, p := range ma.InputProviders {
		var group []inputConfig
		var err error
		switch {
		case replacing || p.Name() == "local":
			group, err = ma.readProvider(p, next, false)
		case family:
			group, err = ma.cachedInputs(p)
		}
		if err != nil {
			return nil, err
		}
		if family && p.Name() == "local" {
			// Family validation sets policies on the decoded input. Decode
			// the last good files again instead of mutating a running reader.
			for i, c := range group {
				if !c.skip {
					_, key := inputs.ParseInputName(c.name)
					creator := inputs.InputCreators[key]
					if creator == nil {
						continue
					}
					if _, err := p.LoadInputConfig(c.files, creator()); err == nil {
						continue
					}
					log.Printf("E! failed to decode %s, checking last good configuration", c.name)
					group[i].skip = true
				}
				readers, _ := ma.InputReaders.GetInput(c.name)
				if r := readers["default"]; r != nil {
					group[i].files, group[i].skip = r.localFiles, false
				}
			}
		}
		configs = append(configs, group...)
	}
	return configs, nil
}

// cachedInputs lists the inputs a provider currently serves without
// requesting its source.
func (ma *MetricsAgent) cachedInputs(p inputs.Provider) ([]inputConfig, error) {
	names, err := p.GetInputs()
	if err != nil {
		return nil, err
	}
	var configs []inputConfig
	for _, name := range names {
		if _, inputKey := inputs.ParseInputName(name); !ma.FilterPass(inputKey) {
			continue
		}
		files, err := p.GetInputConfig(name)
		if err != nil {
			return nil, err
		}
		configs = append(configs, inputConfig{name: inputs.FormatInputName(p.Name(), name), files: files})
	}
	return configs, nil
}

// checkFamily rejects address-family settings that would stop an input
// accepted under the active settings, such as a fixed global.ip_family for a
// plugin that cannot apply it in strict mode.
func (ma *MetricsAgent) checkFamily(configs []inputConfig, next *config.ConfigType) error {
	candidate, err := config.NetworkFamilyOf(next.Global)
	if err != nil {
		return err
	}
	current := config.CurrentNetworkFamily()
	var rejected []string
	for _, c := range configs {
		if c.skip {
			continue
		}
		typ, key := inputs.ParseInputName(c.name)
		creator, ok := inputs.InputCreators[key]
		if !ok {
			continue
		}
		for _, p := range ma.InputProviders {
			if p.Name() != typ {
				continue
			}
			decoded, err := p.LoadInputConfig(c.files, creator())
			if err != nil {
				continue
			}
			readers, _ := ma.InputReaders.GetInput(c.name)
			for sum, in := range decoded {
				if inputs.RejectsFamilyChange(c.name, in, current, candidate, readers[sum] != nil) {
					rejected = append(rejected, c.name)
					break
				}
			}
		}
	}
	if len(rejected) > 0 {
		slices.Sort(rejected)
		return &config.PrepareError{Reason: "global.ip_family settings rejected by inputs " + strings.Join(slices.Compact(rejected), ", ")}
	}
	return nil
}

// Some plugins can only detect an incompatible target during Init. Stage
// these replacements under the candidate policy before retiring any reader.
// A broken edit may fall back to the last good files, but a running reader
// must never be left behind on the old family after a strict switch.
func (ma *MetricsAgent) stageFamilyInputs(configs []inputConfig) error {
	for i := range configs {
		c := &configs[i]
		if c.local == nil || c.skip {
			continue
		}
		readers, _ := ma.InputReaders.GetInput(c.name)
		old := readers["default"]
		if old == nil {
			continue
		}
		if inputs.IsExclusive(old.input) {
			continue
		}
		_, key := inputs.ParseInputName(c.name)
		prepare := func(files []cfg.ConfigWithFormat) (inputs.Input, error) {
			decoded, err := c.local.LoadInputConfig(files, inputs.InputCreators[key]())
			if err != nil {
				return nil, err
			}
			in := decoded["default"]
			return in, prepareInput(c.name, "default", in, false)
		}
		in, err := prepare(c.files)
		if errors.Is(err, types.ErrInstancesEmpty) {
			// An intentionally emptied input is removed by applyInputs.
			c.disabled = true
			continue
		}
		if err != nil && inputChecksum(c.files) != old.checksum {
			log.Printf("W! failed to initialize %s, retrying last good configuration", c.name)
			c.files = old.localFiles
			in, err = prepare(c.files)
		}
		if err != nil {
			for _, pending := range configs[:i] {
				inputs.MayDrop(pending.staged)
			}
			return fmt.Errorf("failed to apply strict ip_family to %s", c.name)
		}
		c.staged = in
	}
	return nil
}

func (ma *MetricsAgent) applyInputs(configs []inputConfig, replacing, intervalChanged, family bool) {
	if !replacing {
		if family {
			// Pause polling so the cache read below matches the inputs it replaces.
			for _, p := range ma.InputProviders {
				if p.Name() != "local" {
					p.StopReloader()
					cached, err := ma.cachedInputs(p)
					if err != nil {
						log.Println("E! failed to read the inputs of provider:", p.Name())
						continue
					}
					configs = slices.DeleteFunc(configs, func(c inputConfig) bool {
						provider, _ := inputs.ParseInputName(c.name)
						return provider == p.Name()
					})
					configs = append(configs, cached...)
				}
			}
		}
		keep := make(map[string]bool)
		for _, c := range configs {
			if c.local != nil || c.skip {
				keep[c.name] = true
			}
		}
		for name := range ma.InputReaders.Iter() {
			if keep[name] {
				continue
			}
			if provider, _ := inputs.ParseInputName(name); provider == "local" || family {
				ma.DeregisterInput(name, "")
			}
		}
	}
	for _, c := range configs {
		if c.skip {
			continue
		}
		if c.disabled {
			ma.DeregisterInput(c.name, "")
		} else if c.staged != nil {
			ma.DeregisterInput(c.name, "")
			ma.startReader(c.name, "default", c.staged, c.files)
		} else if c.local != nil && !replacing {
			_, key := inputs.ParseInputName(c.name)
			// A failed input is logged and does not fail the reload.
			_ = ma.replaceLocalInput(c.local, key, c.files, family)
		} else {
			ma.RegisterInput(c.name, c.files)
		}
	}
	if replacing {
		for _, p := range ma.InputProviders {
			p.StartReloader()
		}
		return
	}
	if family {
		for _, p := range ma.InputProviders {
			if p.Name() != "local" {
				p.StartReloader()
			}
		}
	}
	if intervalChanged {
		for _, group := range ma.InputReaders.Iter() {
			for _, reader := range group {
				select {
				case reader.intervalChanged <- struct{}{}:
				default:
				}
			}
		}
	}
}

func (ma *MetricsAgent) drained() bool {
	ma.stoppedMu.Lock()
	defer ma.stoppedMu.Unlock()
	for r := range ma.stopped {
		select {
		case <-r.done:
		default:
			return false
		}
	}
	return true
}

// inheritSchedules lets the readers of ma continue the schedules of prev,
// which a reload replaces, for example when global.providers changes.
func (ma *MetricsAgent) inheritSchedules(prev *MetricsAgent) {
	prev.stoppedMu.Lock()
	schedules := maps.Clone(prev.schedules)
	prev.stoppedMu.Unlock()
	ma.stoppedMu.Lock()
	defer ma.stoppedMu.Unlock()
	for name, s := range schedules {
		if ma.schedules == nil {
			ma.schedules = map[string]readerSchedule{}
		}
		if s.lastStart > ma.schedules[name].lastStart {
			ma.schedules[name] = s
		}
	}
}

// trackStopped records a reader that was told to stop until it has exited,
// and its schedule for a reader that replaces it under the same name.
func (ma *MetricsAgent) trackStopped(r *InputReader, name, key string) {
	ma.stoppedMu.Lock()
	defer ma.stoppedMu.Unlock()
	if last := r.lastStart.Load(); last != 0 {
		if ma.schedules == nil {
			ma.schedules = map[string]readerSchedule{}
		}
		// An HTTP provider input runs one reader per fragment.
		if s := ma.schedules[name]; last > s.lastStart {
			ma.schedules[name] = readerSchedule{lastStart: last, runCounter: atomic.LoadUint64(&r.runCounter)}
		}
	}
	if ma.stopped == nil {
		ma.stopped = map[*InputReader]string{}
	}
	for old := range ma.stopped {
		select {
		case <-old.done:
			delete(ma.stopped, old)
		default:
		}
	}
	ma.stopped[r] = key
}

// WaitStopped waits until every reader that was told to stop (by Stop, also
// an earlier one from Reload, or by DeregisterInput) has finished its current
// gather and forwarded its samples, or until timeout. Stop only signals the
// readers, so a gather in progress could otherwise write after the writer
// queues are closed.
func (ma *MetricsAgent) WaitStopped(timeout time.Duration) {
	if ma == nil {
		return
	}
	ma.stoppedMu.Lock()
	stopped := make(map[*InputReader]string, len(ma.stopped))
	for r, k := range ma.stopped {
		stopped[r] = k
	}
	ma.stoppedMu.Unlock()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for r := range stopped {
		select {
		case <-r.done:
		case <-deadline.C:
			var running []string
			for r, k := range stopped {
				select {
				case <-r.done:
				default:
					running = append(running, k)
				}
			}
			sort.Strings(running)
			log.Printf("W! %d inputs are still gathering after %s, samples they produce from now on are dropped: %s",
				len(running), timeout, strings.Join(running, ", "))
			return
		}
	}
}

func (ma *MetricsAgent) RegisterInput(name string, configs []cfg.ConfigWithFormat) {
	_ = ma.registerInput(name, configs, false)
}

// TryRegisterInput starts every input of configs, with all its instances,
// or none. The HTTP provider uses it to replace an exclusive input and
// restore the previous configuration on failure. The error never quotes
// the configuration.
func (ma *MetricsAgent) TryRegisterInput(name string, configs []cfg.ConfigWithFormat) error {
	return ma.registerInput(name, configs, true)
}

func (ma *MetricsAgent) registerInput(name string, configs []cfg.ConfigWithFormat, all bool) error {
	typ, inputKey := inputs.ParseInputName(name)
	if !ma.FilterPass(inputKey) {
		return nil
	}

	creator, has := inputs.InputCreators[inputKey]
	if !has {
		log.Println("E! input:", name, "not supported")
		return errors.New("input not supported")
	}

	idx := -1
	for i := range ma.InputProviders {
		if ma.InputProviders[i].Name() == typ {
			idx = i
		}
	}
	if idx == -1 {
		log.Println("E! input provider:", typ, "not found")
		// hint and panic next line
	}
	newInputs, err := ma.InputProviders[idx].LoadInputConfig(configs, creator())
	if err != nil {
		log.Println("E! failed to load configuration of plugin:", name)
		return errors.New("cannot decode configuration")
	}

	if !all {
		for sum, nInput := range newInputs {
			if prepareInput(name, sum, nInput, false) == nil {
				ma.startReader(name, sum, nInput, configs)
			}
		}
		return nil
	}
	// A provider may skip a fragment it cannot decode.
	if len(newInputs) < len(configs) {
		return errors.New("cannot decode configuration")
	}
	prepared := make(map[string]inputs.Input, len(newInputs))
	for sum, nInput := range newInputs {
		err := prepareInput(name, sum, nInput, true)
		if errors.Is(err, types.ErrInstancesEmpty) {
			continue
		}
		if err != nil {
			for _, in := range prepared {
				inputs.MayDrop(in)
			}
			return errors.New(initFailureReason(err))
		}
		prepared[sum] = nInput
	}
	for sum, nInput := range prepared {
		ma.startReader(name, sum, nInput, configs)
	}
	return nil
}

func prepareInput(name, sum string, input inputs.Input, requireAll bool) error {
	var err error
	// Static ip_family checks run before Init, for every provider and
	// HTTP provider fragment alike: a rejected input or fragment is not
	// started.
	if err = inputs.PrepareInputFamily(name, input); err != nil {
		log.Printf("E! failed to init input: %s[checksum:%s] error: %v", name, sum, err)
		return err
	}
	if err = input.InitInternalConfig(); err != nil {
		log.Printf("E! failed to init input: %s (%T)", name, err)
		return err
	}

	if err = inputs.MayInit(input); err != nil {
		if !errors.Is(err, types.ErrInstancesEmpty) {
			log.Printf("E! failed to init input: %s (%T)", name, err)
		} else {
			if config.Config.Load().DebugMode {
				_, inputKey := inputs.ParseInputName(name)
				log.Println("W! no instances for input: ", inputKey)
			}
		}
		inputs.MayDrop(input)
		return err
	}

	instances := inputs.MayGetInstances(input)
	if instances != nil {
		empty := true
		var initErr error
		for i := 0; i < len(instances); i++ {
			if err := instances[i].InitInternalConfig(); err != nil {
				log.Printf("E! failed to init input: %s (%T)", name, err)
				initErr = err
				continue
			}

			if err := inputs.MayInit(instances[i]); err != nil {
				if !errors.Is(err, types.ErrInstancesEmpty) {
					log.Printf("E! failed to init input: %s (%T)", name, err)
					initErr = err
				}
				continue
			}
			empty = false
			instances[i].SetInitialized()
		}

		// Do not retire a working listener set for a partially bound one.
		if requireAll && initErr != nil {
			inputs.MayDrop(input)
			return initErr
		}
		if empty {
			if config.Config.Load().DebugMode {
				_, inputKey := inputs.ParseInputName(name)
				log.Printf("W! no instances for input:%s", inputKey)
			}
			inputs.MayDrop(input)
			if initErr != nil {
				return initErr
			}
			return types.ErrInstancesEmpty
		}
	}

	return nil
}

func inputChecksum(files []cfg.ConfigWithFormat) [sha256.Size]byte {
	hash := sha256.New()
	for _, f := range files {
		_, _ = fmt.Fprintf(hash, "%s:%d:%s", f.Format, len(f.Config), f.Config)
	}
	return [sha256.Size]byte(hash.Sum(nil))
}

func (ma *MetricsAgent) startReader(name, sum string, input inputs.Input, files []cfg.ConfigWithFormat) *InputReader {
	reader := newInputReader(name, input)
	ma.stoppedMu.Lock()
	s := ma.schedules[name]
	ma.stoppedMu.Unlock()
	// The HTTP provider starts a changed input before it stops the reader
	// it replaces, which is then still running.
	running, _ := ma.InputReaders.GetInput(name)
	for _, r := range running {
		if last := r.lastStart.Load(); last > s.lastStart {
			s = readerSchedule{lastStart: last, runCounter: atomic.LoadUint64(&r.runCounter)}
		}
	}
	reader.lastStart.Store(s.lastStart)
	reader.runCounter = s.runCounter
	if provider, _ := inputs.ParseInputName(name); provider == "local" {
		reader.checksum = inputChecksum(files)
		reader.localFiles = slices.Clone(files)
		reader.initKey = localInitKey(input)
	}
	go reader.startInput()
	ma.InputReaders.Add(name, sum, reader)
	log.Println("I! input:", name, "started")
	return reader
}

func (ma *MetricsAgent) DeregisterInput(name string, sum string) {
	if inputs, has := ma.InputReaders.GetInput(name); has {
		for isum, input := range inputs {
			if len(sum) == 0 || sum == isum {
				input.Stop()
				ma.trackStopped(input, name, name+"/"+isum)
			}
		}
		ma.InputReaders.Del(name, sum)
		log.Printf("I! input: %s[checksum:%s] stopped", name, sum)
	} else {
		log.Printf("W! dereigster input name [%s] not found", name)
	}
}

func parseFilter(filterStr string) map[string]struct{} {
	filters := strings.Split(filterStr, ":")
	filtermap := make(map[string]struct{})
	for i := 0; i < len(filters); i++ {
		if strings.TrimSpace(filters[i]) == "" {
			continue
		}
		filtermap[filters[i]] = struct{}{}
	}
	return filtermap
}

// reloadInputs holds the agent lock. A failed input must not prevent
// independent changes in the same batch from being applied.
func (ma *MetricsAgent) reloadInputs(keys []string, retry func(string)) error {
	for _, p := range ma.InputProviders {
		if p.Name() != "local" {
			continue
		}
		if _, err := p.LoadConfig(config.Config.Load()); err != nil {
			if retry != nil {
				for _, key := range keys {
					retry(key)
				}
			}
			return fmt.Errorf("%w: local input directories", config.ErrFileRead)
		}
		names, err := p.GetInputs()
		if err != nil {
			return errors.New("cannot list local inputs")
		}
		var failures []error
		for _, key := range keys {
			if !ma.FilterPass(key) {
				continue
			}
			name := inputs.FormatInputName("local", key)
			if !slices.Contains(names, key) {
				if _, ok := ma.InputReaders.GetInput(name); ok {
					ma.DeregisterInput(name, "")
				}
				continue
			}
			if inputs.InputCreators[key] == nil {
				log.Printf("W! ignoring unsupported input %s", name)
				continue
			}
			files, err := p.GetInputConfig(key)
			if err != nil {
				if retry != nil {
					retry(key)
				} else {
					failures = append(failures, fmt.Errorf("%w: %s", config.ErrFileRead, name))
				}
				continue
			}
			if err := ma.replaceLocalInput(p, key, files, false); err != nil {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	}
	return nil
}

// Some inputs expand $ip and $hostname once, during Init. Compare with
// what this reader actually saw, even after a skipped change or rollback.
func localInitKey(in inputs.Input) string {
	if ex, ok := in.(inputs.ExclusiveInput); ok && inputs.IsExclusive(in) {
		return ex.ExclusiveInitKey()
	}
	c := config.Config.Load()
	return c.GetHostname() + "\x00" + c.GetHostIP()
}

// Both full and directory-only reloads use the same replacement policy. A
// failed input is logged here, naming the input and a reason that never
// quotes its configuration; the returned error carries the same reason.
func (ma *MetricsAgent) replaceLocalInput(p inputs.Provider, key string, files []cfg.ConfigWithFormat, family bool) error {
	name := inputs.FormatInputName("local", key)
	creator := inputs.InputCreators[key]
	if creator == nil {
		log.Printf("W! ignoring unsupported input %s", name)
		return nil
	}
	readers, _ := ma.InputReaders.GetInput(name)
	old := readers["default"]
	exclusive := false
	sum := inputChecksum(files)
	kept := "input not running"
	if old != nil {
		exclusive = inputs.IsExclusive(old.input)
		initKey := localInitKey(old.input)
		if (!family || exclusive) && old.checksum == sum && old.initKey == initKey {
			// Back to the running version: a later edit is tried again.
			old.failedChecksum, old.failedInitKey = [sha256.Size]byte{}, ""
			return nil
		}
		// Every full reload offers the same files again. Retrying an edit
		// that already failed would stop the running listener each time.
		if exclusive && old.failedChecksum == sum && old.failedInitKey == initKey {
			log.Printf("W! input %s: configuration on disk failed to initialize before, previous configuration keeps running until the files change", name)
			return nil
		}
		kept = "previous configuration keeps running"
	}
	decoded, err := p.LoadInputConfig(files, creator())
	if err != nil {
		return inputFailure(name, "cannot decode configuration", kept)
	}
	candidate := decoded["default"]
	if exclusive {
		ma.DeregisterInput(name, "")
	}
	err = prepareInput(name, "default", candidate, exclusive)
	if err != nil && !errors.Is(err, types.ErrInstancesEmpty) {
		reason := initFailureReason(err)
		// Rebuild from last good files after releasing an exclusive resource
		// or to apply the new family policy without using the broken edit.
		if exclusive || (old != nil && family) {
			restored, loadErr := p.LoadInputConfig(old.localFiles, creator())
			if loadErr != nil || prepareInput(name, "default", restored["default"], false) != nil {
				if !exclusive {
					kept = "previous configuration keeps running on the previous settings"
				} else {
					kept = "input stopped, previous configuration could not be restored"
				}
				return inputFailure(name, reason, kept)
			}
			if !exclusive {
				ma.DeregisterInput(name, "")
			}
			r := ma.startReader(name, "default", restored["default"], old.localFiles)
			if exclusive {
				r.failedChecksum, r.failedInitKey = sum, r.initKey
			}
			kept = "previous configuration restored"
		}
		return inputFailure(name, reason, kept)
	}
	if old != nil && !exclusive {
		ma.DeregisterInput(name, "")
	}
	if err == nil {
		ma.startReader(name, "default", candidate, files)
	}
	return nil
}

// inputFailure logs that the new configuration of an input was not applied
// and what runs instead, and returns the reason for the reload audit.
func inputFailure(name, reason, outcome string) error {
	log.Printf("E! input %s: new configuration not applied (%s), %s", name, reason, outcome)
	return fmt.Errorf("input %s: %s", name, reason)
}

// initFailureReason describes an Init error without its text, which may
// quote addresses, DSNs or credentials. System errors such as "address
// already in use" are kept.
func initFailureReason(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return "initialization failed: " + errno.Error()
	}
	return fmt.Sprintf("initialization failed (%T)", err)
}
