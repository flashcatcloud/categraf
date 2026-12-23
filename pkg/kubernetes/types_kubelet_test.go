package kubernetes

import (
	"encoding/json"
	"testing"

	jsoniter "github.com/json-iterator/go"
)

// The kubelet client only decodes pods. The encoded form still keeps the
// three nested objects when they are empty.
func TestPodJSON(t *testing.T) {
	const empty = `{"spec":{},"status":{"AllContainers":null},"metadata":{}}`
	for name, marshal := range map[string]func(any) ([]byte, error){
		"encoding/json": json.Marshal,
		"jsoniter":      jsoniter.ConfigFastest.Marshal,
	} {
		if got, err := marshal(Pod{}); err != nil || string(got) != empty {
			t.Errorf("%s: %s, %v; want %s", name, got, err, empty)
		}
	}

	const input = `{"metadata":{"name":"web","uid":"u1"},"spec":{"nodeName":"n1"},"status":{"phase":"Running"}}`
	for name, unmarshal := range map[string]func([]byte, any) error{
		"encoding/json": json.Unmarshal,
		"jsoniter":      jsoniter.ConfigFastest.Unmarshal,
	} {
		var pod Pod
		if err := unmarshal([]byte(input), &pod); err != nil || pod.Metadata.Name != "web" || pod.Metadata.UID != "u1" || pod.Spec.NodeName != "n1" || pod.Status.Phase != "Running" {
			t.Errorf("%s: %+v, %v", name, pod, err)
		}
	}
}
