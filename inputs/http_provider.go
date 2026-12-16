package inputs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/cfg"
	"flashcat.cloud/categraf/pkg/netx"
	"flashcat.cloud/categraf/pkg/set"
	"flashcat.cloud/categraf/pkg/tls"
)

// HTTPProvider provider a mechanism to get config from remote http server at a fixed interval
// If input config is changed, the provider will reload the input without reload whole agent
type (
	HTTPProvider struct {
		sync.RWMutex

		RemoteUrl    string
		Headers      []string
		AuthUsername string
		AuthPassword string

		Timeout        int
		ReloadInterval int

		tls.ClientConfig
		client   *http.Client
		stopCh   chan struct{}
		reloader sync.WaitGroup
		op       InputOperation

		// settingsMu guards the connection settings above, which a reload
		// replaces while the reloader is polling. wake restarts the wait.
		settingsMu sync.Mutex
		wake       chan struct{}
		refresh    chan struct{}

		configMap map[string]map[string]*cfg.ConfigWithFormat
		version   string
		// failed holds, per exclusive input, the checksums of the last
		// remote configuration that failed to replace the running one.
		failed map[string]string

		cache *innerCache
		add   *innerCache
		del   *innerCache
	}
	innerCache struct {
		lock   *sync.RWMutex
		record map[string]map[string]cfg.ConfigWithFormat
	}
)

func newInnerCache() *innerCache {
	return &innerCache{
		lock:   &sync.RWMutex{},
		record: make(map[string]map[string]cfg.ConfigWithFormat),
	}
}

func (ic *innerCache) get(inputName string) (map[string]cfg.ConfigWithFormat, bool) {
	var ret map[string]cfg.ConfigWithFormat
	ic.lock.RLock()
	defer ic.lock.RUnlock()

	if m, has := ic.record[inputName]; has {
		ret = make(map[string]cfg.ConfigWithFormat, len(m))
		for ik, iv := range m {
			ret[ik] = iv
		}
		return ret, true
	}
	return ret, false
}

func (ic innerCache) put(inputName string, config cfg.ConfigWithFormat) {
	ic.lock.Lock()
	defer ic.lock.Unlock()
	if ic.record[inputName] == nil {
		ic.record[inputName] = make(map[string]cfg.ConfigWithFormat)
	}
	ic.record[inputName][config.CheckSum()] = config
}

func (ic *innerCache) del(inputName string, sum string) {
	ic.lock.Lock()
	defer ic.lock.Unlock()
	if len(sum) == 0 {
		delete(ic.record, inputName)
		return
	}
	if _, ok := ic.record[inputName]; ok {
		delete(ic.record[inputName], sum)
	}
}

func (ic *innerCache) snapshot() map[string]map[string]cfg.ConfigWithFormat {
	ic.lock.RLock()
	defer ic.lock.RUnlock()
	clone := make(map[string]map[string]cfg.ConfigWithFormat, len(ic.record))
	for k, v := range ic.record {
		innerClone := make(map[string]cfg.ConfigWithFormat, len(v))
		for ik, iv := range v {
			innerClone[ik] = iv
		}
		clone[k] = innerClone
	}
	return clone
}

func (ic *innerCache) len() int {
	ic.lock.Lock()
	defer ic.lock.Unlock()
	return len(ic.record)
}

type httpProviderResponse struct {
	// version is signature/md5 of current Config, server side should deal with the Version calculate
	Version string `json:"version"`

	// ConfigMap (InputName -> Config), if version is identical, server side can set Config to nil
	Configs map[string]map[string]*cfg.ConfigWithFormat `json:"configs"`
}

func (hrp *HTTPProvider) Name() string {
	return "http"
}

func newHTTPProvider(c *config.ConfigType, op InputOperation) (*HTTPProvider, error) {
	provider, err := httpProviderSettings(c)
	if err != nil {
		return nil, err
	}
	provider.stopCh = make(chan struct{}, 1)
	provider.wake = make(chan struct{}, 1)
	provider.refresh = make(chan struct{}, 1)
	provider.op = op
	provider.cache = newInnerCache()
	return provider, nil
}

