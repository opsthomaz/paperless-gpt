package main

// Build-time version metadata surfaced by printVersion and the /api/version
// endpoint. The values default to the "dev…" placeholder literals below and are
// substituted during the image build by the `sed -i` step in the Dockerfile,
// which rewrites devVersion / devBuildDate / devCommit with the VERSION /
// BUILD_DATE / COMMIT build args. Keep these literals in sync with that sed call.
var (
	version   = "devVersion"
	buildDate = "devBuildDate"
	commit    = "devCommit"
)
