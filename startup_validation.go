package main

import (
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Settings are read in many places, most of them leniently: a value that does
// not parse is replaced by the default, some with a warning in the log and
// some without. An operator who writes OCR_LIMIT_PAGES=none to lift the limit
// then gets a limit of five pages and no hint. The checks below run once at
// startup, over the whole environment, and stop the start with every problem
// listed. They do not replace the parsing where the values are used.
//
// Two rules decide between refusing to start and a warning:
//   - a value that cannot be read at all, or that makes documents loop through
//     processing (two control tags with the same name), stops the start;
//   - a value that is readable but probably not what was meant is a warning.

// startupFindings is the result of validating the configuration.
type startupFindings struct {
	Errors   []string
	Warnings []string
}

func (f *startupFindings) errorf(format string, args ...any) {
	f.Errors = append(f.Errors, fmt.Sprintf(format, args...))
}

func (f *startupFindings) warnf(format string, args ...any) {
	f.Warnings = append(f.Warnings, fmt.Sprintf(format, args...))
}

// controlTags are the tag names paperless-gpt watches for and writes, after
// defaults were applied.
type controlTags struct {
	Manual          string // MANUAL_TAG
	Auto            string // AUTO_TAG
	AutoOCR         string // AUTO_OCR_TAG
	Fail            string // FAIL_TAG
	AutoComplete    string // AUTO_TAG_COMPLETE; "" switches it off
	OCRComplete     string // PDF_OCR_COMPLETE_TAG
	OCRCompleteUsed bool   // PDF_OCR_TAGGING
}

func currentControlTags() controlTags {
	return controlTags{
		Manual:          manualTag,
		Auto:            autoTag,
		AutoOCR:         autoOcrTag,
		Fail:            failTag,
		AutoComplete:    autoTagComplete,
		OCRComplete:     pdfOCRCompleteTag,
		OCRCompleteUsed: pdfOCRTagging,
	}
}

// failOnInvalidStartupConfig logs the warnings and ends the process when the
// configuration has errors.
func failOnInvalidStartupConfig() {
	findings := validateStartupConfig(os.Getenv, currentControlTags())
	for _, warning := range findings.Warnings {
		log.Warn(warning)
	}
	if len(findings.Errors) > 0 {
		log.Fatalf("Invalid configuration, not starting. Fix these settings:\n  - %s", strings.Join(findings.Errors, "\n  - "))
	}
}

// validateStartupConfig checks the environment (through getenv) and the
// effective control tags.
func validateStartupConfig(getenv func(string) string, tags controlTags) startupFindings {
	var f startupFindings

	validateNumbers(getenv, &f)
	validateDurations(getenv, &f)
	validateChoices(getenv, &f)
	validateURLs(getenv, &f)
	validateBooleans(getenv, &f)
	validateControlTags(tags, &f)

	return f
}

// intSetting is an integer environment variable and the smallest value it
// accepts.
type intSetting struct {
	name string
	min  int
	hint string
}

var intSettings = []intSetting{
	// Read only once OCR is enabled; checked here whether it is or not.
	{"OCR_LIMIT_PAGES", 0, "0 means no limit"},
	{"OCR_MAX_RETRIES", 0, "0 means no limit"},
	{"BACKGROUND_DOCUMENT_MAX_FAILURES", 0, "deprecated alias of OCR_MAX_RETRIES"},
	{"AUTO_TAG_MAX_RETRIES", 0, "0 means no limit"},
	{"TOKEN_LIMIT", 0, "0 means no limit"},
	{"CORRESPONDENT_PROMPT_LIMIT", 0, "0 sends the full list"},
	{"LLM_MAX_RETRIES", 0, ""},
	{"VISION_LLM_MAX_RETRIES", 0, ""},
	{"VISION_LLM_MAX_TOKENS", 0, "0 means no limit"},
	{"OCR_DEGENERATE_RETRIES", 0, "0 switches the regeneration off"},
	{"SUGGESTION_WORKERS", 1, ""},
	{"SUGGESTION_JOB_TIMEOUT_SECONDS", 0, "0 means no timeout"},
	{"CLAUDE_CODE_MAX_TURNS", 1, ""},
	// Zero or less switches these limits off, so any integer is accepted.
	{"IMAGE_MAX_PIXEL_DIMENSION", math.MinInt, ""},
	{"IMAGE_MAX_TOTAL_PIXELS", math.MinInt, ""},
	{"IMAGE_MAX_RENDER_DPI", math.MinInt, ""},
	{"IMAGE_MAX_FILE_BYTES", math.MinInt, ""},
}

// floatSetting is a decimal environment variable with its accepted range.
type floatSetting struct {
	name     string
	min, max float64
}

var floatSettings = []floatSetting{
	// Zero or less switches rate limiting off.
	{"LLM_REQUESTS_PER_MINUTE", math.Inf(-1), math.Inf(1)},
	{"VISION_LLM_REQUESTS_PER_MINUTE", math.Inf(-1), math.Inf(1)},
	{"VISION_LLM_TEMPERATURE", 0, math.Inf(1)},
	{"OCR_DEGENERATE_RETRY_TEMPERATURE", 0, math.Inf(1)},
}

func validateNumbers(getenv func(string) string, f *startupFindings) {
	for _, s := range intSettings {
		raw := strings.TrimSpace(getenv(s.name))
		if raw == "" {
			continue
		}
		value, err := strconv.Atoi(raw)
		switch {
		case err != nil:
			f.errorf("%s=%q is not a whole number%s", s.name, raw, hintSuffix(s.hint))
		case value < s.min:
			f.errorf("%s=%q must be %d or more%s", s.name, raw, s.min, hintSuffix(s.hint))
		}
	}
	for _, s := range floatSettings {
		raw := strings.TrimSpace(getenv(s.name))
		if raw == "" {
			continue
		}
		value, err := strconv.ParseFloat(raw, 64)
		switch {
		case err != nil || math.IsNaN(value) || math.IsInf(value, 0):
			f.errorf("%s=%q is not a number", s.name, raw)
		case value < s.min || value > s.max:
			f.errorf("%s=%q is out of range", s.name, raw)
		}
	}
	if raw := strings.TrimSpace(getenv("IMAGE_JPEG_QUALITY")); raw != "" {
		if _, err := parseImageJPEGQuality(raw); err != nil {
			f.errorf("%v", err)
		}
	}
}

func hintSuffix(hint string) string {
	if hint == "" {
		return ""
	}
	return " (" + hint + ")"
}

// durationSetting is an environment variable holding a Go duration ("90s",
// "15m").
type durationSetting struct {
	name string
	// zeroDisables: "0" is accepted and switches the timeout off.
	zeroDisables bool
	// secondsAllowed: a bare whole number is read as seconds.
	secondsAllowed bool
	// positive: zero is an error, not just suspicious.
	positive bool
}

var durationSettings = []durationSetting{
	{name: "BACKGROUND_DOCUMENT_TIMEOUT", zeroDisables: true, secondsAllowed: true},
	{name: "PAPERLESS_HTTP_TIMEOUT", zeroDisables: true},
	{name: "LLM_BACKOFF_MAX_WAIT"},
	{name: "VISION_LLM_BACKOFF_MAX_WAIT"},
	{name: "CLAUDE_CODE_TIMEOUT"},
	{name: "SHUTDOWN_TIMEOUT", positive: true},
}

func validateDurations(getenv func(string) string, f *startupFindings) {
	for _, s := range durationSettings {
		raw := strings.TrimSpace(getenv(s.name))
		if raw == "" {
			continue
		}
		if s.secondsAllowed {
			if _, err := strconv.Atoi(raw); err == nil {
				continue // whole seconds; zero or less switches the timeout off
			}
		}
		if raw == "0" && s.zeroDisables {
			continue
		}
		value, err := time.ParseDuration(raw)
		switch {
		case err != nil:
			example := `write it like "90s" or "15m"`
			if s.zeroDisables {
				example += `, or "0" for no timeout`
			}
			f.errorf("%s=%q is not a duration (%s)", s.name, raw, example)
		case value < 0, value == 0 && s.positive:
			f.errorf("%s=%q must be a positive duration", s.name, raw)
		case value == 0 && !s.zeroDisables:
			f.warnf("%s=%q is zero, which is probably not what was meant", s.name, raw)
		}
	}
}

func validateChoices(getenv func(string) string, f *startupFindings) {
	for _, name := range []string{"LLM_PROVIDER", "VISION_LLM_PROVIDER"} {
		if raw := getenv(name); raw != "" && !isSupportedLLMProvider(raw) {
			f.errorf("%s=%q is not a known provider (openai, ollama, googleai, mistral, anthropic, claudecode; lower case)", name, raw)
		}
	}
	if raw := getenv("OCR_PROCESS_MODE"); raw != "" {
		switch raw {
		case "image", "pdf", "whole_pdf":
		default:
			f.errorf("OCR_PROCESS_MODE=%q is not a known mode (image, pdf, whole_pdf; lower case)", raw)
		}
	}
	if raw := strings.ToLower(strings.TrimSpace(getenv("PDF_UPLOAD_MODE"))); raw != "" && raw != PDFUploadModeNew && raw != PDFUploadModeVersion {
		f.errorf("PDF_UPLOAD_MODE=%q is not a known mode (%s, %s)", raw, PDFUploadModeNew, PDFUploadModeVersion)
	}
}

func validateURLs(getenv func(string) string, f *startupFindings) {
	base := strings.TrimSpace(getenv("PAPERLESS_BASE_URL"))
	if base != "" {
		if err := checkAbsoluteHTTPURL(base); err != nil {
			f.errorf("PAPERLESS_BASE_URL=%q %v", scrubURLUserinfo(base), err)
		}
	}
	public := strings.TrimSpace(getenv("PAPERLESS_PUBLIC_URL"))
	switch {
	case public != "":
		if err := checkAbsoluteHTTPURL(public); err != nil {
			f.errorf("PAPERLESS_PUBLIC_URL=%q %v", scrubURLUserinfo(public), err)
		}
	case base != "":
		f.warnf("PAPERLESS_PUBLIC_URL is not set: links to documents in the web app point at PAPERLESS_BASE_URL (%s). Set PAPERLESS_PUBLIC_URL to the address you open paperless-ngx with if a browser cannot reach that one.", scrubURLUserinfo(base))
	}
}

// checkAbsoluteHTTPURL accepts what a browser or an HTTP client can open:
// http or https, with a host, without query or fragment.
func checkAbsoluteHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("is not a URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("must start with http:// or https://")
	}
	if u.Hostname() == "" {
		return fmt.Errorf("has no host name")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("must not contain a query or fragment")
	}
	return nil
}

