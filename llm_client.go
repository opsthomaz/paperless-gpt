package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"time"

	"github.com/tmc/langchaingo/llms"
	"golang.org/x/time/rate"
)

// isRetryableError reports whether an LLM call error is worth retrying. Transient
// failures (HTTP 429/5xx, network errors, timeouts) are retryable; terminal
// failures (context cancellation, HTTP 4xx such as an invalid request, auth
// failure, or a deprecated parameter) are not — retrying them only burns the
// backoff schedule and request quota before surfacing an error that can never
// succeed. Unknown errors default to retryable, since they may be transient
// network blips, but are still bounded by maxRetries.
func isRetryableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	msg := strings.ToLower(err.Error())

	// Terminal: client errors that will never succeed on retry.
	for _, t := range []string{
		"status code: 400", "status code: 401", "status code: 403",
		"status code: 404", "status code: 413", "status code: 422",
		"status 400", "status 401", "status 403", "status 404",
		"invalid request", "invalid_request", "authentication",
		"unauthorized", "permission", "not found", "deprecated",
		"is not set", "no choices",
		// Claude Code CLI (personal mode) and Anthropic billing failures: retrying
		// within seconds cannot fix a missing login or an empty credit balance.
		"not logged in", "run /login", "credit balance", "invalid api key",
		"usage limit",
	} {
		if strings.Contains(msg, t) {
			return false
		}
	}
	return true
}

// Default retry/backoff values applied by NewRateLimitedLLM when the
// corresponding RateLimitConfig fields are left unset (<= 0).
const (
	defaultMaxRetries = 3                // retry attempts when MaxRetries <= 0
	defaultBackoffMin = 1 * time.Second  // initial wait before the first retry
	defaultBackoffMax = 30 * time.Second // cap for the exponential backoff
)

// RateLimitedLLM wraps an LLM client with rate limiting and retry capabilities
type RateLimitedLLM struct {
	llm         llms.Model
	rateLimiter *rate.Limiter
	maxRetries  int
	backoffMin  time.Duration
	backoffMax  time.Duration
}

// Call implements the llms.Model interface
func (r *RateLimitedLLM) Call(ctx context.Context, prompt string, options ...llms.CallOption) (string, error) {
	if r.rateLimiter != nil {
		if err := r.rateLimiter.Wait(ctx); err != nil {
			return "", fmt.Errorf("rate limiter wait failed: %w", err)
		}
	}

	attempt := 0

	for {
		response, err := r.llm.Call(ctx, prompt, options...) //nolint:staticcheck
		if err == nil {
			return response, nil
		}

		// Fail fast on terminal (non-retryable) errors instead of burning retries.
		if !isRetryableError(err) {
			return "", err
		}

		// Check if we should retry
		if attempt >= r.maxRetries {
			return "", fmt.Errorf("all retry attempts failed, last error: %w", err)
		}

		// Calculate exponential backoff with jitter
		backoff := r.backoffMin * time.Duration(1<<uint(attempt))
		if backoff > r.backoffMax {
			backoff = r.backoffMax
		}
		// Add jitter by randomly adjusting +/- 20%
		jitter := time.Duration(float64(backoff) * (0.8 + 0.4*rand.Float64()))

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(jitter):
			// Continue with retry
			attempt++
		}
	}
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
		maxRetries = defaultMaxRetries
	}

	backoffMin := defaultBackoffMin
	backoffMax := config.BackoffMaxWait
	if backoffMax <= 0 {
		backoffMax = defaultBackoffMax
	}

	return &RateLimitedLLM{
		llm:         llm,
		rateLimiter: limiter,
		maxRetries:  maxRetries,
		backoffMin:  backoffMin,
		backoffMax:  backoffMax,
	}
}

// GenerateContent implements the LLM interface with rate limiting and retries
func (r *RateLimitedLLM) GenerateContent(ctx context.Context, messages []llms.MessageContent, options ...llms.CallOption) (*llms.ContentResponse, error) {
	if r.rateLimiter != nil {
		// Wait for rate limiter
		if err := r.rateLimiter.Wait(ctx); err != nil {
			return nil, fmt.Errorf("rate limiter wait failed: %w", err)
		}
	}

	attempt := 0

	for {
		resp, err := r.llm.GenerateContent(ctx, messages, options...)
		if err == nil {
			return resp, nil
		}

		// Fail fast on terminal (non-retryable) errors instead of burning retries.
		if !isRetryableError(err) {
			return nil, err
		}

		// Check if we should retry
		if attempt >= r.maxRetries {
			return nil, fmt.Errorf("all retry attempts failed, last error: %w", err)
		}

		// Calculate exponential backoff with jitter
		backoff := r.backoffMin * time.Duration(1<<uint(attempt))
		if backoff > r.backoffMax {
			backoff = r.backoffMax
		}
		// Add jitter by randomly adjusting +/- 20%
		jitter := time.Duration(float64(backoff) * (0.8 + 0.4*rand.Float64()))

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(jitter):
			// Continue with retry
			attempt++
		}
	}
}
