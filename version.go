package main

import (
	"cmp"
	"fmt"
	"io"
	"os"
)

// version is the release this program is, once versionCommand has read it. The build
// can write it in with -ldflags "-X main.version=<tag>"; without either it is "dev".
var version = "dev"

// versionCommand reads the version, which an image can also carry in BUILD_VERSION
// because it is built and tested before it has one. It answers `plex-exporter version` and
// reports whether that was asked.
func versionCommand(args []string, out io.Writer) (asked bool) {
	version = cmp.Or(os.Getenv("BUILD_VERSION"), version)
	if len(args) != 1 || args[0] != "version" {
		return false
	}
	_, _ = fmt.Fprintln(out, version)
	return true
}
