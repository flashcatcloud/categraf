package runtimex

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestFunctionName(t *testing.T) {
	for _, tc := range []struct {
		fn   any
		want string
	}{
		{fmt.Sprint, "Sprint"},                           // no slash in the package path
		{(*strings.Builder).String, "(*Builder).String"}, // dots after the package name
		{function, "function"},                           // flashcat.cloud/categraf/pkg/runtimex.function
	} {
		if got := string(function(reflect.ValueOf(tc.fn).Pointer())); got != tc.want {
			t.Errorf("function() = %q, want %q", got, tc.want)
		}
	}
	if got := string(function(0)); got != string(dunno) {
		t.Errorf("function(0) = %q, want %q", got, dunno)
	}
}