// httpProviderSettings returns a provider holding only the connection settings
// of c, resolved with the address-family settings of c.
func httpProviderSettings(c *config.ConfigType) (*HTTPProvider, error) {
	if c.HTTPProviderConfig == nil {
		return nil, fmt.Errorf("no http provider config found")
	}
	family, err := config.NetworkFamilyOf(c.Global)
	if err != nil {
		return nil, err
	}
	provider := &HTTPProvider{
		RemoteUrl:      c.HTTPProviderConfig.RemoteUrl,
		Headers:        c.HTTPProviderConfig.Headers,
		AuthUsername:   c.HTTPProviderConfig.AuthUsername,
		AuthPassword:   c.HTTPProviderConfig.AuthPassword,
		ClientConfig:   c.HTTPProviderConfig.ClientConfig,
		Timeout:        c.HTTPProviderConfig.Timeout,
		ReloadInterval: c.HTTPProviderConfig.ReloadInterval,
	}
	if err := provider.checkWith(family.MustModule(config.ModuleAgentHTTPProvider)); err != nil {
		return nil, err
	}
	return provider, nil
}

// PrepareReconfigure builds the connection settings of next for this running
// provider. apply makes the next poll use them and restarts the wait with
// the new interval; the version and the inputs already started are kept.
func (hrp *HTTPProvider) PrepareReconfigure(next *config.ConfigType) (apply func(), err error) {
	n, err := httpProviderSettings(next)
	if err != nil {
		return nil, err
	}
	return func() {
		hrp.settingsMu.Lock()
		prev, prevURL := hrp.client, hrp.RemoteUrl
		hrp.RemoteUrl, hrp.Headers = n.RemoteUrl, n.Headers
		hrp.AuthUsername, hrp.AuthPassword = n.AuthUsername, n.AuthPassword
		hrp.ClientConfig, hrp.Timeout, hrp.ReloadInterval = n.ClientConfig, n.Timeout, n.ReloadInterval
		hrp.client = n.client
		hrp.settingsMu.Unlock()
		if prev != nil {
			prev.CloseIdleConnections()
		}
		if from, to := endpoint(prevURL), endpoint(n.RemoteUrl); from != to {
			log.Printf("I! http provider: remote endpoint changed from %s to %s", from, to)
		}
		select {
		case hrp.wake <- struct{}{}:
		default:
		}
	}, nil
}

// endpoint returns the scheme and host of a remote URL, leaving out user
// information, path and query, which may carry credentials.
func endpoint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(invalid url)"
	}
	return u.Scheme + "://" + u.Host
}

func (hrp *HTTPProvider) check() error {
	return hrp.checkWith(config.MustModuleFamily(config.ModuleAgentHTTPProvider))
}

func (hrp *HTTPProvider) checkWith(family netx.FamilyPolicy) error {
	if hrp.Timeout <= 0 {
		hrp.Timeout = 5
	}

	if hrp.ReloadInterval <= 0 {
		hrp.ReloadInterval = 120
	}

	if !strings.HasPrefix(hrp.RemoteUrl, "http") {
		return fmt.Errorf("http provider: bad remote url config: %s", hrp.RemoteUrl)
	}

	tlsc, err := hrp.TLSConfig()
	if err != nil {
		return err
	}

	hrp.client = family.HTTPClient(&http.Client{
		Timeout: time.Duration(hrp.Timeout) * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: tlsc,
		},
	})

	return nil
}

