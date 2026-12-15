//go:build !no_logs

package kubernetes

import (
	"testing"

	coreconfig "flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/logs/util/kubernetes/kubelet"
	"flashcat.cloud/categraf/pkg/kubernetes"
)

type fakeKubeUtil struct {
	kubelet.KubeUtilInterface
}

func (fakeKubeUtil) GetSpecForContainerName(pod *kubernetes.Pod, containerName string) (kubernetes.ContainerSpec, error) {
	return kubernetes.ContainerSpec{Name: containerName, Image: "nginx:latest"}, nil
}

func TestGetSourceSetsGlobalTags(t *testing.T) {
	old := coreconfig.Config
	t.Cleanup(func() { coreconfig.Config = old })
	coreconfig.Config = &coreconfig.ConfigType{}
	coreconfig.Config.Logs.Tags = []string{"env:pre", "team:core"}

	l := &Launcher{
		collectAll:      true,
		serviceNameFunc: ServiceNameFromTags,
		kubeutil:        fakeKubeUtil{},
	}
	pod := &kubernetes.Pod{
		Metadata: kubernetes.PodMetadata{
			Namespace:   "ns",
			Name:        "pod1",
			UID:         "uid1",
			Annotations: map[string]string{},
			Labels:      map[string]string{},
		},
		Spec:   kubernetes.Spec{NodeName: "node1"},
		Status: kubernetes.Status{PodIP: "1.2.3.4"},
	}
	ctr := kubernetes.ContainerStatus{
		Name:    "app",
		ID:      "docker://abc123",
		Image:   "nginx:latest",
		ImageID: "docker-pullable://nginx@sha256:abc",
	}

	src, err := l.getSource(pod, ctr)
	if err != nil {
		t.Fatalf("getSource error: %v", err)
	}
	tags := src.GlobalTags()
	if len(tags) != 2 || tags[0] != "env:pre" || tags[1] != "team:core" {
		t.Fatalf("GlobalTags() = %v, want [env:pre team:core]", tags)
	}
}
