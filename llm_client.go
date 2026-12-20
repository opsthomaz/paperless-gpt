package main

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"paperless-gpt/internal/llmerrors"

	"github.com/tmc/langchaingo/llms"
	"github.com/tmc/langchaingo/llms/anthropic"
	"github.com/tmc/langchaingo/llms/openai"
	"golang.org/x/time/rate"
)

// RateLimitedLLM wraps an LLM client with rate limiting and retry capabilities
type RateLimitedLLM struct {
	llm          llms.Model
	rateLimiter  *rate.Limiter
	maxRetries   int
	backoffMin   time.Duration
	backoffMax   time.Duration
	backoffScale float64
	// classified is true when the wrapped provider marks every failure worth
	// retrying with llmerrors.ErrTransient (see errorClassifier).
	classified bool
}

// errorClassifier is implemented by the providers that report their failures
// with the error classes of package llmerrors (the native Anthropic provider
// and the Claude CLI provider). For those, an error without the transient
// class is about the request or the account and fails the same way again, so
// it is not retried. Other providers return unclassified errors for
// everything, and those keep being retried as before.
type errorClassifier interface {
	ClassifiesErrors() bool
}

// maxTimeoutRetries is how often one call is retried after a timeout. A
// request that timed out has already taken its full time limit, so repeating
// it up to the retry limit would hold a caller (and, for the Claude CLI, a
// process slot) for many times that limit.
const maxTimeoutRetries = 1

// shouldRetry reports whether another attempt can help after err.
func (r *RateLimitedLLM) shouldRetry(err error) bool {
	switch {
	case errors.Is(err, llmerrors.ErrAccount),
		errors.Is(err, llmerrors.ErrRefused),
		errors.Is(err, llmerrors.ErrTruncated),
		errors.Is(err, llmerrors.ErrNoText):
		// Repeating the request gives the same result and costs again.
		return false
	case errors.Is(err, context.Canceled):
		return false
	case errors.Is(err, llmerrors.ErrTransient):
		return true
	default:
		return !r.classified
	}
}

// withRetries runs one logical LLM call: it waits for the rate limiter before
// every attempt (so retries respect the configured rate as well), retries
// failures that shouldRetry accepts with exponential backoff, and waits at
// least as long as the provider asked for with Retry-After.
func withRetries[T any](ctx context.Context, r *RateLimitedLLM, attemptCall func() (T, error)) (T, error) {
	var zero T
	timeouts := 0

	for attempt := 0; ; attempt++ {
		if r.rateLimiter != nil {
			if err := r.rateLimiter.Wait(ctx); err != nil {
				return zero, fmt.Errorf("rate limiter wait failed: %w", err)
			}
		}

		result, err := attemptCall()
		if err == nil {
			return result, nil
		}
		if isEmptyLLMResponse(err) {
			// Decided by the caller of withRetries; never retried.
			return zero, err
		}

		retry := r.shouldRetry(err)
		if retry && errors.Is(err, context.DeadlineExceeded) {
			timeouts++
			retry = timeouts <= maxTimeoutRetries
		}
		if !retry || attempt >= r.maxRetries {
			if attempt > 0 {
				return zero, fmt.Errorf("all retry attempts failed, last error: %w", err)
			}
			return zero, err
		}

		// Calculate exponential backoff with jitter
		backoff := r.backoffMax
		if attempt < 30 {
			// Beyond 2^30 the multiplication could overflow; the cap applies anyway.
			backoff = min(r.backoffMin*time.Duration(1<<attempt), r.backoffMax)
		}
		// Add jitter by randomly adjusting +/- 20%
		wait := retryJitter(backoff)
		// Retry-After is a server-provided lower bound; apply it after jitter so
		// the randomized delay can never wake before the provider's cooldown.
		wait = retryDelay(err, wait)
		if wait > maxProviderRetryDelay {
			return zero, fmt.Errorf("provider retry delay %s exceeds limit of %s: %w", wait, maxProviderRetryDelay, err)
		}

		log.Warnf("LLM call failed, retrying in %s (retry %d of %d): %v", wait.Round(time.Millisecond), attempt+1, r.maxRetries, err)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return zero, ctx.Err()
		case <-timer.C:
		}
	}
}

func retryJitter(backoff time.Duration) time.Duration {
	var buf [8]byte
	if _, err := cryptorand.Read(buf[:]); err != nil {
		return backoff
	}

	fraction := float64(binary.BigEndian.Uint64(buf[:])) / float64(^uint64(0))
	return time.Duration(float64(backoff) * (0.8 + 0.4*fraction))
}

const maxProviderRetryDelay = 15 * time.Minute

// retryAfterError is implemented by provider clients that preserve an
// upstream Retry-After response header. The wrapper uses that server-provided
// floor instead of issuing another request during the provider cooldown.
type retryAfterError interface {
	RetryAfter() time.Duration
}

