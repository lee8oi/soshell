package core

import "strings"

// Version is the soshell build version, sourced from the VERSION file
// embedded at build time (see main.go). The default suits `go run`
// from a source tree without customization; main overrides it.
//
// Scheme: dev increments bump the patch position per completed task
// (0.0.1, 0.0.2, ...); stable milestones bump the minor position
// (0.1.0, 0.2.0, ...) and are tagged and published as GitHub
// releases. Version 1.0.0 is reserved for the full-featured state.
var Version = "dev"

// SetVersion assigns the build version, trimming whitespace from the
// embedded file content.
func SetVersion(v string) {
	if s := strings.TrimSpace(v); s != "" {
		Version = s
	}
}
