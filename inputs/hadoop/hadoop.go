package hadoop

import (
	"errors"
	"fmt"
	"sync"

	"github.com/emirpasic/gods/lists/singlylinkedlist"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/types"
)

const inputName = "hadoop"

type CommonConfig struct {
	UseSASL             bool   `default:"false" toml:"useSASL"`
	SaslUsername        string `toml:"saslUsername"`
	SaslDisablePAFXFast bool   `default:"true" toml:"saslDisablePAFXFast"`
	SaslMechanism       string `toml:"saslMechanism"`
	KerberosAuthType    string `toml:"kerberosAuthType"`
	KeyTabPath          string `toml:"keyTabPath"`
	KerberosConfigPath  string `toml:"kerberosConfigPath"`
	Realm               string `toml:"realm"`
}

// commonSection is the [common] table used by the sample configuration and
// README. CommonConfig is embedded, so it only reads root-level keys; keys set
// in [common] override them. Pointers keep omitted keys at the root value or
// default.
type commonSection struct {
	UseSASL             *bool   `toml:"useSASL"`
	SaslUsername        *string `toml:"saslUsername"`
	SaslDisablePAFXFast *bool   `toml:"saslDisablePAFXFast"`
	SaslMechanism       *string `toml:"saslMechanism"`
	KerberosAuthType    *string `toml:"kerberosAuthType"`
	KeyTabPath          *string `toml:"keyTabPath"`
	KerberosConfigPath  *string `toml:"kerberosConfigPath"`
	Realm               *string `toml:"realm"`
}

type Hadoop struct {
	config.PluginConfig
	CommonConfig
	Common     *commonSection    `toml:"common"`
	Components []ComponentOption `toml:"components"`
	components *singlylinkedlist.List
}

func init() {
	inputs.Add(inputName, func() inputs.Input {
		return &Hadoop{}
	})
}

func (j *Hadoop) Clone() inputs.Input {
	return &Hadoop{}
}

func (j *Hadoop) Name() string {
	return inputName
}

func setIfPresent[T any](dst *T, src *T) {
	if src != nil {
		*dst = *src
	}
}

// applyCommonSection merges [common] into the embedded CommonConfig.
func (ins *Hadoop) applyCommonSection() {
	c := ins.Common
	if c == nil {
		return
	}
	setIfPresent(&ins.UseSASL, c.UseSASL)
	setIfPresent(&ins.SaslUsername, c.SaslUsername)
	setIfPresent(&ins.SaslDisablePAFXFast, c.SaslDisablePAFXFast)
	setIfPresent(&ins.SaslMechanism, c.SaslMechanism)
	setIfPresent(&ins.KerberosAuthType, c.KerberosAuthType)
	setIfPresent(&ins.KeyTabPath, c.KeyTabPath)
	setIfPresent(&ins.KerberosConfigPath, c.KerberosConfigPath)
	setIfPresent(&ins.Realm, c.Realm)
}

func (ins *Hadoop) Init() error {
	ins.applyCommonSection()
	if len(ins.Components) == 0 {
		return errors.New("no components configured")
	}

	ins.components = singlylinkedlist.New()
	policy := ins.FamilyPolicy()

	for _, componentOption := range ins.Components {
		c := &Component{
			ComponentOption: componentOption,
		}
		if err := c.Initialize(ins.CommonConfig, policy); err != nil {
			return fmt.Errorf("failed to initialize component %s: %v", componentOption.Name, err)
		}
		ins.components.Add(c)
	}
	return nil
}

func (ins *Hadoop) Gather(slist *types.SampleList) {
	if ins.components.Size() == 0 {
		return
	}

	var wg = sync.WaitGroup{}
	componentCollect := func(component *Component) {
		defer wg.Done()
		if !component.IsProcessExisted() {
			return
		}

		data, getDataErr := component.GetData(component.ComposeMetricUrl())
		if getDataErr != nil {
			logx.Errorf("Failed to get data from %s: %v", component.Name, getDataErr)
			return
		}

		res, fetchDataErr := component.FetchData(data)
		if fetchDataErr != nil {
			logx.Errorf("Failed to fetch data from %s: %v", component.Name, fetchDataErr)
			return
		}

		// Add metrics to slist
		for _, metricsData := range res {
			labels := metricsData.LabelPair
			labels["component"] = component.Name

			slist.PushSample(inputName,
				metricsData.Name,
				metricsData.Value,
				labels)
		}
	}

	for iter := ins.components.Iterator(); iter.Next(); {
		wg.Add(1)
		go componentCollect(iter.Value().(*Component))
	}
	wg.Wait()
}

func (ins *Hadoop) Drop() {
	if ins.components == nil {
		return
	}
	for _, value := range ins.components.Values() {
		client := value.(*Component).httpClient
		if client != nil && client.Transport != nil {
			client.CloseIdleConnections()
		}
	}
}
