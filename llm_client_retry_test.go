package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"paperless-gpt/internal/anthropicllm"
	"paperless-gpt/internal/llmerrors"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
)

// scriptedLLM returns the given errors in order, then a successful answer. It
// can declare that it classifies its errors, like the Anthropic and Claude CLI
// providers do.
type scriptedLLM struct {
	errs       []error
	classifies bool
	calls      atomic.Int32
	callTimes  []time.Time
}

func (s *scriptedLLM) next() error {
	s.callTimes = append(s.callTimes, time.Now())
	n := int(s.calls.Add(1)) - 1
	if n < len(s.errs) {
		return s.errs[n]
	}
	return nil
}

func (s *scriptedLLM) Call(context.Context, string, ...llms.CallOption) (string, error) {
	if err := s.next(); err != nil {
		return "", err
	}
	return "ok", nil
}

func (s *scriptedLLM) GenerateContent(context.Context, []llms.MessageContent, ...llms.CallOption) (*llms.ContentResponse, error) {
	if err := s.next(); err != nil {
		return nil, err
	}
	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: "ok"}}}, nil
}

// classifyingLLM is a scriptedLLM that implements errorClassifier.
type classifyingLLM struct{ scriptedLLM }

func (c *classifyingLLM) ClassifiesErrors() bool { return true }

func repeatErr(err error, n int) []error {
	errs := make([]error, n)
	for i := range errs {
		errs[i] = err
	}
	return errs
}

var fastRetries = RateLimitConfig{MaxRetries: 3, BackoffMaxWait: 2 * time.Millisecond}

// Only failures that another attempt can fix are retried. For a provider that
// classifies its errors that is the transient class alone; account problems,
// refusals, truncations, empty answers and plain request errors are returned
// after the first attempt.
func TestRateLimitedLLM_RetriesOnlyWhatCanSucceed(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		wantCalls int32
	}{
		{"transient", fmt.Errorf("%w: 529 overloaded", llmerrors.ErrTransient), 4},
		{"account", fmt.Errorf("%w: 401 invalid key", llmerrors.ErrAccount), 1},
		{"refused", fmt.Errorf("%w: refusal", llmerrors.ErrRefused), 1},
		{"truncated", fmt.Errorf("%w: max_tokens", llmerrors.ErrTruncated), 1},
		{"no text", fmt.Errorf("%w: empty", llmerrors.ErrNoText), 1},
		{"unclassified request error", errors.New("anthropic rejected the request: 400 image too large"), 1},
		{"cancelled inside the provider", fmt.Errorf("stopped: %w", context.Canceled), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, viaCall := range []bool{false, true} {
				model := &classifyingLLM{scriptedLLM{errs: repeatErr(tt.err, 10)}}
				limited := NewRateLimitedLLM(model, fastRetries)

				var err error
				if viaCall {
					_, err = limited.Call(context.Background(), "prompt")
				} else {
					_, err = limited.GenerateContent(context.Background(), nil)
				}
				require.Error(t, err)
				assert.ErrorIs(t, err, tt.err, "the provider's error and its class must stay visible")
				assert.Equal(t, tt.wantCalls, model.calls.Load())
			}
		})
	}
}

// Providers that do not classify their errors keep the old behaviour: an
// unclassified error is retried. A class they happen to return still decides.
func TestRateLimitedLLM_UnclassifiedProvidersKeepRetrying(t *testing.T) {
	model := &scriptedLLM{errs: repeatErr(errors.New("status code: 400"), 10)}
	_, err := NewRateLimitedLLM(model, fastRetries).GenerateContent(context.Background(), nil)
	require.Error(t, err)
	assert.Equal(t, int32(4), model.calls.Load(), "1 attempt + 3 retries")
	assert.Contains(t, err.Error(), "all retry attempts failed")
	assert.Contains(t, err.Error(), "status code: 400", "the last error is the one reported")

	model = &scriptedLLM{errs: repeatErr(fmt.Errorf("%w: quota", llmerrors.ErrAccount), 10)}
	_, err = NewRateLimitedLLM(model, fastRetries).GenerateContent(context.Background(), nil)
	require.ErrorIs(t, err, llmerrors.ErrAccount)
	assert.Equal(t, int32(1), model.calls.Load())
}

// A transient failure that clears is retried to success.
func TestRateLimitedLLM_TransientThenSuccess(t *testing.T) {
	model := &classifyingLLM{scriptedLLM{errs: repeatErr(fmt.Errorf("%w: 529", llmerrors.ErrTransient), 2)}}
	resp, err := NewRateLimitedLLM(model, fastRetries).GenerateContent(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, "ok", resp.Choices[0].Content)
	assert.Equal(t, int32(3), model.calls.Load())
}

// A request that timed out already took its whole time limit, so it is
// retried once and not up to the retry limit.
func TestRateLimitedLLM_TimeoutIsRetriedOnce(t *testing.T) {
	timeout := fmt.Errorf("%w: request did not finish within 10m0s: %w", llmerrors.ErrTransient, context.DeadlineExceeded)
	model := &classifyingLLM{scriptedLLM{errs: repeatErr(timeout, 10)}}
	_, err := NewRateLimitedLLM(model, fastRetries).GenerateContent(context.Background(), nil)
	require.ErrorIs(t, err, llmerrors.ErrTransient)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, int32(2), model.calls.Load(), "1 attempt + 1 retry")

	// Other transient failures in between do not reset the count.
	mixed := []error{timeout, fmt.Errorf("%w: 529", llmerrors.ErrTransient), timeout, nil}
	model = &classifyingLLM{scriptedLLM{errs: mixed}}
	_, err = NewRateLimitedLLM(model, fastRetries).GenerateContent(context.Background(), nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, int32(3), model.calls.Load())
}

