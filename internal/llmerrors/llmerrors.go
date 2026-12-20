// Package llmerrors defines the error classes that LLM providers report and
// that the OCR and classification pipelines act on.
//
// Providers wrap their own errors with one of the sentinels below (using %w),
// so callers can decide with errors.Is instead of matching message text.
package llmerrors

import "errors"

var (
	// ErrTruncated means the model stopped because it reached the output
	// token limit. The text returned so far is incomplete and must not be
	// stored as if it were the whole answer.
	ErrTruncated = errors.New("model output was cut off at the output token limit")

	// ErrRefused means the model or a safety system declined the request.
	// Whatever text came back is not an answer to the request.
	ErrRefused = errors.New("model declined the request")

	// ErrAccount means the request failed for a reason tied to the account or
	// its configuration: invalid credentials, no credit, a usage limit that
	// will not clear within minutes, or a model the account cannot use.
	// Retrying the same document cannot help, and the failure says nothing
	// about the document.
	ErrAccount = errors.New("the LLM account or configuration rejected the request")

	// ErrTransient means the request failed for a reason that is expected to
	// clear on its own: rate limiting, an overloaded or unavailable service,
	// a timeout or a dropped connection. Retrying after a wait is reasonable.
	ErrTransient = errors.New("temporary LLM service failure")
)

// IsDocumentIndependent reports whether err says nothing about the document
// being processed, so it must not count against that document.
func IsDocumentIndependent(err error) bool {
	return errors.Is(err, ErrAccount) || errors.Is(err, ErrTransient)
}
