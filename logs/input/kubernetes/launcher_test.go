//go:build !no_logs

package kubernetes

import (
	"testing"

	coreconfig "flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/processor/pipeline"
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

// A processing_rules annotation that does not parse must not yield a source
// with an empty rule set: a running tailer would switch to it and send lines
// that were masked before in clear text. Blank values and "[]" stay valid.
func TestGetSourceProcessingRulesAnnotation(t *testing.T) {
	l := &Launcher{collectAll: true, serviceNameFunc: ServiceNameFromTags, kubeutil: fakeKubeUtil{}}
	ctr := kubernetes.ContainerStatus{Name: "app", ID: "containerd://abc123"}
	const valid = `[{"type":"mask_sequences","name":"example","pattern":"sample","replace_placeholder":"REDACTED"}]`
	for _, tc := range []struct {
		name, value string
		wantErr     bool
		wantRules   int
	}{
		{name: "valid", value: valid, wantRules: 1},
		{name: "explicit empty list", value: "[]"},
		{name: "null", value: "null"},
		{name: "blank", value: "  "},
		{name: "missing closing bracket", value: valid[:len(valid)-1], wantErr: true},
		{name: "object instead of list", value: `{"type":"mask_sequences"}`, wantErr: true},
		{name: "null element", value: "[null]", wantErr: true},
		{name: "null element after a valid rule", value: valid[:len(valid)-1] + ",null]", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &kubernetes.Pod{Metadata: kubernetes.PodMetadata{
				Name: "demo", Namespace: "default", UID: "uid1",
				Annotations: map[string]string{AnnotationRuleKey: tc.value},
			}}
			src, err := l.getSource(pod, ctr)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got a source with %d rules", len(src.Config.ProcessingRules))
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := len(src.Config.ProcessingRules); got != tc.wantRules {
				t.Fatalf("rules = %d, want %d", got, tc.wantRules)
			}
		})
	}
}

func TestProcessorAnnotations(t *testing.T) {
	fragments := map[string]pipeline.Spec{"base": {"processors": []pipeline.Spec{{"type": "json"}}}}
	chains := logsconfig.NewPipelinesWithFragments(map[string]pipeline.Spec{"ok": {"allowed_topics": []string{"allowed"}, "processors": []pipeline.Spec{{"type": "use", "fragment": "base"}}}}, fragments, "http", false, 0)
	ctr := kubernetes.ContainerStatus{Name: "app", ID: "containerd://abc123"}
	for _, all := range []bool{true, false} {
		l := &Launcher{collectAll: all, serviceNameFunc: ServiceNameFromTags, kubeutil: fakeKubeUtil{}, chains: chains}
		a := map[string]string{AnnotationPipelineKey: "unknown", AnnotationCollectKey: "true"}
		pod := &kubernetes.Pod{Metadata: kubernetes.PodMetadata{Name: "demo", Namespace: "default", UID: "uid1", Annotations: a}}
		check := func(want bool) {
			t.Helper()
			src, err := l.getSource(pod, ctr)
			if (err == nil) != want || want && src.Pipeline == nil || !want && src != nil {
				t.Fatalf("all=%v want=%v err=%v", all, want, err)
			}
		}
		check(false)
		a[AnnotationPipelineKey] = "base"
		check(false)
		const key = "categraf/logs.stdout.app.pipeline"
		a[key] = "ok"
		check(true)
		a[AnnotationTopicKey] = "bad"
		check(false)
		a[AnnotationTopicKey] = "allowed"
		check(true)
		delete(a, AnnotationTopicKey)
		a[AnnotationLogFormatKey] = "logstash"
		check(false)
		delete(a, AnnotationLogFormatKey)
		a[AnnotationPipelineKey] = "ok"
		a[key] = ""
		check(false)
		delete(a, key)
		check(true)
		a[AnnotationCollectKey] = "false"
		check(all)
	}
}

func TestPodCannotBindDelivery(t *testing.T) {
	logs := coreconfig.Logs{SendType: "kafka", SendTo: "host:9092", BatchConcurrence: 1}
	logs.Topic = "app"
	logs.Pipelines = map[string]pipeline.Spec{"admin": {
		"processors": []pipeline.Spec{{"type": "json"}}, "allowed_topics": []string{"app"},
		"delivery": map[string][]string{"app": {"main"}},
	}}
	chains := logs.CompilePipelines(false)
	if len(chains.Errors) != 0 {
		t.Fatal(chains.Errors)
	}
	l := &Launcher{collectAll: true, serviceNameFunc: ServiceNameFromTags, kubeutil: fakeKubeUtil{}, chains: chains}
	for _, key := range []string{AnnotationPipelineKey, "categraf/logs.stdout.app.pipeline"} {
		pod := &kubernetes.Pod{Metadata: kubernetes.PodMetadata{Name: "demo", Namespace: "default", UID: "uid", Annotations: map[string]string{key: "admin"}}}
		if src, err := l.getSource(pod, kubernetes.ContainerStatus{Name: "app", ID: "containerd://abc"}); err == nil || src != nil {
			t.Fatalf("accepted delivery via %s", key)
		}
	}
}
