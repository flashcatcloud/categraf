package dock

import "testing"

func TestParseImage(t *testing.T) {
	for _, tc := range []struct{ image, name, version string }{
		{"", "", "unknown"},
		{"nginx", "nginx", "unknown"},
		{"nginx:1.27", "nginx", "1.27"},
		{"nginx:", "nginx", ""},
		{":1.27", "", "1.27"},
		{"library/nginx:1.27", "library/nginx", "1.27"},
		{"localhost/nginx", "localhost/nginx", "unknown"},
		{"registry:5000/team/app", "registry:5000/team/app", "unknown"},
		{"registry:5000/team/app:v1", "registry:5000/team/app", "v1"},
		{"registry.example.com/app@sha256:abc", "registry.example.com/app@sha256", "abc"},
		{"/nginx:1.27", "/nginx", "1.27"},
		{"registry.example.com/", "registry.example.com/", "unknown"},
	} {
		if name, version := ParseImage(tc.image); name != tc.name || version != tc.version {
			t.Errorf("ParseImage(%q) = %q, %q; want %q, %q", tc.image, name, version, tc.name, tc.version)
		}
	}
}
