package main

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func lookupEnvForTest(name string) (string, bool) { return os.LookupEnv(name) }

// validControlTags are the defaults, with OCR tagging on.
func validControlTags() controlTags {
	return controlTags{
		Manual:          "paperless-gpt",
		Auto:            "paperless-gpt-auto",
		AutoOCR:         "paperless-gpt-ocr-auto",
		Fail:            "paperless-gpt-failed",
		AutoComplete:    defaultAutoTagComplete,
		OCRComplete:     "paperless-gpt-ocr-complete",
		OCRCompleteUsed: true,
	}
}

func envFrom(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// The settings production runs with, and the ones it will add.
func TestStartupValidationAcceptsTheProductionConfiguration(t *testing.T) {
	findings := validateStartupConfig(envFrom(map[string]string{
		"PAPERLESS_BASE_URL":          "http://webserver:8000",
		"PAPERLESS_PUBLIC_URL":        "https://paperless.example.com",
		"LLM_PROVIDER":                "anthropic",
		"VISION_LLM_PROVIDER":         "anthropic",
		"OCR_PROCESS_MODE":            "image",
		"OCR_LIMIT_PAGES":             "0",
		"OCR_DEGENERATE_RETRIES":      "0",
		"BACKGROUND_DOCUMENT_TIMEOUT": "0",
		"IMAGE_JPEG_QUALITY":          "92",
		"IMAGE_MAX_PIXEL_DIMENSION":   "2300",
		"CREATE_NEW_TAGS":             "true",
		"TOKEN_LIMIT":                 "0",
	}), validControlTags())

	assert.Empty(t, findings.Errors)
	assert.Empty(t, findings.Warnings)
}

func TestStartupValidationAcceptsAnEmptyEnvironment(t *testing.T) {
	findings := validateStartupConfig(envFrom(nil), validControlTags())
	assert.Empty(t, findings.Errors)
	assert.Empty(t, findings.Warnings)
}

func TestStartupValidationRejectsUnreadableValues(t *testing.T) {
	cases := []struct {
		name, value string
		wantError   bool
	}{
		// Read only when OCR is enabled; checked regardless.
		{"OCR_LIMIT_PAGES", "none", true},
		{"OCR_LIMIT_PAGES", "-1", true},
		{"OCR_LIMIT_PAGES", "5 pages", true},
		{"OCR_LIMIT_PAGES", "0", false},
		{"OCR_LIMIT_PAGES", " 12 ", false},
		{"OCR_MAX_RETRIES", "three", true},
		{"OCR_MAX_RETRIES", "-2", true},
		{"OCR_MAX_RETRIES", "0", false},
		{"BACKGROUND_DOCUMENT_MAX_FAILURES", "x", true},
		{"AUTO_TAG_MAX_RETRIES", "1.5", true},
		{"TOKEN_LIMIT", "8k", true},
		{"TOKEN_LIMIT", "-1", true},
		{"TOKEN_LIMIT", "8000", false},
		{"LLM_MAX_RETRIES", "many", true},
		{"VISION_LLM_MAX_RETRIES", "-1", true},
		{"VISION_LLM_MAX_TOKENS", "16k", true},
		{"VISION_LLM_MAX_TOKENS", "16000", false},
		{"OCR_DEGENERATE_RETRIES", "off", true},
		{"SUGGESTION_WORKERS", "0", true},
		{"SUGGESTION_WORKERS", "2", false},
		{"SUGGESTION_JOB_TIMEOUT_SECONDS", "5m", true},
		{"CLAUDE_CODE_MAX_TURNS", "0", true},
		{"IMAGE_MAX_PIXEL_DIMENSION", "2300px", true},
		{"IMAGE_MAX_PIXEL_DIMENSION", "0", false},
		{"IMAGE_JPEG_QUALITY", "101", true},
		{"IMAGE_JPEG_QUALITY", "high", true},
		{"IMAGE_JPEG_QUALITY", "92", false},
		{"LLM_REQUESTS_PER_MINUTE", "fast", true},
		{"LLM_REQUESTS_PER_MINUTE", "NaN", true},
		{"LLM_REQUESTS_PER_MINUTE", "0", false},
		{"VISION_LLM_REQUESTS_PER_MINUTE", "7.5", false},
		{"VISION_LLM_TEMPERATURE", "warm", true},
		{"VISION_LLM_TEMPERATURE", "-0.1", true},
		{"VISION_LLM_TEMPERATURE", "1.0", false},

		// Durations.
		{"BACKGROUND_DOCUMENT_TIMEOUT", "0", false},
		{"BACKGROUND_DOCUMENT_TIMEOUT", "900", false},
		{"BACKGROUND_DOCUMENT_TIMEOUT", "15m", false},
		{"BACKGROUND_DOCUMENT_TIMEOUT", "15 minutes", true},
		{"BACKGROUND_DOCUMENT_TIMEOUT", "-5m", true},
		{"PAPERLESS_HTTP_TIMEOUT", "0", false},
		{"PAPERLESS_HTTP_TIMEOUT", "5m", false},
		{"PAPERLESS_HTTP_TIMEOUT", "300", true}, // no unit: not read as seconds here
		{"LLM_BACKOFF_MAX_WAIT", "30s", false},
		{"LLM_BACKOFF_MAX_WAIT", "30", true},
		{"VISION_LLM_BACKOFF_MAX_WAIT", "soon", true},
		{"CLAUDE_CODE_TIMEOUT", "180s", false},
		{"CLAUDE_CODE_TIMEOUT", "3 min", true},
		{"SHUTDOWN_TIMEOUT", "25s", false},
		{"SHUTDOWN_TIMEOUT", "0", true},
		{"SHUTDOWN_TIMEOUT", "30", true},
		{"SHUTDOWN_TIMEOUT", "-1s", true},

		// Fixed sets of values.
		{"LLM_PROVIDER", "anthropic", false},
		{"LLM_PROVIDER", "claudecode", false},
		{"LLM_PROVIDER", "Anthropic", true},
		{"LLM_PROVIDER", "claude", true},
		{"VISION_LLM_PROVIDER", "gpt", true},
		{"OCR_PROCESS_MODE", "image", false},
		{"OCR_PROCESS_MODE", "whole_pdf", false},
		{"OCR_PROCESS_MODE", "PDF", true},
		{"OCR_PROCESS_MODE", "images", true},
		{"PDF_UPLOAD_MODE", "replace", true},
		{"PDF_UPLOAD_MODE", "version", false},

		// URLs.
		{"PAPERLESS_PUBLIC_URL", "https://paperless.example.com", false},
		{"PAPERLESS_PUBLIC_URL", "https://example.com/paperless/", false},
		{"PAPERLESS_PUBLIC_URL", "paperless.example.com", true},
		{"PAPERLESS_PUBLIC_URL", "/paperless", true},
		{"PAPERLESS_PUBLIC_URL", "//paperless.example.com", true},
		{"PAPERLESS_PUBLIC_URL", "ftp://paperless.example.com", true},
		{"PAPERLESS_PUBLIC_URL", "javascript:alert(1)", true},
		{"PAPERLESS_PUBLIC_URL", "https://", true},
		{"PAPERLESS_PUBLIC_URL", "https://paperless.example.com/?next=x", true},
		{"PAPERLESS_BASE_URL", "http://webserver:8000", false},
		{"PAPERLESS_BASE_URL", "webserver:8000", true},
	}
	for _, tc := range cases {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			env := map[string]string{"PAPERLESS_PUBLIC_URL": "https://paperless.example.com"}
			env[tc.name] = tc.value
			findings := validateStartupConfig(envFrom(env), validControlTags())
			if !tc.wantError {
				assert.Empty(t, findings.Errors)
				return
			}
			require.Len(t, findings.Errors, 1)
			assert.Contains(t, findings.Errors[0], tc.name, "the message names the setting")
		})
	}
}

