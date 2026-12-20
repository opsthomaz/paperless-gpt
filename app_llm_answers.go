package main

import (
	"errors"
	"fmt"
	"strings"

	"paperless-gpt/internal/llmerrors"

	"github.com/tmc/langchaingo/llms"
)

// errUnusableAnswer marks an LLM answer that is not a value for the field it
// was asked for: several lines, a paragraph, a refusal written as text. The
// field then gets no suggestion.
var errUnusableAnswer = errors.New("the model's answer is not usable for this field")

// llmAnswer returns the text of a completion. It refuses a completion that
// was cut off at the output limit or declined, whatever text it carries:
// providers report both through llmerrors, and the stop reason is checked
// here as well so that a provider that only sets it cannot slip partial text
// through as an answer.
func llmAnswer(completion *llms.ContentResponse) (string, error) {
	if completion == nil || len(completion.Choices) == 0 || completion.Choices[0] == nil {
		return "", errors.New("the LLM returned no answer")
	}
	choice := completion.Choices[0]
	switch strings.ToLower(strings.TrimSpace(choice.StopReason)) {
	case "max_tokens", "length", "max_output_tokens", "model_context_window_exceeded":
		return "", fmt.Errorf("%w (stop reason %q)", llmerrors.ErrTruncated, choice.StopReason)
	case "refusal", "content_filter", "safety":
		return "", fmt.Errorf("%w (stop reason %q)", llmerrors.ErrRefused, choice.StopReason)
	}
	return choice.Content, nil
}

// isFieldFailure reports whether err is about one field of one document:
// the model's output for it was cut off, the model declined, or what it
// wrote is not a value. The other fields of the document are not affected.
// Every other error (the account, the service, the network, a cancelled
// request) is about more than the field and ends the document's run.
func isFieldFailure(err error) bool {
	return errors.Is(err, llmerrors.ErrTruncated) || errors.Is(err, llmerrors.ErrRefused) || errors.Is(err, errUnusableAnswer)
}

// describeFieldFailure is the entry for DocumentSuggestion.FailedFields.
func describeFieldFailure(field string, err error) string {
	switch {
	case errors.Is(err, llmerrors.ErrTruncated):
		return field + ": the model's answer was cut off"
	case errors.Is(err, llmerrors.ErrRefused):
		return field + ": the model declined to answer"
	default:
		return field + ": the model's answer was not usable"
	}
}

// isBlacklistedName reports whether name is on the blacklist, comparing the
// way existing names are matched.
func isBlacklistedName(name string, blacklist []string) bool {
	key := NormalizeNameKey(name)
	if key == "" {
		return false
	}
	for _, entry := range blacklist {
		if NormalizeNameKey(entry) == key {
			return true
		}
	}
	return false
}

// plausibleNewTagName reports whether text the model returned as a tag may
// be created as a new tag: a short label, not a refusal and not a word for
// "none".
func plausibleNewTagName(tag string) bool {
	if isNoMatchAnswer(tag) || looksLikeRefusal(tag) {
		return false
	}
	if len(strings.Fields(tag)) > 6 {
		return false
	}
	if strings.HasSuffix(tag, ".") {
		words := strings.Fields(tag)
		return isAbbreviationToken(words[len(words)-1])
	}
	return !strings.ContainsAny(tag[len(tag)-1:], "?!:;")
}

// looksLikeApology reports whether text opens the way a refusal does.
func looksLikeApology(text string) bool {
	return startsWithPhrase(" "+NormalizeNameKey(text)+" ", apologyPhrases)
}
