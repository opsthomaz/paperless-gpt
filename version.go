package main

import (
	"runtime/debug"
	"strings"
)

// Version information. The container build sets all three with
//
//	go build -ldflags "-X main.version=... -X main.commit=... -X main.buildDate=..."
//
// (see the Dockerfile). The values below are what an unstamped build has.
var (
	version   = "devVersion"
	buildDate = "devBuildDate"
	commit    = "devCommit"
)

func init() {
	if info, ok := debug.ReadBuildInfo(); ok {
		commit, buildDate = fillBuildInfoFromVCS(commit, buildDate, info.Settings)
	}
}

// isUnstamped reports whether a version value is a placeholder: the ones in
// this file, an empty value, or the "unknown" the container build passes when
// it was not told.
func isUnstamped(value string) bool {
	switch strings.TrimSpace(value) {
	case "", "unknown", "devVersion", "devBuildDate", "devCommit":
		return true
	default:
		return false
	}
}

// fillBuildInfoFromVCS replaces an unstamped commit and build date with what
// the Go toolchain recorded when the binary was built inside a git checkout
// (go build in a working copy). A build without the repository, such as the
// container build, records nothing and keeps the values it was given.
func fillBuildInfoFromVCS(commit, buildDate string, settings []debug.BuildSetting) (string, string) {
	var revision, revisionTime string
	modified := false
	for _, s := range settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.time":
			revisionTime = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	if isUnstamped(commit) && revision != "" {
		if len(revision) > 12 {
			revision = revision[:12]
		}
		if modified {
			revision += "-modified"
		}
		commit = revision
	}
	if isUnstamped(buildDate) && revisionTime != "" {
		// The time of the commit, not of the build: the only date recorded.
		buildDate = revisionTime + " (commit date)"
	}
	return commit, buildDate
}