// Every problem is reported in one go, not one per restart.
func TestStartupValidationListsAllProblems(t *testing.T) {
	findings := validateStartupConfig(envFrom(map[string]string{
		"OCR_LIMIT_PAGES":      "all",
		"OCR_PROCESS_MODE":     "Image",
		"PAPERLESS_PUBLIC_URL": "paperless.example.com",
	}), validControlTags())
	assert.Len(t, findings.Errors, 3)
}

func TestStartupValidationDoesNotPrintCredentialsInURLs(t *testing.T) {
	findings := validateStartupConfig(envFrom(map[string]string{
		"PAPERLESS_BASE_URL":   "http://admin:hunter2@webserver:8000",
		"PAPERLESS_PUBLIC_URL": "ftp://admin:hunter2@paperless.example.com",
	}), validControlTags())
	require.Len(t, findings.Errors, 1)
	assert.NotContains(t, strings.Join(append(findings.Errors, findings.Warnings...), " "), "hunter2")

	findings = validateStartupConfig(envFrom(map[string]string{
		"PAPERLESS_BASE_URL": "http://admin:hunter2@webserver:8000",
	}), validControlTags())
	require.Len(t, findings.Warnings, 1)
	assert.Contains(t, findings.Warnings[0], "PAPERLESS_PUBLIC_URL is not set")
	assert.NotContains(t, findings.Warnings[0], "hunter2")
}

