package main

import (
	"errors"
	"fmt"
	"strings"
	"text/template"
	"unicode"
	"unicode/utf8"

	"github.com/tmc/langchaingo/llms"
)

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
	emptyPrompt, err := renderPrompt(tmpl, templateData)
	if err != nil {
		return 0, fmt.Errorf("error executing template: %w", err)
	}

	// Count tokens in prompt template
	promptTokens, err := getTokenCount(emptyPrompt)
	if err != nil {
		return 0, fmt.Errorf("error counting tokens in prompt: %v", err)
	}
	log.Debugf("Prompt template uses %d tokens", promptTokens)

	// Add safety margin for prompt tokens
	promptTokens += 10

	// Calculate available tokens for content
	availableTokens := tokenLimit - promptTokens
	if availableTokens < 0 {
		return 0, fmt.Errorf("prompt template exceeds token limit")
	}
	return availableTokens, nil
}

func getTokenCount(content string) (int, error) {
	return llms.CountTokens(llmModel, content), nil
}

// truncateContentByTokens truncates the content so that its token count does not exceed availableTokens.
// This implementation uses a binary search on runes to find the longest prefix whose token count is within the limit.
// If availableTokens is 0 or negative, the original content is returned.
func truncateContentByTokens(content string, availableTokens int) (string, error) {
	if availableTokens < 0 || tokenLimit <= 0 {
		return content, nil
	}
	totalTokens, err := getTokenCount(content)
	if err != nil {
		return "", fmt.Errorf("error counting tokens: %v", err)
	}
	if totalTokens <= availableTokens {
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
		count, err := getTokenCount(substr)
		if err != nil {
			return "", fmt.Errorf("error counting tokens in substring: %v", err)
		}
		if count <= availableTokens {
			validCut = mid
			low = mid + 1
		} else {
			high = mid - 1
		}
	}

	truncated := string(runes[:validCut])
	// Final verification
	finalTokens, err := getTokenCount(truncated)
	if err != nil {
		return "", fmt.Errorf("error counting tokens in final truncated content: %v", err)
	}
	if finalTokens > availableTokens {
		return "", fmt.Errorf("truncated content still exceeds the available token limit")
	}
	return truncated, nil
}

// contentTruncationNotice is put at the end of document text that was cut to
// fit TOKEN_LIMIT. It is part of the content the prompt receives, so the
// model is told about the cut whatever the prompt template looks like.
const contentTruncationNotice = "\n\n[Document text shortened here; the rest is not shown.]"

// errNoRoomForContent is returned when the prompt alone uses up TOKEN_LIMIT.
// Sending the prompt without the document would get an answer about nothing.
var errNoRoomForContent = errors.New("TOKEN_LIMIT leaves no room for the document text in this prompt")

// trimToCharacterBoundary shortens cut, a prefix of content that ends between
// two code points, so that it does not end inside a character made of
// several code points (a letter followed by a combining accent).
func trimToCharacterBoundary(cut, content string) string {
	if len(cut) >= len(content) {
		return cut
	}
	next, _ := utf8.DecodeRuneInString(content[len(cut):])
	for len(cut) > 0 && (unicode.Is(unicode.M, next) || next == '\u200d') {
		last, size := utf8.DecodeLastRuneInString(cut)
		cut = cut[:len(cut)-size]
		next = last
	}
	return cut
}

// truncateContentWithNotice cuts content to availableTokens like
// truncateContentByTokens, and when it had to cut, ends the result with
// contentTruncationNotice. The cut is always between characters.
func truncateContentWithNotice(content string, availableTokens int) (string, bool, error) {
	fitted, err := truncateContentByTokens(content, availableTokens)
	if err != nil {
		return "", false, err
	}
	if len(fitted) == len(content) {
		return content, false, nil
	}

	noticeTokens, err := getTokenCount(contentTruncationNotice)
	if err != nil {
		return "", false, err
	}
	if availableTokens-noticeTokens <= 0 {
		return "", false, errNoRoomForContent
	}
	fitted, err = truncateContentByTokens(content, availableTokens-noticeTokens)
	if err != nil {
		return "", false, err
	}
	fitted = trimToCharacterBoundary(fitted, content)
	if strings.TrimSpace(fitted) == "" {
		return "", false, errNoRoomForContent
	}
	return fitted + contentTruncationNotice, true, nil
}

// fitContentIntoPrompt sets data["Content"] to the document text, shortened
// when the rendered prompt would otherwise exceed TOKEN_LIMIT, and
// data["ContentTruncated"] to whether it was shortened.
func fitContentIntoPrompt(tmpl *template.Template, data map[string]interface{}, content string) error {
	data["ContentTruncated"] = false
	availableTokens, err := getAvailableTokensForContent(tmpl, data)
	if err != nil {
		return fmt.Errorf("error calculating available tokens: %w", err)
	}
	fitted, truncated, err := truncateContentWithNotice(content, availableTokens)
	if err != nil {
		return fmt.Errorf("error truncating content: %w", err)
	}
	data["Content"] = fitted
	data["ContentTruncated"] = truncated
	return nil
}
