// Package llmusage describes what one completed LLM call consumed, so the
// application can log it and the cost per page or per document can be
// measured from the logs. A record never holds prompt or answer text.
package llmusage

import "time"

// Record is the consumption of one LLM call that produced a response,
// including a response that was cut off or declined: those are billed too.
type Record struct {
	// Provider is the provider name ("anthropic", "claudecode").
	Provider string
	// Model is the model the call was made with.
	Model string
	// Purpose says what the call was for ("classification", "ocr"), or is
	// empty when the provider was not told.
	Purpose string
	// InputTokens and OutputTokens are the counts the provider reported.
	// Output tokens include thinking tokens.
	InputTokens  int
	OutputTokens int
	// CacheCreationInputTokens and CacheReadInputTokens are the prompt-cache
	// counts the provider reported; both are zero when it reported none.
	CacheCreationInputTokens int
	CacheReadInputTokens     int
	// StopReason is why the model stopped ("end_turn", "max_tokens",
	// "refusal", ...).
	StopReason string
	// Duration is the time the call took, from sending the request to the
	// end of the response.
	Duration time.Duration
}

// Func receives the record of each completed call. It must not block.
type Func func(Record)

// Report calls fn with record when fn is set.
func (fn Func) Report(record Record) {
	if fn != nil {
		fn(record)
	}
}
