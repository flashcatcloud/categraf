package inputs

import (
	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/types"
)

type Initializer interface {
	Init() error
}

type SampleGatherer interface {
	Gather(*types.SampleList)
}

// ExclusiveInput owns a resource that must be released before the next
// Init. The key identifies global settings captured at Init, in addition
// to the input files. Equal keys allow the running instance to stay up.
type ExclusiveInput interface {
	Input
	ExclusiveInitKey() string
}

// IsExclusive reports whether in must be released before the next Init of
// its replacement. An ExclusiveInput that holds its resource only for some
// configurations, like mtail with socket log sources, reports it with
// HoldsExclusiveResource. Decide on the running input, which holds the
// resource, not on its replacement.
func IsExclusive(in Input) bool {
	ex, ok := in.(ExclusiveInput)
	if !ok {
		return false
	}
	if c, ok := ex.(interface{ HoldsExclusiveResource() bool }); ok {
		return c.HoldsExclusiveResource()
	}
	return true
}

type Dropper interface {
	Drop()
}

type InstancesGetter interface {
	GetInstances() []Instance
}

func MayInit(t interface{}) error {
	if initializer, ok := t.(Initializer); ok {
		return initializer.Init()
	}
	return nil
}

func MayGather(t interface{}, slist *types.SampleList) {
	if gather, ok := t.(SampleGatherer); ok {
		gather.Gather(slist)
	}
}

func MayDrop(t interface{}) {
	if dropper, ok := t.(Dropper); ok {
		dropper.Drop()
	}
}

func MayGetInstances(t interface{}) []Instance {
	if instancesGetter, ok := t.(InstancesGetter); ok {
		return instancesGetter.GetInstances()
	}
	return nil
}

type (
	Cloneable interface {
		Clone() Input
	}

	Input interface {
		Cloneable
		Name() string
		GetLabels() map[string]string
		GetInterval() config.Duration
		InitInternalConfig() error
		Process(*types.SampleList) *types.SampleList
	}

	ServiceInput interface {
		Input

		Start(slist *types.SampleList) error
	}
)

type Creator func() Input

var InputCreators = map[string]Creator{}

func Add(name string, creator Creator) {
	InputCreators[name] = creator
}

type Instance interface {
	Initialized() bool
	SetInitialized()

	GetLabels() map[string]string
	GetIntervalTimes() int64
	InitInternalConfig() error
	Process(*types.SampleList) *types.SampleList
}
