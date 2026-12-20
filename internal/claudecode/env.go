package claudecode

import (
	"os"
	"strings"
)

// envAllowList names the variables the CLI subprocess receives. Everything
// else in the application's environment stays out of it: the Paperless token,
// API keys of any provider, and the ANTHROPIC_* variables that would route
// the CLI to the metered API or another endpoint. A document page is
// untrusted input, so the process that reads it must hold no secret but its
// own login.
var envAllowList = map[string]bool{
	// Needed to run at all and to find the login.
	"PATH":    true,
	"HOME":    true,
	"USER":    true, // the macOS keychain lookup needs it
	"LOGNAME": true,
	"TMPDIR":  true,
	"TZ":      true,
	"LANG":    true,
	// Subscription login and CLI state.
	"CLAUDE_CONFIG_DIR":       true,
	"CLAUDE_CODE_OAUTH_TOKEN": true,
	// Switches the container image sets: no self-update, no telemetry.
	"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": true,
	"DISABLE_AUTOUPDATER":                      true,
	"DISABLE_TELEMETRY":                        true,
	"DISABLE_ERROR_REPORTING":                  true,
	"DO_NOT_TRACK":                             true,
	// Request tuning an operator may set for the CLI.
	"CLAUDE_CODE_MAX_OUTPUT_TOKENS": true,
	"CLAUDE_CODE_MAX_RETRIES":       true,
	"API_TIMEOUT_MS":                true,
	// Network: proxies and extra certificate authorities.
	"HTTP_PROXY":          true,
	"HTTPS_PROXY":         true,
	"NO_PROXY":            true,
	"ALL_PROXY":           true,
	"http_proxy":          true,
	"https_proxy":         true,
	"no_proxy":            true,
	"all_proxy":           true,
	"SSL_CERT_FILE":       true,
	"SSL_CERT_DIR":        true,
	"NODE_EXTRA_CA_CERTS": true,
}

// childEnv returns the environment for a CLI subprocess: the variables of
// envAllowList and the locale variables (LC_*), with the values they have in
// this process. Variables that are not set are not passed.
func childEnv() []string {
	src := os.Environ()
	out := make([]string, 0, len(envAllowList))
	for _, kv := range src {
		key, _, _ := strings.Cut(kv, "=")
		if envAllowList[key] || strings.HasPrefix(key, "LC_") {
			out = append(out, kv)
		}
	}
	return out
}