func TestStartupValidationWarnsAboutBooleansThatAreNotReadAsWritten(t *testing.T) {
	cases := []struct {
		name, value string
		wantWarning string
	}{
		{"PDF_UPLOAD", "True", "read as false"},
		{"PDF_UPLOAD", "1", "read as false"},
		{"PDF_UPLOAD", "true", ""},
		{"PDF_UPLOAD", "false", ""},
		{"PDF_REPLACE", "yes", "read as false"},
		{"AUTO_OCR_THEN_CLASSIFY", "on", "read as false"},
		{"AUTO_OCR_THEN_CLASSIFY", "TRUE", ""},
		{"AUTO_GENERATE_TITLE", "no", "read as true"},
		{"AUTO_GENERATE_TITLE", "0", "read as true"},
		{"AUTO_GENERATE_TITLE", "False", ""},
		{"CREATE_NEW_TAGS", "yes", "is ignored"},
		{"CREATE_NEW_TAGS", "1", ""},
		{"CREATE_NEW_TAGS", "true", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			findings := validateStartupConfig(envFrom(map[string]string{
				"PAPERLESS_PUBLIC_URL": "https://paperless.example.com",
				tc.name:                tc.value,
			}), validControlTags())
			assert.Empty(t, findings.Errors, "a boolean never stops the start")
			if tc.wantWarning == "" {
				assert.Empty(t, findings.Warnings)
				return
			}
			require.Len(t, findings.Warnings, 1)
			assert.Contains(t, findings.Warnings[0], tc.name)
			assert.Contains(t, findings.Warnings[0], tc.wantWarning)
		})
	}
}

func TestStartupValidationOfControlTags(t *testing.T) {
	env := envFrom(map[string]string{"PAPERLESS_PUBLIC_URL": "https://paperless.example.com"})
	cases := []struct {
		name         string
		change       func(*controlTags)
		wantErrors   []string
		wantWarnings []string
	}{
		{"defaults", func(*controlTags) {}, nil, nil},
		{"completion tag switched off", func(c *controlTags) { c.AutoComplete = "" }, nil, nil},
		{"empty trigger tag", func(c *controlTags) { c.Auto = "" }, []string{"AUTO_TAG is empty"}, nil},
		{"trigger tag of spaces", func(c *controlTags) { c.Manual = "  " }, []string{"MANUAL_TAG is empty"}, nil},
		{"tag with a trailing space", func(c *controlTags) { c.Fail = "failed " }, []string{"FAIL_TAG"}, nil},
		{"manual and auto tag equal", func(c *controlTags) { c.Auto = c.Manual }, []string{"MANUAL_TAG and AUTO_TAG"}, nil},
		{"auto and OCR tag equal, other letter case", func(c *controlTags) { c.AutoOCR = "Paperless-GPT-Auto" }, []string{"AUTO_TAG and AUTO_OCR_TAG"}, nil},
		{"completion tag equals a trigger: endless loop", func(c *controlTags) { c.AutoComplete = c.Auto }, []string{"AUTO_TAG and AUTO_TAG_COMPLETE"}, nil},
		{"OCR-complete tag equals the OCR trigger", func(c *controlTags) { c.OCRComplete = c.AutoOCR }, []string{"AUTO_OCR_TAG and PDF_OCR_COMPLETE_TAG"}, nil},
		{"fail tag equals a trigger", func(c *controlTags) { c.Fail = c.Manual }, []string{"MANUAL_TAG and FAIL_TAG"}, nil},
		{"two outcome tags equal: only a warning", func(c *controlTags) { c.AutoComplete = c.Fail }, nil, []string{"FAIL_TAG and AUTO_TAG_COMPLETE"}},
		{"OCR-complete tag not in use is not compared", func(c *controlTags) { c.OCRCompleteUsed = false; c.OCRComplete = c.AutoOCR }, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tags := validControlTags()
			tc.change(&tags)
			findings := validateStartupConfig(env, tags)
			require.Len(t, findings.Errors, len(tc.wantErrors), "%v", findings.Errors)
			for i, want := range tc.wantErrors {
				assert.Contains(t, findings.Errors[i], want)
			}
			require.Len(t, findings.Warnings, len(tc.wantWarnings), "%v", findings.Warnings)
			for i, want := range tc.wantWarnings {
				assert.Contains(t, findings.Warnings[i], want)
			}
		})
	}
}

