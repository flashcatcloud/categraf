//go:build !no_logs

package kubelet

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"flashcat.cloud/categraf/pkg/kubernetes"
)

func TestPodUnmarshallerFiltersExpiredPods(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	terminated := func(ago time.Duration) string {
		return fmt.Sprintf(`{"containerID":"containerd://target","state":{"terminated":{"finishedAt":%q}}}`, now.Add(-ago).Format(time.RFC3339))
	}
	const (
		running = `{"containerID":"containerd://target","state":{"running":{"startedAt":"2001-01-01T00:00:00Z"}}}`
		waiting = `{"containerID":"containerd://target","state":{"waiting":{"reason":"CrashLoopBackOff"}}}`
		// Never started, so it has no container ID
		unstarted = `{"state":{"waiting":{"reason":"PodInitializing"}}}`
	)

	for _, tc := range []struct {
		name, phase, initContainers, containers string
		keep                                    bool
	}{
		{"running", "Running", "", running, true},
		{"running with old terminated container", "Running", "", terminated(time.Hour), true},
		{"pending", "Pending", "", waiting, true},
		{"pending without container status", "Pending", "", "", true},
		{"just succeeded", "Succeeded", "", terminated(time.Minute), true},
		{"just failed", "Failed", "", terminated(time.Minute), true},
		{"within expiration", "Succeeded", "", terminated(15*time.Minute - time.Second), true},
		{"past expiration", "Succeeded", "", terminated(15*time.Minute + time.Second), false},
		{"long failed", "Failed", "", terminated(time.Hour), false},
		{"one container just terminated", "Succeeded", "", terminated(time.Hour) + "," + terminated(time.Minute), true},
		{"all containers expired", "Succeeded", "", terminated(time.Hour) + "," + terminated(2*time.Hour), false},
		{"unknown finish time", "Failed", "", `{"containerID":"containerd://target","state":{"terminated":{"finishedAt":null}}}`, true},
		{"sidecar terminated after containers", "Succeeded", terminated(885 * time.Second), terminated(905 * time.Second), true},
		{"sidecar still running", "Succeeded", running, terminated(time.Hour), true},
		{"init container just failed", "Failed", terminated(5 * time.Second), "", true},
		{"init container just failed with unstarted container", "Failed", terminated(5 * time.Second), unstarted, true},
		{"init container long failed", "Failed", terminated(time.Hour), "", false},
		{"init container long failed with unstarted container", "Failed", terminated(time.Hour), unstarted, false},
		{"init and regular containers expired", "Succeeded", terminated(2 * time.Hour), terminated(time.Hour), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pu := newPodUnmarshaller(15 * time.Minute)
			pu.timeNowFunction = func() time.Time { return now }

			// The trailing running pod checks that filtering does not disturb its neighbours.
			data := fmt.Sprintf(`{"kind":"PodList","items":[
				{"metadata":{"name":"target"},"status":{"phase":%q,"initContainerStatuses":[%s],"containerStatuses":[%s]}},
				{"metadata":{"name":"other"},"status":{"phase":"Running"}}
			]}`, tc.phase, tc.initContainers, tc.containers)
			var pods kubernetes.PodList
			if err := pu.unmarshal([]byte(data), &pods); err != nil {
				t.Fatal(err)
			}

			var got []string
			for _, pod := range pods.Items {
				got = append(got, pod.Metadata.Name)
			}
			want := []string{"other"}
			if tc.keep {
				want = []string{"target", "other"}
			}
			if !slices.Equal(got, want) {
				t.Errorf("got pods %v, want %v", got, want)
			}
		})
	}
}

func TestPodUnmarshallerKeepsTerminatedPodsWhenExpirationDisabled(t *testing.T) {
	data := `{"items":[{"status":{"phase":"Succeeded","containerStatuses":[{"containerID":"containerd://target","state":{"terminated":{"finishedAt":"2001-01-01T00:00:00Z"}}}]}}]}`
	var pods kubernetes.PodList
	if err := newPodUnmarshaller(0).unmarshal([]byte(data), &pods); err != nil {
		t.Fatal(err)
	}
	if len(pods.Items) != 1 {
		t.Errorf("got %d pods, want 1", len(pods.Items))
	}
}

func TestPodUnmarshallerRejectsNullPodList(t *testing.T) {
	var pods kubernetes.PodList
	if err := newPodUnmarshaller(15*time.Minute).unmarshal([]byte(`{"items":null}`), &pods); err == nil {
		t.Error("null pod list accepted")
	}
	if err := newPodUnmarshaller(15*time.Minute).unmarshal([]byte(`{"items":[]}`), &pods); err != nil {
		t.Errorf("empty pod list rejected: %v", err)
	}
}
