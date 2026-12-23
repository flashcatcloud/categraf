//go:build !no_logs

package containers

import (
	"errors"
	"testing"
)

func TestSplitImageName(t *testing.T) {
	for _, tc := range []struct {
		image, long, short, tag string
		err                     error
	}{
		{"", "", "", "", ErrEmptyImage},
		{"sha256:abc", "", "", "", ErrImageIsSha256},
		{"nginx", "nginx", "nginx", "", nil},
		{"nginx:1.27", "nginx", "nginx", "1.27", nil},
		{"nginx:", "nginx", "nginx", "", nil},
		{":1.27", "", "", "1.27", nil},
		{"library/nginx:1.27", "library/nginx", "nginx", "1.27", nil},
		{"registry:5000/team/app", "registry:5000/team/app", "app", "", nil},
		{"registry:5000/team/app:v1", "registry:5000/team/app", "app", "v1", nil},
		{"registry:5000/team/app:v1@sha256:abc", "registry:5000/team/app", "app", "v1", nil},
		{"team/app@sha256:abc", "team/app", "app", "", nil},
		{"@sha256:abc", "@sha256", "@sha256", "abc", nil},
		{"team/", "team/", "", "", nil},
		{"/app", "/app", "app", "", nil},
	} {
		long, short, tag, err := SplitImageName(tc.image)
		if long != tc.long || short != tc.short || tag != tc.tag || !errors.Is(err, tc.err) {
			t.Errorf("SplitImageName(%q) = %q, %q, %q, %v; want %q, %q, %q, %v", tc.image, long, short, tag, err, tc.long, tc.short, tc.tag, tc.err)
		}
	}
}
