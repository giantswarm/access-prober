package main

import (
	"runtime/debug"
	"testing"
)

func TestDriverVersion(t *testing.T) {
	info := func(v string) *debug.BuildInfo { return &debug.BuildInfo{Main: debug.Module{Version: v}} }
	cases := []struct {
		name, stamped string
		info          *debug.BuildInfo
		ok            bool
		want          string
	}{
		{"a version set with -X wins", "1.2.3", info("v9.9.9"), true, "1.2.3"},
		{"release tag", "dev", info("v0.1.0-rc.3"), true, "0.1.0-rc.3"},
		{"branch build", "dev", info("v0.0.0-20261210120000-abcdef123456"), true, "0.0.0-20261210120000-abcdef123456"},
		{"go run", "dev", info("(devel)"), true, "dev"},
		{"no version stamped", "dev", info(""), true, "dev"},
		{"no build info", "dev", nil, false, "dev"},
	}
	for _, c := range cases {
		if got := driverVersion(c.stamped, c.info, c.ok); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
