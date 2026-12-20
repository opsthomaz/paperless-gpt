package ocr

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"paperless-gpt/internal/llmerrors"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
)

// The Anthropic SDK words a rate limit "429 Too Many Requests", which the
// message matching ("status code: 429") never recognized: the retry settings
// had no effect for that provider. A typed transient error is retried
// whatever its text says.
func TestProcessImage_RetriesTypedTransientErrors(t *testing.T) {
	t.Setenv("VISION_LLM_MAX_RETRIES", "5")
	t.Setenv("VISION_LLM_BACKOFF_MAX_WAIT", "1ms")

	rateLimited := fmt.Errorf("POST \"https://api.example/v1/messages\": 429 Too Many Requests: %w", llmerrors.ErrTransient)
	overloaded := fmt.Errorf("529 Overloaded: %w", llmerrors.ErrTransient)
	llm := &fakeVisionLLM{errs: []error{rateLimited, overloaded}}

	result, err := retryTestProvider(llm).ProcessImage(context.Background(), testJPEG(t), 1)

	require.NoError(t, err)
	assert.Equal(t, "ocr text", result.Text)
	assert.Equal(t, 3, llm.calls)
}

func TestProcessImage_TypedTransientHonoursMaxRetries(t *testing.T) {
	t.Setenv("VISION_LLM_MAX_RETRIES", "2")
	t.Setenv("VISION_LLM_BACKOFF_MAX_WAIT", "1ms")

	rateLimited := fmt.Errorf("429 Too Many Requests: %w", llmerrors.ErrTransient)
	llm := &fakeVisionLLM{errs: []error{rateLimited, rateLimited, rateLimited, rateLimited}}

	_, err := retryTestProvider(llm).ProcessImage(context.Background(), testJPEG(t), 1)

	require.Error(t, err)
	assert.Equal(t, 3, llm.calls, "initial call + VISION_LLM_MAX_RETRIES")
	assert.ErrorIs(t, err, llmerrors.ErrTransient, "the caller must learn that the failure is not the page's fault")
}

// A provider that does not classify its errors is still retried by message,
// and what is left after the retries is marked transient for the caller.
func TestProcessImage_UntypedTransientIsMarkedAfterRetries(t *testing.T) {
	t.Setenv("VISION_LLM_MAX_RETRIES", "1")
	t.Setenv("VISION_LLM_BACKOFF_MAX_WAIT", "1ms")

	llm := &fakeVisionLLM{errs: []error{
		errors.New("API returned unexpected status code: 503"),
		errors.New("API returned unexpected status code: 503"),
	}}
	_, err := retryTestProvider(llm).ProcessImage(context.Background(), testJPEG(t), 1)

	require.Error(t, err)
	assert.Equal(t, 2, llm.calls)
	assert.ErrorIs(t, err, llmerrors.ErrTransient)
	assert.True(t, llmerrors.IsDocumentIndependent(err))
}

// Account problems, cut-off answers and refusals are never retried here: an
// account problem does not clear within a backoff, and the other two would
// buy the same answer again. Each must reach the caller as what it is.
func TestProcessImage_NonTransientTypedErrorsFailFast(t *testing.T) {
	t.Setenv("VISION_LLM_MAX_RETRIES", "8")
	t.Setenv("VISION_LLM_BACKOFF_MAX_WAIT", "1ms")

	for _, tc := range []struct {
		name     string
		err      error
		sentinel error
	}{
		// The text deliberately contains a status the message matching retries.
		{name: "account", err: fmt.Errorf("status code: 429 usage limit reached: %w", llmerrors.ErrAccount), sentinel: llmerrors.ErrAccount},
		{name: "truncated", err: fmt.Errorf("stop_reason=max_tokens: %w", llmerrors.ErrTruncated), sentinel: llmerrors.ErrTruncated},
		{name: "refused", err: fmt.Errorf("stop_reason=refusal: %w", llmerrors.ErrRefused), sentinel: llmerrors.ErrRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			llm := &fakeVisionLLM{errs: []error{tc.err, tc.err, tc.err}}
			result, err := retryTestProvider(llm).ProcessImage(context.Background(), testJPEG(t), 1)

			require.Error(t, err)
			assert.Nil(t, result, "nothing may be returned as the page's text")
			assert.ErrorIs(t, err, tc.sentinel)
			assert.Equal(t, 1, llm.calls)
		})
	}
}

// A provider that reports a refusal as a stop reason (HTTP 200, no error)
// must not have the partial text stored as the page.
func TestProcessImage_RefusalStopReasonFailsThePage(t *testing.T) {
	for _, stopReason := range []string{"refusal", "content_filter", "SAFETY"} {
		t.Run(stopReason, func(t *testing.T) {
			llm := &scriptedVisionLLM{choices: []*llms.ContentChoice{{Content: "Patient: John Doe\nDiagnosis:", StopReason: stopReason}}}
			result, err := retryTestProvider(llm).ProcessImage(context.Background(), testJPEG(t), 1)

			require.Error(t, err)
			assert.Nil(t, result)
			assert.ErrorIs(t, err, llmerrors.ErrRefused)
			assert.NotContains(t, err.Error(), "John Doe", "the error must not carry document text")
			assert.Equal(t, 1, llm.calls)
		})
	}
}

// A token-limit rejection found through the stop reason matches the same
// sentinel as one the provider reports as an error.
func TestDegenerateTokenLimitIsErrTruncated(t *testing.T) {
	assert.ErrorIs(t, &DegenerateOutputError{Reason: DegenerateReasonTokenLimit}, llmerrors.ErrTruncated)
	assert.NotErrorIs(t, &DegenerateOutputError{Reason: DegenerateReasonRepetition}, llmerrors.ErrTruncated)
	assert.ErrorIs(t, fmt.Errorf("page 3: %w", &DegenerateOutputError{Reason: DegenerateReasonTokenLimit}), llmerrors.ErrTruncated)
}

