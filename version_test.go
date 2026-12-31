package main

import (
	"strings"
	"testing"
)

func TestVersionCommand(t *testing.T) {
	for name, tc := range map[string]struct {
		built, carried, want string
	}{
		"of the build": {built: "v1.2.3", want: "v1.2.3"},
		"of the image": {built: "dev", carried: "v0.0.1-tried", want: "v0.0.1-tried"},
		"of neither":   {built: "dev", want: "dev"},
	} {
		t.Run(name, func(t *testing.T) {
			before := version
			t.Cleanup(func() { version = before })
			version = tc.built
			t.Setenv("BUILD_VERSION", tc.carried)
			var out strings.Builder
			if !versionCommand([]string{"version"}, &out) || out.String() != tc.want+"\n" {
				t.Errorf("version = %q, want %q", out.String(), tc.want)
			}
			out.Reset()
			if versionCommand(nil, &out) || versionCommand([]string{"health"}, &out) || out.Len() != 0 {
				t.Errorf("another start was taken for the command and said %q", out.String())
			}
			if version != tc.want {
				t.Errorf("version = %q in a start, want %q", version, tc.want)
			}
		})
	}
}
