package main

import (
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFillBuildInfoFromVCS(t *testing.T) {
	vcs := []debug.BuildSetting{
		{Key: "vcs", Value: "git"},
		{Key: "vcs.revision", Value: "0123456789abcdef0123456789abcdef01234567"},
		{Key: "vcs.time", Value: "2026-12-20T10:00:00Z"},
		{Key: "vcs.modified", Value: "false"},
	}

	commit, date := fillBuildInfoFromVCS("devCommit", "devBuildDate", vcs)
	assert.Equal(t, "0123456789ab", commit)
	assert.Equal(t, "2026-12-20T10:00:00Z (commit date)", date)

	commit, date = fillBuildInfoFromVCS("unknown", "unknown", vcs)
	assert.Equal(t, "0123456789ab", commit, "the placeholder of an unstamped container build is replaced too")
	assert.Contains(t, date, "2026-12-20")

	commit, date = fillBuildInfoFromVCS("abc1234", "2026-12-01T00:00:00Z", vcs)
	assert.Equal(t, "abc1234", commit, "values stamped by the build win")
	assert.Equal(t, "2026-12-01T00:00:00Z", date)

	dirty := append([]debug.BuildSetting{}, vcs...)
	dirty[3].Value = "true"
	commit, _ = fillBuildInfoFromVCS("devCommit", "devBuildDate", dirty)
	assert.Equal(t, "0123456789ab-modified", commit)

	commit, date = fillBuildInfoFromVCS("unknown", "unknown", nil)
	assert.Equal(t, "unknown", commit, "nothing recorded: nothing invented")
	assert.Equal(t, "unknown", date)
}
