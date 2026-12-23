//go:build !no_logs

package kubelet

import "testing"

func TestTaggerEntityIDs(t *testing.T) {
	for _, tc := range []struct{ id, suffix string }{
		{"docker://abc", "://abc"},
		{"cri-o://a://b", "://b"},
		{"://abc", "://abc"},
		{"abc", ""},
		{"docker://", ""},
		{"", ""},
	} {
		container, err := KubeContainerIDToTaggerEntityID(tc.id)
		pod, podErr := KubePodUIDToTaggerEntityID(tc.id)
		if tc.suffix == "" {
			if err == nil || podErr == nil {
				t.Errorf("%q accepted: %q, %q", tc.id, container, pod)
			}
			continue
		}
		if err != nil || container != "container_id"+tc.suffix {
			t.Errorf("KubeContainerIDToTaggerEntityID(%q) = %q, %v", tc.id, container, err)
		}
		if podErr != nil || pod != KubePodTaggerEntityName+tc.suffix {
			t.Errorf("KubePodUIDToTaggerEntityID(%q) = %q, %v", tc.id, pod, podErr)
		}
	}
}
