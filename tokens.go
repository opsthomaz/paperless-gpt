package main

import (
	"bytes"
	"fmt"
	"text/template"

	"github.com/tmc/langchaingo/llms"
)

// promptTokenSafetyMargin is a small buffer (in tokens) added to the measured
// prompt size. The prompt is measured by rendering the template with empty
// content, so the margin absorbs minor tokenization differences between that
// render and the final prompt.
const promptTokenSafetyMargin = 10

// getAvailableTokensForContent calculates how many tokens are available for content
// by rendering the template with empty content and counting tokens
func getAvailableTokensForContent(tmpl *template.Template, data map[string]interface{}) (int, error) {
	if tokenLimit <= 0 {
		return -1, nil // No limit when disabled
	}

	// Create a copy of data and set "Content" to empty
	templateData := make(map[string]interface{})
	for k, v := range data {
		templateData[k] = v
	}
	templateData["Content"] = ""

	// Execute template with empty content
	var promptBuffer bytes.Buffer
	if err := tmpl.Execute(&promptBuffer, templateData); err != nil {
		return 0, fmt.Errorf("error executing template: %w", err)
	}

	// Count tokens in prompt template
	promptTokens := getTokenCount(promptBuffer.String())
	log.Debugf("Prompt template uses %d tokens", promptTokens)

	// Add safety margin for prompt tokens
	promptTokens += promptTokenSafetyMargin

	// Calculate available tokens for content
	availableTokens := tokenLimit - promptTokens
	if availableTokens < 0 {
		return 0, fmt.Errorf("prompt template exceeds token limit")
	}
	return availableTokens, nil
}

// getTokenCount returns the estimated number of tokens in content for the
// configured llmModel, using langchaingo's CountTokens.
//
// Note: CountTokens uses the tiktoken (OpenAI) tokenizer. For non-OpenAI models
// (Anthropic, Gemini, Ollama, ...) it falls back to a GPT-2 encoding, so the
// count is only approximate for those providers.
func getTokenCount(content string) int {
	return llms.CountTokens(llmModel, content)
}

// truncateContentByTokens truncates the content so that its token count does not exceed availableTokens.
// This implementation uses a binary search on runes to find the longest prefix whose token count is within the limit.
// If availableTokens is negative, or the global token limit is disabled, the original content is returned unchanged.
func truncateContentByTokens(content string, availableTokens int) (string, error) {
	if availableTokens < 0 || tokenLimit <= 0 {
		return content, nil
	}
	if getTokenCount(content) <= availableTokens {
		return content, nil
	}

	// Convert content to runes for safe slicing.
	runes := []rune(content)
	low := 0
	high := len(runes)
	validCut := 0

	for low <= high {
		mid := (low + high) / 2
		substr := string(runes[:mid])
		if getTokenCount(substr) <= availableTokens {
			validCut = mid
			low = mid + 1
		} else {
			high = mid - 1
		}
	}

	truncated := string(runes[:validCut])
	// Final verification
	if getTokenCount(truncated) > availableTokens {
		return "", fmt.Errorf("truncated content still exceeds the available token limit")
	}
	return truncated, nil
}