// Boolean settings are compared with the literal "true" (or "false") where
// they are read. Anything else, such as "yes", "1" or "True", is silently the
// default. Each list below names how its variables are read.
var (
	// On only for exactly "true".
	exactTrueSettings = []string{
		"PAPERLESS_INSECURE_SKIP_VERIFY", "CREATE_LOCAL_HOCR", "CREATE_LOCAL_PDF",
		"PDF_UPLOAD", "PDF_REPLACE", "PDF_COPY_METADATA", "PDF_OCR_TAGGING", "PDF_SKIP_EXISTING_OCR",
	}
	// On only for "true" in any letter case.
	foldTrueSettings = []string{
		"OCR_SKIP_FAILED_PAGES", "OCR_SKIP_FAILED_DOCUMENTS", "AUTO_OCR_THEN_CLASSIFY",
		"OCR_SKIP_DIGITAL_PAGES", "OPENROUTER_ENFORCE_ZDR",
	}
	// Off only for "false" in any letter case.
	foldFalseSettings = []string{
		"AUTO_GENERATE_TITLE", "AUTO_GENERATE_TAGS", "AUTO_GENERATE_CORRESPONDENTS",
		"AUTO_GENERATE_CREATED_DATE", "AUTO_GENERATE_DOCUMENT_TYPE",
	}
	// Read with strconv.ParseBool; anything it rejects counts as unset.
	parsedBoolSettings = []string{
		"CREATE_NEW_TAGS", "TAGS_AUTO_CREATE", "PRESERVE_EXISTING_METADATA", "ENABLE_AUTO_CUSTOM_FIELDS",
	}
)