func retryDelay(err error, backoff time.Duration) time.Duration {
	var retryErr retryAfterError
	if errors.As(err, &retryErr) {
		if delay := retryErr.RetryAfter(); delay > backoff {
			return delay
		}
	}
	// langchaingo sanitizes transport errors and discards their headers. The
	// OpenAI-compatible transport preserves only the parsed cooldown in this
	// private marker, without exposing the upstream response or credentials.
	const marker = "retry-after-ms:"
	errText := err.Error()
	if index := strings.Index(strings.ToLower(errText), marker); index >= 0 {
		value := errText[index+len(marker):]
		end := 0
		for end < len(value) && value[end] >= '0' && value[end] <= '9' {
			end++
		}
		maxMilliseconds := int64((1<<63 - 1) / int64(time.Millisecond))
		if milliseconds, parseErr := strconv.ParseInt(value[:end], 10, 64); parseErr == nil && milliseconds >= 0 && milliseconds <= maxMilliseconds {
			if delay := time.Duration(milliseconds) * time.Millisecond; delay > backoff {
				return delay
			}
		}
	}
	return backoff
}

// Call implements the llms.Model interface
func (r *RateLimitedLLM) Call(ctx context.Context, prompt string, options ...llms.CallOption) (string, error) {
	return withRetries(ctx, r, func() (string, error) {
		//nolint:staticcheck // RateLimitedLLM preserves the legacy Call behavior for callers that still use it.
		return r.llm.Call(ctx, prompt, options...)
	})
}

// isEmptyLLMResponse reports whether err is langchaingo's "no response" error,
// returned when the provider answered successfully but without any content.
func isEmptyLLMResponse(err error) bool {
	return errors.Is(err, anthropic.ErrEmptyResponse) || errors.Is(err, openai.ErrEmptyResponse)
}

// RateLimitConfig holds configuration for rate limiting and retries
type RateLimitConfig struct {
	// RequestsPerMinute is the maximum number of requests allowed per minute
	// If 0 or negative, no rate limiting is applied
	RequestsPerMinute float64

	// MaxRetries is the maximum number of retry attempts
	// If 0 or negative, no retries are attempted
	MaxRetries int

	// BackoffMaxWait is the maximum wait time between retries
	// Defaults to 30 seconds if not specified
	BackoffMaxWait time.Duration
}

// NewRateLimitedLLM creates a new rate-limited LLM client
func NewRateLimitedLLM(llm llms.Model, config RateLimitConfig) *RateLimitedLLM {
	// Set up rate limiter if requests per minute is specified
	var limiter *rate.Limiter
	if config.RequestsPerMinute > 0 {
		// Convert requests per minute to requests per second
		rps := rate.Limit(config.RequestsPerMinute / 60.0)
		limiter = rate.NewLimiter(rps, 1) // Burst size of 1
	}

	// Set default retry values
	maxRetries := config.MaxRetries
	if maxRetries <= 0 {
		maxRetries = 3 // Default to 3 retries
	}

	backoffMin := 1 * time.Second
	backoffMax := config.BackoffMaxWait
	if backoffMax <= 0 {
		backoffMax = 30 * time.Second // Default to 30 seconds
	}

	classifier, ok := llm.(errorClassifier)
	return &RateLimitedLLM{
		llm:          llm,
		rateLimiter:  limiter,
		maxRetries:   maxRetries,
		backoffMin:   backoffMin,
		backoffMax:   backoffMax,
		backoffScale: 2.0, // Exponential backoff multiplier
		classified:   ok && classifier.ClassifiesErrors(),
	}
}

// newRateLimitOnlyLLM wraps llm with the request rate limit alone: every call
// waits for the limiter and is then made exactly once, and its error comes
// back unchanged. It is what the OCR provider receives, because OCR retries
// pages itself; a second retry layer here would multiply the attempts.
func newRateLimitOnlyLLM(llm llms.Model, requestsPerMinute float64) *RateLimitedLLM {
	limited := NewRateLimitedLLM(llm, RateLimitConfig{RequestsPerMinute: requestsPerMinute})
	limited.maxRetries = 0
	return limited
}

// ClassifiesErrors passes on whether the wrapped provider reports its
// failures with the error classes of package llmerrors.
func (r *RateLimitedLLM) ClassifiesErrors() bool { return r.classified }

// GenerateContent implements the LLM interface with rate limiting and retries
func (r *RateLimitedLLM) GenerateContent(ctx context.Context, messages []llms.MessageContent, options ...llms.CallOption) (*llms.ContentResponse, error) {
	resp, err := withRetries(ctx, r, func() (*llms.ContentResponse, error) {
		return r.llm.GenerateContent(ctx, messages, options...)
	})
	if err != nil && isEmptyLLMResponse(err) {
		// The model answered with no content at all, which Claude does
		// for e.g. a document whose text is just "67". That is an answer,
		// not a transport failure: retrying re-bills the same prompt for
		// the same result, and failing would fail the whole document.
		// Hand callers an empty reply instead, the same thing they get
		// when an OpenAI-compatible model returns empty content, so the
		// field is skipped like any other empty suggestion.
		log.Warn("LLM returned an empty response; treating it as an empty suggestion")
		return &llms.ContentResponse{Choices: []*llms.ContentChoice{{}}}, nil
	}
	return resp, err
}