func (hrp *HTTPProvider) doReq(snapshot *config.ConfigType) (*httpProviderResponse, error) {
	hrp.settingsMu.Lock()
	remoteURL, headers, user, pass, client := hrp.RemoteUrl, hrp.Headers, hrp.AuthUsername, hrp.AuthPassword, hrp.client
	hrp.settingsMu.Unlock()
	req, err := http.NewRequest("GET", remoteURL, nil)
	if err != nil {
		return nil, errors.New("http provider: failed to build request")
	}

	for i := 0; i < len(headers); i += 2 {
		req.Header.Add(headers[i], headers[i+1])
		if headers[i] == "Host" {
			req.Host = headers[i+1]
		}
	}

	if user != "" || pass != "" {
		req.SetBasicAuth(user, pass)
	}

	// build query parameters
	q := req.URL.Query()
	for k, v := range snapshot.GlobalLabels() {
		q.Add(k, v)
	}
	q.Add("timestamp", fmt.Sprint(time.Now().Unix()))
	q.Add("version", hrp.version)
	q.Add("agent_hostname", snapshot.GetHostname())
	req.URL.RawQuery = q.Encode()

	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("http provider: request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("http provider: unexpected HTTP status %d", resp.StatusCode)
	}
	respData, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errors.New("http provider: failed to read response")
	}

	confResp := &httpProviderResponse{}
	err = json.Unmarshal(respData, confResp)
	if err != nil {
		return nil, errors.New("http provider: invalid JSON response")
	}

	// set checksum for each config
	newCfg := make(map[string]map[string]*cfg.ConfigWithFormat)
	for k := range confResp.Configs {
		lk := strings.TrimPrefix(strings.ToLower(k), "input.")
		if _, ok := newCfg[lk]; !ok {
			newCfg[lk] = make(map[string]*cfg.ConfigWithFormat)
		}
		for kk, vv := range confResp.Configs[k] {
			if vv == nil {
				return nil, errors.New("http provider: null input configuration")
			}
			vv.SetCheckSum(kk)
			newCfg[lk][kk] = vv
		}
	}
	confResp.Configs = newCfg

	return confResp, nil
}

func (hrp *HTTPProvider) LoadConfig(snapshot *config.ConfigType) (bool, error) {
	log.Println("I! http provider: fetching remote configuration")

	confResp, err := hrp.doReq(snapshot)
	if err != nil {
		log.Println("W!", err)
		return false, err
	}

	// if config version is identical or empty , means config is not changed
	if confResp.Version == hrp.version || confResp.Version == "" {
		return false, nil
	}
	log.Printf("I! remote version:%s, current version:%s", confResp.Version, hrp.version)

	// delete empty entries
	for k, v := range confResp.Configs {
		if len(v) == 0 {
			delete(confResp.Configs, k)
		}
	}

	hrp.caculateDiff(confResp.Configs)
	changed := hrp.add.len()+hrp.del.len() > 0
	hrp.Lock()
	if changed {
		hrp.configMap = confResp.Configs
		hrp.version = confResp.Version
	}
	// The remote configuration of an input no longer offers the failed
	// edit: a later one is tried again.
	for inputKey := range hrp.failed {
		if _, ok := hrp.add.get(inputKey); !ok {
			delete(hrp.failed, inputKey)
		}
	}
	hrp.Unlock()

	return changed, nil
}

func (hrp *HTTPProvider) serviceInput(inputKey string) bool {
	switch inputKey {
	case "zabbix":
		return true
	}
	return false
}

func (hrp *HTTPProvider) preStop(inputKey string) error {
	if hrp.serviceInput(inputKey) {
		if dcm, ok := hrp.del.get(inputKey); ok {
			for sum := range dcm {
				hrp.op.DeregisterInput(FormatInputName(hrp.Name(), inputKey), sum)
			}
			time.Sleep(time.Duration(1) * time.Second)
		}
	}
	return nil
}

// Refresh coalesces explicit reload requests. Only the poller updates the
// cache and registers inputs, even when a request is already in flight.
func (hrp *HTTPProvider) Refresh() {
	select {
	case hrp.refresh <- struct{}{}:
	default:
	}
}

func (hrp *HTTPProvider) StartReloader() {
	hrp.reloader.Add(1)
	go func() {
		defer hrp.reloader.Done()
		for {
			hrp.settingsMu.Lock()
			interval := time.Duration(hrp.ReloadInterval) * time.Second
			hrp.settingsMu.Unlock()
			select {
			case <-hrp.wake:
				continue
			case <-hrp.stopCh:
				return
			case <-hrp.refresh:
			case <-time.After(interval):
			}
			changed, err := hrp.LoadConfig(config.Config.Load())
			if err != nil {
				continue
			}
			if changed {
				hrp.applyChanges()
			}
		}
	}()
}