func validateBooleans(getenv func(string) string, f *startupFindings) {
	for _, name := range exactTrueSettings {
		if raw := getenv(name); raw != "" && raw != "true" && raw != "false" {
			f.warnf("%s=%q is read as false: only the exact value \"true\" switches it on", name, raw)
		}
	}
	for _, name := range foldTrueSettings {
		if raw := strings.TrimSpace(getenv(name)); raw != "" && !strings.EqualFold(raw, "true") && !strings.EqualFold(raw, "false") {
			f.warnf("%s=%q is read as false: only \"true\" switches it on", name, raw)
		}
	}
	for _, name := range foldFalseSettings {
		if raw := getenv(name); raw != "" && !strings.EqualFold(raw, "true") && !strings.EqualFold(raw, "false") {
			f.warnf("%s=%q is read as true: only \"false\" switches it off", name, raw)
		}
	}
	for _, name := range parsedBoolSettings {
		if raw := strings.TrimSpace(getenv(name)); raw != "" {
			if _, err := strconv.ParseBool(raw); err != nil {
				f.warnf("%s=%q is neither true nor false and is ignored", name, raw)
			}
		}
	}
}

// validateControlTags checks the tags paperless-gpt reacts to and the tags it
// writes. Tag names are compared the way paperless-gpt matches them: without
// regard to letter case.
func validateControlTags(tags controlTags, f *startupFindings) {
	type namedTag struct {
		setting string
		value   string
		trigger bool // a document carrying it is picked up for processing
	}
	all := []namedTag{
		{"MANUAL_TAG", tags.Manual, true},
		{"AUTO_TAG", tags.Auto, true},
		{"AUTO_OCR_TAG", tags.AutoOCR, true},
		{"FAIL_TAG", tags.Fail, false},
	}
	// An empty AUTO_TAG_COMPLETE is the documented way to switch it off.
	if tags.AutoComplete != "" {
		all = append(all, namedTag{"AUTO_TAG_COMPLETE", tags.AutoComplete, false})
	}
	if tags.OCRCompleteUsed {
		all = append(all, namedTag{"PDF_OCR_COMPLETE_TAG", tags.OCRComplete, false})
	}

	for _, tag := range all {
		switch {
		case strings.TrimSpace(tag.value) == "":
			f.errorf("%s is empty: the tag needs a name", tag.setting)
		case tag.value != strings.TrimSpace(tag.value):
			f.errorf("%s=%q starts or ends with a space", tag.setting, tag.value)
		}
	}

	for i := 0; i < len(all); i++ {
		for j := i + 1; j < len(all); j++ {
			a, b := all[i], all[j]
			if strings.TrimSpace(a.value) == "" || !strings.EqualFold(strings.TrimSpace(a.value), strings.TrimSpace(b.value)) {
				continue
			}
			if a.trigger || b.trigger {
				// A tag that both starts processing and is written by it, or
				// that starts two kinds of processing, makes documents go
				// round in circles and pay for every pass.
				f.errorf("%s and %s are both %q: a tag that starts processing must not be used for anything else", a.setting, b.setting, a.value)
			} else {
				f.warnf("%s and %s are both %q: documents marked by one cannot be told from documents marked by the other", a.setting, b.setting, a.value)
			}
		}
	}
}

// Defaults of the OCR limits, as applied when OCR is enabled at startup.
const (
	defaultOCRLimitPages = 5
	defaultOCRMaxRetries = 3
)

// ocrLimitsFromEnv reads OCR_LIMIT_PAGES and OCR_MAX_RETRIES (with its
// deprecated alias BACKGROUND_DOCUMENT_MAX_FAILURES) the way the startup code
// does when OCR is enabled. The values were validated before, so one that
// does not parse here cannot occur; it gets the default all the same.
func ocrLimitsFromEnv(getenv func(string) string) (limitPages, maxRetries int) {
	limitPages = defaultOCRLimitPages
	if raw := strings.TrimSpace(getenv("OCR_LIMIT_PAGES")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 {
			limitPages = parsed
		}
	}

	maxRetries = defaultOCRMaxRetries
	raw := strings.TrimSpace(getenv("OCR_MAX_RETRIES"))
	if raw == "" {
		raw = strings.TrimSpace(getenv("BACKGROUND_DOCUMENT_MAX_FAILURES"))
	}
	if raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 {
			maxRetries = parsed
		}
	}
	return limitPages, maxRetries
}
