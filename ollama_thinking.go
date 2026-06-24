package main

import (
	"os"
	"strconv"
	"strings"

	"github.com/tmc/langchaingo/llms"
)

// parseOptionalBoolEnv parses an optional boolean environment variable into a
// tri-state result: it returns nil when the variable is unset, empty, or not a
// valid boolean, and otherwise a pointer to the parsed value. The nil case lets
// callers distinguish "not configured" from an explicit true/false.
func parseOptionalBoolEnv(key string) *bool {
	value, ok := os.LookupEnv(key)
	if !ok {
		return nil
	}

	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}

	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return nil
	}

	return &parsed
}

// resolveVisionOllamaThink returns the effective Ollama "thinking" setting for
// the vision model: the vision-specific override (VISION_OLLAMA_THINK) when set,
// otherwise the global text setting (OLLAMA_THINK).
func resolveVisionOllamaThink() *bool {
	if visionOllamaThink != nil {
		return visionOllamaThink
	}
	return ollamaThink
}

// ollamaThinkingCallOptions returns the langchaingo call options that toggle
// Ollama's "thinking" mode. It returns nil for non-Ollama providers or when
// think is nil (unset), so the option is only applied when explicitly
// configured. A non-nil think of true maps to ThinkingModeAuto, false to
// ThinkingModeNone.
func ollamaThinkingCallOptions(provider string, think *bool) []llms.CallOption {
	if strings.ToLower(provider) != "ollama" || think == nil {
		return nil
	}

	mode := llms.ThinkingModeNone
	if *think {
		mode = llms.ThinkingModeAuto
	}

	return []llms.CallOption{llms.WithThinkingMode(mode)}
}

// mainLLMCallOptions returns the call options for the main (text) LLM, derived
// from the configured provider and the OLLAMA_THINK setting.
func mainLLMCallOptions() []llms.CallOption {
	return ollamaThinkingCallOptions(llmProvider, ollamaThink)
}
