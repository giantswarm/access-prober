package main

import (
	"runtime/debug"
	"strings"
)

// driverVersion returns the version the driver reports. A version set at link
// time with -X wins. Otherwise it is the module version Go stamps into every
// binary built from a git checkout: the tag for a release, a pseudo-version
// for a branch. Without either, it is the stamped default.
func driverVersion(stamped string, info *debug.BuildInfo, ok bool) string {
	if stamped != "dev" {
		return stamped
	}
	if !ok || info == nil {
		return stamped
	}
	v := info.Main.Version
	if v == "" || v == "(devel)" {
		return stamped
	}
	return strings.TrimPrefix(v, "v")
}