// The wait before a retry is at least what the provider asked for with
// Retry-After, and a wait above the limit ends the call with the class intact.
func TestRateLimitedLLM_HonoursRetryAfterOfClassifiedErrors(t *testing.T) {
	rateLimited := llmerrors.WithRetryAfter(fmt.Errorf("%w: 429", llmerrors.ErrTransient), 120*time.Millisecond)
	model := &classifyingLLM{scriptedLLM{errs: []error{rateLimited}}}
	_, err := NewRateLimitedLLM(model, fastRetries).GenerateContent(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, model.callTimes, 2)
	assert.GreaterOrEqual(t, model.callTimes[1].Sub(model.callTimes[0]), 120*time.Millisecond)

	tooLong := llmerrors.WithRetryAfter(fmt.Errorf("%w: 429", llmerrors.ErrTransient), maxProviderRetryDelay+time.Second)
	model = &classifyingLLM{scriptedLLM{errs: repeatErr(tooLong, 10)}}
	start := time.Now()
	_, err = NewRateLimitedLLM(model, fastRetries).GenerateContent(context.Background(), nil)
	require.ErrorIs(t, err, llmerrors.ErrTransient)
	assert.ErrorContains(t, err, "provider retry delay")
	assert.Equal(t, int32(1), model.calls.Load())
	assert.Less(t, time.Since(start), time.Second, "the call must fail at once instead of waiting")
}

// Retries wait for the rate limiter like first attempts do.
func TestRateLimitedLLM_RetriesRespectTheRateLimit(t *testing.T) {
	model := &classifyingLLM{scriptedLLM{errs: repeatErr(fmt.Errorf("%w: 529", llmerrors.ErrTransient), 2)}}
	// 600 requests per minute: one every 100ms. The backoff is far shorter.
	limited := NewRateLimitedLLM(model, RateLimitConfig{RequestsPerMinute: 600, MaxRetries: 3, BackoffMaxWait: time.Millisecond})
	_, err := limited.GenerateContent(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, model.callTimes, 3)
	assert.GreaterOrEqual(t, model.callTimes[2].Sub(model.callTimes[0]), 180*time.Millisecond,
		"three attempts at 600 rpm need about 200ms")
}

// The wrapper the OCR provider receives limits the rate and nothing else: one
// attempt per call, and the provider's error unchanged.
func TestRateLimitOnlyLLM(t *testing.T) {
	transient := llmerrors.WithRetryAfter(fmt.Errorf("%w: 429", llmerrors.ErrTransient), 3*time.Second)
	model := &classifyingLLM{scriptedLLM{errs: repeatErr(transient, 10)}}
	limited := newRateLimitOnlyLLM(model, 0)

	_, err := limited.GenerateContent(context.Background(), nil)
	assert.Same(t, transient, err, "the error must come back as the provider returned it")
	assert.Equal(t, int32(1), model.calls.Load(), "page-level retries belong to the OCR code")
	delay, ok := llmerrors.RetryAfter(err)
	assert.True(t, ok)
	assert.Equal(t, 3*time.Second, delay)
	assert.True(t, limited.ClassifiesErrors())
	assert.False(t, newRateLimitOnlyLLM(&scriptedLLM{}, 0).ClassifiesErrors())

	// 600 requests per minute: the third call starts about 200ms after the first.
	model = &classifyingLLM{}
	limited = newRateLimitOnlyLLM(model, 600)
	for range 3 {
		_, err := limited.GenerateContent(context.Background(), nil)
		require.NoError(t, err)
	}
	assert.GreaterOrEqual(t, model.callTimes[2].Sub(model.callTimes[0]), 180*time.Millisecond)
}

// One logical call against the Messages API makes one HTTP request per
// attempt: the SDK's own retries are off, so they cannot multiply with the
// wrapper's. Statuses that cannot succeed on a retry are sent once.
func TestRateLimitedLLM_AnthropicRequestCounts(t *testing.T) {
	tests := []struct {
		status       int
		errorType    string
		wantRequests int32
		wantClass    error
	}{
		{400, "invalid_request_error", 1, nil},
		{401, "authentication_error", 1, llmerrors.ErrAccount},
		{403, "permission_error", 1, llmerrors.ErrAccount},
		{404, "not_found_error", 1, llmerrors.ErrAccount},
		{413, "request_too_large", 1, nil},
		{429, "rate_limit_error", 4, llmerrors.ErrTransient},
		{500, "api_error", 4, llmerrors.ErrTransient},
		{529, "overloaded_error", 4, llmerrors.ErrTransient},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprint(tt.status), func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = fmt.Fprintf(w, `{"type":"error","error":{"type":%q,"message":"test error"}}`, tt.errorType)
			}))
			defer srv.Close()
			t.Setenv("ANTHROPIC_BASE_URL", srv.URL)

			provider, err := anthropicllm.New("claude-opus-5-5", "test-key")
			require.NoError(t, err)
			limited := NewRateLimitedLLM(provider, fastRetries)

			_, err = limited.GenerateContent(context.Background(), []llms.MessageContent{
				{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: "hi"}}},
			})
			require.Error(t, err)
			assert.Equal(t, tt.wantRequests, requests.Load())
			if tt.wantClass != nil {
				assert.ErrorIs(t, err, tt.wantClass)
			} else {
				assert.False(t, llmerrors.IsDocumentIndependent(err))
			}
		})
	}
}
