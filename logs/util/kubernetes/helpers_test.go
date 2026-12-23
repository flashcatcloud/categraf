//go:build !no_logs

package kubernetes

import "testing"

func TestParseOwnerNames(t *testing.T) {
	for _, tc := range []struct{ name, deployment, cronJob string }{
		{"", "", ""},
		{"nodash", "", ""},
		{"-", "", ""},
		{"web-", "", ""},
		{"web-12", "", ""},
		{"-12345", "", ""},
		{"web-12345", "web", "web"},
		{"web-api-bcdf5", "web-api", ""},
		{"web-api-aaaaa", "", ""},
	} {
		if got := ParseDeploymentForReplicaSet(tc.name); got != tc.deployment {
			t.Errorf("ParseDeploymentForReplicaSet(%q) = %q, want %q", tc.name, got, tc.deployment)
		}
		if got := ParseCronJobForJob(tc.name); got != tc.cronJob {
			t.Errorf("ParseCronJobForJob(%q) = %q, want %q", tc.name, got, tc.cronJob)
		}
	}
}