// A page can legitimately print "<think>" or a line of three backticks: a
// programming handout, a chat log, a README. Providers that return their
// reasoning apart from the answer must get that text back untouched.
func TestProcessImage_KeepsPageTextThatLooksLikeReasoningOrFences(t *testing.T) {
	page := "Exercise 4\n" +
		"The model writes <think> before it reasons\n" +
		"and </think> when it is done.\n" +
		"Example:\n" +
		"```\n" +
		"print(\"hello\")\n" +
		"```\n" +
		"Unclosed tag for exercise 5: <think>\n" +
		"Footer page 12"

	for _, providerName := range []string{"anthropic", "claudecode"} {
		t.Run(providerName, func(t *testing.T) {
			llm := &scriptedVisionLLM{choices: []*llms.ContentChoice{{Content: page, StopReason: "end_turn"}}}
			provider := retryTestProvider(llm)
			provider.provider = providerName

			result, err := provider.ProcessImage(context.Background(), testJPEG(t), 1)

			require.NoError(t, err)
			assert.Equal(t, page, result.Text)
		})
	}

	// Providers with in-band reasoning keep the stripper; the fence inside
	// the page still survives because only a wrapping fence is removed.
	t.Run("in-band reasoning is still stripped for other providers", func(t *testing.T) {
		llm := &scriptedVisionLLM{choices: []*llms.ContentChoice{{
			Content:    "<think>the page has a code sample</think>\nExample:\n```\nprint(\"hello\")\n```\nFooter page 12",
			StopReason: "stop",
		}}}
		result, err := retryTestProvider(llm).ProcessImage(context.Background(), testJPEG(t), 1)

		require.NoError(t, err)
		assert.Equal(t, "Example:\n```\nprint(\"hello\")\n```\nFooter page 12", result.Text)
	})
}

// One fence around the entire answer is the model ignoring "no code block";
// it is removed, also after a chatty opening line.
func TestSanitizeOCRTextUnwrapsOnlyAWrappingFence(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
	}{
		{name: "wrapping fence", input: "```markdown\nInvoice #42\nTotal: 123.45\n```", want: "Invoice #42\nTotal: 123.45"},
		{name: "wrapping fence after a chatty prefix", input: "Here is the extracted text:\n```\nInvoice #42\nTotal: 123.45\n```", want: "Invoice #42\nTotal: 123.45"},
		{name: "fence inside the page", input: "Invoice #42\n```\ncode sample\n```\nTotal: 123.45", want: "Invoice #42\n```\ncode sample\n```\nTotal: 123.45"},
		{name: "page that opens with a fenced block", input: "```\ncode sample\n```\nExplanation of the sample", want: "```\ncode sample\n```\nExplanation of the sample"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := sanitizeOCRTextWithCommentary(tc.input, false)
			assert.Equal(t, tc.want, got)
		})
	}
}

// A provider's Retry-After is honoured: the wait is at least that long, even
// when it is longer than VISION_LLM_BACKOFF_MAX_WAIT.
func TestProcessImage_HonoursRetryAfter(t *testing.T) {
	t.Setenv("VISION_LLM_MAX_RETRIES", "3")
	t.Setenv("VISION_LLM_BACKOFF_MAX_WAIT", "1ms")

	rateLimited := llmerrors.WithRetryAfter(fmt.Errorf("429 Too Many Requests: %w", llmerrors.ErrTransient), 120*time.Millisecond)
	llm := &fakeVisionLLM{errs: []error{rateLimited}}

	start := time.Now()
	result, err := retryTestProvider(llm).ProcessImage(context.Background(), testJPEG(t), 1)

	require.NoError(t, err)
	assert.Equal(t, "ocr text", result.Text)
	assert.Equal(t, 2, llm.calls)
	assert.GreaterOrEqual(t, time.Since(start), 120*time.Millisecond, "the retry waits as long as the provider asked")
}

// A wait the provider asks for that is longer than a page should hold a
// worker ends the retries; the failure stays a transient one for the caller.
func TestProcessImage_GivesUpOnVeryLongRetryAfter(t *testing.T) {
	t.Setenv("VISION_LLM_MAX_RETRIES", "3")
	t.Setenv("VISION_LLM_BACKOFF_MAX_WAIT", "1ms")

	rateLimited := llmerrors.WithRetryAfter(fmt.Errorf("429 Too Many Requests: %w", llmerrors.ErrTransient), time.Hour)
	llm := &fakeVisionLLM{errs: []error{rateLimited}}

	_, err := retryTestProvider(llm).ProcessImage(context.Background(), testJPEG(t), 1)

	require.Error(t, err)
	assert.Equal(t, 1, llm.calls)
	assert.ErrorIs(t, err, llmerrors.ErrTransient)
}

// A model that finished normally without writing anything gave an empty
// answer. It comes back as an empty result, like an empty answer of any
// other provider, and is not retried as a service failure.
func TestProcessImage_NoTextIsAnEmptyResult(t *testing.T) {
	t.Setenv("VISION_LLM_MAX_RETRIES", "8")
	t.Setenv("VISION_LLM_BACKOFF_MAX_WAIT", "1ms")

	llm := &fakeVisionLLM{errs: []error{fmt.Errorf("anthropic: %w", llmerrors.ErrNoText)}}
	result, err := retryTestProvider(llm).ProcessImage(context.Background(), testJPEG(t), 1)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Empty(t, result.Text)
	assert.False(t, result.OcrLimitHit)
	assert.Equal(t, 1, llm.calls)
}