// applyChanges starts the added configurations and stops the deleted ones
// that LoadConfig found.
func (hrp *HTTPProvider) applyChanges() {
	replaced := make(map[string]bool)
	if hrp.add.len() > 0 {
		log.Println("I! http provider: new or updated input count:", hrp.add.len())
		for inputKey, cm := range hrp.add.snapshot() {
			_ = hrp.preStop(inputKey)
			if old, ok := hrp.del.get(inputKey); ok && !hrp.serviceInput(inputKey) && hrp.exclusive(inputKey, old) {
				hrp.replaceExclusive(inputKey, cm, old)
				replaced[inputKey] = true
				continue
			}
			for _, conf := range cm {
				hrp.op.RegisterInput(FormatInputName(hrp.Name(), inputKey), []cfg.ConfigWithFormat{conf})
			}
		}
	}

	if hrp.del.len() > 0 {
		log.Println("I! http provider: deleted input count:", hrp.del.len())
		for inputKey, cm := range hrp.del.snapshot() {
			if hrp.serviceInput(inputKey) || replaced[inputKey] {
				continue
			}
			for sum := range cm {
				hrp.op.DeregisterInput(FormatInputName(hrp.Name(), inputKey), sum)
			}
		}
	}
}

// checkedInputOperation starts all inputs of a configuration or none, and
// reports why without quoting the configuration.
type checkedInputOperation interface {
	TryRegisterInput(name string, configs []cfg.ConfigWithFormat) error
}

// exclusive reports whether a running configuration of inputKey holds a
// resource, such as a listening port, that its replacement needs.
func (hrp *HTTPProvider) exclusive(inputKey string, running map[string]cfg.ConfigWithFormat) bool {
	creator, ok := InputCreators[inputKey]
	if !ok {
		return false
	}
	configs := make([]cfg.ConfigWithFormat, 0, len(running))
	for _, c := range running {
		configs = append(configs, c)
	}
	decoded, _ := hrp.LoadInputConfig(configs, creator())
	for _, in := range decoded {
		if IsExclusive(in) {
			return true
		}
	}
	return false
}

func checksums(configs map[string]cfg.ConfigWithFormat) string {
	sums := make([]string, 0, len(configs))
	for sum := range configs {
		sums = append(sums, sum)
	}
	sort.Strings(sums)
	return strings.Join(sums, ",")
}

// replaceExclusive mirrors the local provider: the running configuration
// is stopped before the new one is initialized, and restored if the new one
// fails. A failed configuration is not retried until the remote one changes,
// so that later polls do not stop the running listener again.
func (hrp *HTTPProvider) replaceExclusive(inputKey string, add, old map[string]cfg.ConfigWithFormat) {
	name := FormatInputName(hrp.Name(), inputKey)
	attempt := checksums(add)
	hrp.RLock()
	failed := hrp.failed[inputKey] == attempt
	hrp.RUnlock()
	if failed {
		log.Printf("W! input %s: remote configuration failed to initialize before, previous configuration keeps running until it changes", name)
		hrp.keepRunning(inputKey, add, old)
		return
	}
	register := func(conf cfg.ConfigWithFormat) error {
		if checked, ok := hrp.op.(checkedInputOperation); ok {
			return checked.TryRegisterInput(name, []cfg.ConfigWithFormat{conf})
		}
		hrp.op.RegisterInput(name, []cfg.ConfigWithFormat{conf})
		return nil
	}
	for sum := range old {
		hrp.op.DeregisterInput(name, sum)
	}
	var started []string
	var err error
	for sum, conf := range add {
		if err = register(conf); err != nil {
			break
		}
		started = append(started, sum)
	}
	if err == nil {
		return
	}
	for _, sum := range started {
		hrp.op.DeregisterInput(name, sum)
	}
	outcome := "previous configuration restored"
	for _, conf := range old {
		if register(conf) != nil {
			outcome = "input stopped, previous configuration could not be restored"
		}
	}
	log.Printf("E! input %s: new configuration not applied (%v), %s", name, err, outcome)
	hrp.keepRunning(inputKey, add, old)
	hrp.Lock()
	if hrp.failed == nil {
		hrp.failed = make(map[string]string)
	}
	hrp.failed[inputKey] = attempt
	hrp.Unlock()
}

// keepRunning records old instead of add as the configuration of inputKey,
// so the next change stops the readers that actually run.
func (hrp *HTTPProvider) keepRunning(inputKey string, add, old map[string]cfg.ConfigWithFormat) {
	hrp.Lock()
	defer hrp.Unlock()
	if hrp.configMap[inputKey] == nil {
		if hrp.configMap == nil {
			hrp.configMap = make(map[string]map[string]*cfg.ConfigWithFormat)
		}
		hrp.configMap[inputKey] = make(map[string]*cfg.ConfigWithFormat)
	}
	for sum := range add {
		hrp.cache.del(inputKey, sum)
		delete(hrp.configMap[inputKey], sum)
	}
	for sum, conf := range old {
		hrp.cache.put(inputKey, conf)
		c := conf
		hrp.configMap[inputKey][sum] = &c
	}
}

