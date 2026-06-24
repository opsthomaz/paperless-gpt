// Package textsanitize cleans raw LLM output before it is used as document
// content, stripping artifacts such as chain-of-thought reasoning blocks.
package textsanitize

import "strings"

// Reasoning-capable models wrap their chain-of-thought in these delimiters.
const (
	openThinkTag  = "<think>"
	closeThinkTag = "</think>"
)

// StripReasoning removes chain-of-thought reasoning wrapped in <think> and
// </think> tags, returning only the post-reasoning answer with surrounding
// whitespace trimmed.
//
// It tolerates malformed or unbalanced tags:
//   - A well-formed <think>...</think> block, including its inner text, is dropped.
//   - A dangling <think> with no matching close discards everything after it.
//   - An orphan </think> with no preceding <think> discards everything before it,
//     which handles models that emit reasoning first without an opening tag.
func StripReasoning(content string) string {
	if content == "" {
		return ""
	}

	var builder strings.Builder
	builder.Grow(len(content))

	remaining := content
	for len(remaining) > 0 {
		openIdx := strings.Index(remaining, openThinkTag)
		closeIdx := strings.Index(remaining, closeThinkTag)

		switch {
		case openIdx == -1 && closeIdx == -1:
			builder.WriteString(remaining)
			remaining = ""
		case closeIdx != -1 && (openIdx == -1 || closeIdx < openIdx):
			builder.Reset()
			remaining = remaining[closeIdx+len(closeThinkTag):]
		case openIdx != -1 && (closeIdx == -1 || openIdx < closeIdx):
			builder.WriteString(remaining[:openIdx])
			remaining = remaining[openIdx+len(openThinkTag):]
			nextClose := strings.Index(remaining, closeThinkTag)
			if nextClose == -1 {
				remaining = ""
			} else {
				remaining = remaining[nextClose+len(closeThinkTag):]
			}
		}
	}

	return strings.TrimSpace(builder.String())
}
