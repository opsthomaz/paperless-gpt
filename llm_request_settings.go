package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"paperless-gpt/internal/anthropicllm"
	"paperless-gpt/internal/claudecode"
	"paperless-gpt/internal/llmusage"

	"github.com/sirupsen/logrus"
	"github.com/tmc/langchaingo/llms"
)

const (
	// defaultLLMRequestTimeout bounds one classification request.
	defaultLLMRequestTimeout = 10 * time.Minute
	// defaultVisionLLMRequestTimeout bounds one OCR request. A dense page at a
	// high effort level takes longer than a classification answer.
	defaultVisionLLMRequestTimeout = 20 * time.Minute
)

// LLM call purposes, as they appear in the usage log.
const (
	llmPurposeClassification = "classification"
	llmPurposeOCR            = "ocr"
)

// llmRequestSettings are the per-request settings of the native Anthropic
// provider for one path (classification or OCR).
type llmRequestSettings struct {
	// Timeout bounds one request; zero means no bound.
	Timeout time.Duration
	// Effort is the output_config.effort level; empty sends none.
	Effort string
}

// loadLLMRequestSettings reads the request settings of one path from the
// environment:
//
//	LLM_REQUEST_TIMEOUT / VISION_LLM_REQUEST_TIMEOUT  Go duration, "0" disables (default 10m / 20m)
//	LLM_EFFORT / VISION_LLM_EFFORT                    low, medium, high, xhigh, max; empty sends none
func loadLLMRequestSettings(isVision bool) (llmRequestSettings, error) {
	settings := llmRequestSettings{Timeout: defaultLLMRequestTimeout}
	timeoutName, rawTimeout := "LLM_REQUEST_TIMEOUT", os.Getenv("LLM_REQUEST_TIMEOUT")
	effortName, rawEffort := "LLM_EFFORT", os.Getenv("LLM_EFFORT")
	if isVision {
		settings.Timeout = defaultVisionLLMRequestTimeout
		timeoutName, rawTimeout = "VISION_LLM_REQUEST_TIMEOUT", os.Getenv("VISION_LLM_REQUEST_TIMEOUT")
		effortName, rawEffort = "VISION_LLM_EFFORT", os.Getenv("VISION_LLM_EFFORT")
	}

	if raw := strings.TrimSpace(rawTimeout); raw != "" {
		timeout, err := parseRequestTimeout(raw)
		if err != nil {
			return settings, fmt.Errorf("invalid %s %q: %w", timeoutName, raw, err)
		}
		settings.Timeout = timeout
	}

	settings.Effort = strings.TrimSpace(rawEffort)
	if err := anthropicllm.ValidateEffort(settings.Effort); err != nil {
		return settings, fmt.Errorf("invalid %s: %w", effortName, err)
	}
	return settings, nil
}

// parseRequestTimeout parses a timeout setting: a Go duration such as "10m"
// or "90s", or "0" for no timeout.
func parseRequestTimeout(raw string) (time.Duration, error) {
	if raw == "0" {
		return 0, nil
	}
	timeout, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("expected a duration such as 10m or 90s, or 0 for no timeout")
	}
	if timeout < 0 {
		return 0, fmt.Errorf("a timeout cannot be negative")
	}
	return timeout, nil
}

// validateLLMEnvironment checks the LLM settings that are read when a
// provider is built, so a typo stops the service at startup with a clear
// message instead of failing the first document.
func validateLLMEnvironment() error {
	if _, err := loadLLMRequestSettings(false); err != nil {
		return err
	}
	if _, err := loadLLMRequestSettings(true); err != nil {
		return err
	}
	if _, err := claudecode.MaxConcurrentFromEnv(); err != nil {
		return err
	}
	return nil
}

// llmPurpose names what a path's calls are for.
func llmPurpose(isVision bool) string {
	if isVision {
		return llmPurposeOCR
	}
	return llmPurposeClassification
}

// anthropicOptions returns the provider options for one path: its request
// timeout, its effort level and the usage log.
func anthropicOptions(isVision bool) ([]anthropicllm.Option, error) {
	settings, err := loadLLMRequestSettings(isVision)
	if err != nil {
		return nil, err
	}
	return []anthropicllm.Option{
		anthropicllm.WithRequestTimeout(settings.Timeout),
		anthropicllm.WithEffort(settings.Effort),
		anthropicllm.WithUsage(llmPurpose(isVision), logLLMUsage),
	}, nil
}

// newAnthropicLLM builds the native Anthropic provider for one path with the
// settings of that path.
func newAnthropicLLM(model string, isVision bool) (*anthropicllm.Provider, error) {
	opts, err := anthropicOptions(isVision)
	if err != nil {
		return nil, err
	}
	return anthropicllm.New(model, os.Getenv("ANTHROPIC_API_KEY"), opts...)
}

// newClaudeCodeLLM builds the Claude Code CLI provider for one path.
func newClaudeCodeLLM(model string, isVision bool) *claudecode.Provider {
	return claudecode.NewFromEnv(model).WithUsage(llmPurpose(isVision), logLLMUsage)
}

// logLLMUsage writes one line per completed LLM call: who was asked, what it
// used and how long it took. The line carries no prompt and no answer text,
// so it is safe at info level, and the cost of a page or a document can be
// added up from the log.
func logLLMUsage(record llmusage.Record) {
	purpose := record.Purpose
	if purpose == "" {
		purpose = "unknown"
	}
	log.WithFields(logrus.Fields{
		"provider":                    record.Provider,
		"model":                       record.Model,
		"purpose":                     purpose,
		"input_tokens":                record.InputTokens,
		"output_tokens":               record.OutputTokens,
		"cache_creation_input_tokens": record.CacheCreationInputTokens,
		"cache_read_input_tokens":     record.CacheReadInputTokens,
		"stop_reason":                 record.StopReason,
		"duration_ms":                 record.Duration.Milliseconds(),
	}).Info("LLM call completed")
}

// wrapVisionLLMForOCR prepares the vision model the LLM OCR provider built:
// the native providers get the settings of the OCR path, and every model gets
// the VISION_LLM_REQUESTS_PER_MINUTE rate limit in front of it. The wrapper
// only limits the rate. It does not retry, because OCR retries pages itself.
func wrapVisionLLMForOCR(model llms.Model) llms.Model {
	switch provider := model.(type) {
	case *anthropicllm.Provider:
		// The settings were validated at startup; an error here would mean
		// they changed under the running process, and the provider then
		// keeps its defaults.
		if opts, err := anthropicOptions(true); err == nil {
			if configured, err := provider.With(opts...); err == nil {
				model = configured
			}
		}
	case *claudecode.Provider:
		model = provider.WithUsage(llmPurposeOCR, logLLMUsage)
	}
	return newRateLimitOnlyLLM(model, getRateLimitConfig(true).RequestsPerMinute)
}
