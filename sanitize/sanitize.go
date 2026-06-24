package sanitize

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
)

// Package-level pattern state. It is populated exactly once by Init (guarded by
// initOnce) and only read afterwards, so Sanitize is safe for concurrent use once
// Init has returned. initErr caches any compilation failure so every later call
// observes the same result.
var (
	literalPatterns []string
	regexPatterns   []*regexp.Regexp
	initOnce        sync.Once
	initErr         error
)

// Init compiles the sanitization patterns from the REMOVE_FROM_CONTENT (literal,
// comma-separated) and REMOVE_FROM_CONTENT_REGEX (regex, semicolon-separated)
// environment variables. It is idempotent: the work runs only on the first call
// and every call returns the same cached error, so it is safe to call repeatedly
// (e.g. once at startup and again lazily from Sanitize). It returns a non-nil
// error only when a configured regex fails to compile.
func Init() error {
	initOnce.Do(func() {
		// Parse literal patterns
		if literals := os.Getenv("REMOVE_FROM_CONTENT"); literals != "" {
			literalPatterns = parseCommaSeparated(literals)
		}

		// Parse regex patterns
		if regexStr := os.Getenv("REMOVE_FROM_CONTENT_REGEX"); regexStr != "" {
			patterns := parseSemicolonSeparated(regexStr)
			for _, pattern := range patterns {
				if pattern == "" {
					continue
				}
				re, err := regexp.Compile(pattern)
				if err != nil {
					initErr = fmt.Errorf("invalid regex pattern %q: %w", pattern, err)
					return
				}
				regexPatterns = append(regexPatterns, re)
			}
		}
	})
	return initErr
}

// parseCommaSeparated splits by comma, trims whitespace, and drops empty fields.
func parseCommaSeparated(s string) []string {
	parts := strings.Split(s, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

// parseSemicolonSeparated splits by semicolon, trims whitespace, and drops empty
// fields. Semicolon (rather than comma) is used so regex patterns may contain commas.
func parseSemicolonSeparated(s string) []string {
	parts := strings.Split(s, ";")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

// Sanitize removes every configured literal and regex pattern from content,
// returning the cleaned string. Literal patterns are applied first, then regex
// patterns, each replaced with the empty string.
//
// It fails closed: if pattern initialization reports an error, Sanitize returns
// an empty string rather than risk leaking unsanitized (potentially sensitive)
// content downstream. In practice main calls Init at startup and aborts on a bad
// pattern, so this path is not reached during normal operation.
func Sanitize(content string) string {
	if content == "" {
		return content
	}

	if err := Init(); err != nil {
		return ""
	}

	result := content

	// Remove literal patterns
	for _, pattern := range literalPatterns {
		result = strings.ReplaceAll(result, pattern, "")
	}

	// Remove regex patterns
	for _, re := range regexPatterns {
		result = re.ReplaceAllString(result, "")
	}

	return result
}