// AUTO_TAG_COMPLETE set to nothing switches the completion tag off. Only a
// variable that is not there at all gives the default.
func TestResolveAutoTagComplete(t *testing.T) {
	cases := []struct {
		name  string
		value string
		set   bool
		want  string
	}{
		{"unset", "", false, defaultAutoTagComplete},
		{"set and empty", "", true, ""},
		{"set to spaces", "   ", true, ""},
		{"set to a pair of double quotes", `""`, true, ""},
		{"set to a pair of single quotes", `''`, true, ""},
		{"set to a name", "done", true, "done"},
		{"set to the default name", defaultAutoTagComplete, true, defaultAutoTagComplete},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveAutoTagComplete(tc.value, tc.set)
			assert.Equal(t, tc.want, got)

			// What an automatically processed document then gets.
			_, add := handoverTags(got, true, autoTag, nil)
			if tc.want == "" {
				assert.Empty(t, add, "no completion tag is added")
			} else {
				assert.Equal(t, []string{tc.want}, add)
			}
		})
	}
}

// The same through the real environment and the startup code that reads it.
func TestEmptyAutoTagCompleteEnvDisablesTheTag(t *testing.T) {
	previous := autoTagComplete
	t.Cleanup(func() { autoTagComplete = previous })

	t.Setenv("AUTO_TAG_COMPLETE", "")
	autoTagComplete = resolveAutoTagComplete(lookupEnvForTest("AUTO_TAG_COMPLETE"))
	assert.Equal(t, "", autoTagComplete)
	assert.NotContains(t, systemTags(), defaultAutoTagComplete)
	assert.NotContains(t, systemTags(), "")

	_, add := handoverTags(autoTagComplete, true, autoTag, nil)
	assert.Empty(t, add)
}

// The limits that are parsed inline only when OCR is enabled at startup are
// read the same way for the case that OCR is switched on later.
func TestOCRLimitsFromEnv(t *testing.T) {
	cases := []struct {
		name        string
		env         map[string]string
		wantPages   int
		wantRetries int
	}{
		{"nothing set: the defaults, not zero", nil, 5, 3},
		{"production: no page limit", map[string]string{"OCR_LIMIT_PAGES": "0"}, 0, 3},
		{"both set", map[string]string{"OCR_LIMIT_PAGES": "12", "OCR_MAX_RETRIES": "7"}, 12, 7},
		{"retries switched off", map[string]string{"OCR_MAX_RETRIES": "0"}, 5, 0},
		{"deprecated alias", map[string]string{"BACKGROUND_DOCUMENT_MAX_FAILURES": "4"}, 5, 4},
		{"the new name wins over the alias", map[string]string{"OCR_MAX_RETRIES": "2", "BACKGROUND_DOCUMENT_MAX_FAILURES": "9"}, 5, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pages, retries := ocrLimitsFromEnv(envFrom(tc.env))
			assert.Equal(t, tc.wantPages, pages)
			assert.Equal(t, tc.wantRetries, retries)
		})
	}
}