func (hrp *HTTPProvider) StopReloader() {
	hrp.stopCh <- struct{}{}
	hrp.reloader.Wait()
	hrp.settingsMu.Lock()
	client := hrp.client
	hrp.settingsMu.Unlock()
	client.CloseIdleConnections()
}

func (hrp *HTTPProvider) GetInputs() ([]string, error) {
	hrp.RLock()
	defer hrp.RUnlock()

	inputs := make([]string, 0, len(hrp.configMap))
	for k := range hrp.configMap {
		inputs = append(inputs, k)
	}

	return inputs, nil
}

func (hrp *HTTPProvider) GetInputConfig(inputKey string) ([]cfg.ConfigWithFormat, error) {
	hrp.RLock()
	defer hrp.RUnlock()

	cfgs := make([]cfg.ConfigWithFormat, 0, len(hrp.configMap[inputKey]))
	if configs, has := hrp.configMap[inputKey]; has {
		for _, v := range configs {
			cfgs = append(cfgs, *v)
		}
		return cfgs, nil
	}

	return nil, nil
}

func (hrp *HTTPProvider) caculateDiff(newConfigs map[string]map[string]*cfg.ConfigWithFormat) {
	hrp.add = newInnerCache()
	hrp.del = newInnerCache()
	cache := newInnerCache()
	for inputKey, configs := range newConfigs {
		for _, inputConfig := range configs {
			if config.Config.Load().DebugMode {
				log.Println("D!: inputKey:", inputKey, "config sum:", inputConfig.CheckSum())
			}
			cache.put(inputKey, *inputConfig)
		}
	}
	// cache map[string]map[string]cfg.ConfigWithFormat
	// the second string is config's checksum , compute by n9e server
	// trust server compute result and agent only executes changes
	for inputKey, configMap := range cache.snapshot() {
		if oldConfigMap, has := hrp.cache.get(inputKey); has {
			newConfig := set.NewWithLoad[string, cfg.ConfigWithFormat](configMap)
			oldConfig := set.NewWithLoad[string, cfg.ConfigWithFormat](oldConfigMap)
			add, _, del := newConfig.Diff(oldConfig)
			for sum := range add {
				if config.Config.Load().DebugMode {
					log.Println("D!: add config:", inputKey, "config sum:", sum)
				}
				hrp.add.put(inputKey, configMap[sum])
			}
			for sum := range del {
				if config.Config.Load().DebugMode {
					log.Println("D!: delete config:", inputKey, "config sum:", sum)
				}
				hrp.del.put(inputKey, oldConfigMap[sum])
			}
		} else {
			for _, inputConfig := range configMap {
				if config.Config.Load().DebugMode {
					log.Println("D!: add config:", inputKey, "config sum:", inputConfig.CheckSum())
				}
				hrp.add.put(inputKey, inputConfig)
			}
		}
	}

	for inputKey, configMap := range hrp.cache.snapshot() {
		if _, has := cache.get(inputKey); !has {
			for _, inputConfig := range configMap {
				if config.Config.Load().DebugMode {
					log.Println("D!: delete config:", inputKey, "config sum:", inputConfig.CheckSum())
				}
				hrp.del.put(inputKey, inputConfig)
			}
		}
	}
	if hrp.add.len()+hrp.del.len() > 0 {
		hrp.Lock()
		hrp.cache = cache
		hrp.Unlock()
	}

}

func (hrp *HTTPProvider) LoadInputConfig(configs []cfg.ConfigWithFormat, input Input) (map[string]Input, error) {
	inputs := make(map[string]Input)
	for _, c := range configs {
		nInput := input.Clone()
		err := cfg.LoadSingleConfig(c, nInput)
		if err != nil {
			log.Println("E! failed to decode HTTP input configuration")
			continue
		}
		inputs[c.CheckSum()] = nInput
	}
	return inputs, nil
}
