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
	old := coreconfig.Config.Load()
	t.Cleanup(func() { coreconfig.Config.Store(old) })
	c := &coreconfig.ConfigType{}
	c.Logs.Tags = []string{"env:pre", "team:core"}
	coreconfig.Config.Store(c)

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

func TestGetSourceLogFormatAnnotation(t *testing.T) {
	l := &Launcher{collectAll: true, serviceNameFunc: ServiceNameFromTags, kubeutil: fakeKubeUtil{}}
	ctr := kubernetes.ContainerStatus{Name: "app", ID: "containerd://abc123"}
	for _, tc := range []struct{ value, want string }{
		{"logstash", "logstash"},
		{" Spring-Boot ", "spring-boot"},
		{"logstah", ""},
		{"", ""},
	} {
		t.Run(tc.value, func(t *testing.T) {
			pod := &kubernetes.Pod{Metadata: kubernetes.PodMetadata{
				Name: "demo", Namespace: "default", UID: "uid1",
				Annotations: map[string]string{
					"categraf/logs.stdout.log_format": tc.value,
					AnnotationTopicKey:                "app-logs",
				},
			}}
			src, err := l.getSource(pod, ctr)
			if err != nil {
				t.Fatalf("pod collection failed: %v", err)
			}
			if src.Config.LogFormat != tc.want || src.Config.Topic != "app-logs" {
				t.Fatalf("got format %q, topic %q, want %q and app-logs", src.Config.LogFormat, src.Config.Topic, tc.want)
			}
		})
	}
}
