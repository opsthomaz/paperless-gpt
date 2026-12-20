package anthropicllm

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"paperless-gpt/internal/llmerrors"
	"paperless-gpt/internal/llmusage"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/tmc/langchaingo/llms"
)

// DefaultMaxTokens is sent as max_tokens when a caller does not specify one.
//
// max_tokens caps thinking and answer together, and current models always
// think before answering, so a small cap can be used up before the answer is
// complete. 64000 leaves room for the thinking of any effort level plus a long
// answer, and every model in the application's catalog accepts it. It is a
// ceiling, not a charge: only generated tokens are billed. A response that
// still reaches it is reported as llmerrors.ErrTruncated, never as an answer.
const DefaultMaxTokens = 64000

const (
	// DefaultRequestTimeout bounds one request when no timeout option is given.
	DefaultRequestTimeout = 10 * time.Minute
	// DefaultStreamIdleTimeout is how long a response stream may deliver no
	// bytes before the request is given up. The API sends keep-alive events
	// while the model works, so silence this long means a dead connection.
	DefaultStreamIdleTimeout = 5 * time.Minute
)

// effortLevels are the values output_config.effort accepts.
var effortLevels = []string{"low", "medium", "high", "xhigh", "max"}

// ValidateEffort reports whether level is a valid effort setting. The empty
// string is valid and means "send no effort field".
func ValidateEffort(level string) error {
	if level == "" {
		return nil
	}
	for _, valid := range effortLevels {
		if level == valid {
			return nil
		}
	}
	return fmt.Errorf("invalid effort %q (expected one of %s, or empty)", level, strings.Join(effortLevels, ", "))
}

// Provider implements langchaingo's llms.Model using the official
// anthropic-sdk-go. It exists because langchaingo's bundled Anthropic client
// does not fit current Claude models: they always think before answering, and
// that client takes the leading thinking block for the answer, so the caller
// gets empty text. This provider:
//   - returns the text blocks of the response and ignores thinking blocks;
//   - sends no sampling parameters and no thinking configuration, both of
//     which current models reject (the SDK has no fields for the former);
//   - streams responses, so any max_tokens works (the API requires streaming
//     for a large max_tokens);
//   - handles both text and vision (image) input for classification and OCR;
//   - reports a cut-off answer, a refusal, an account problem and a temporary
//     service failure as the error classes of package llmerrors; and
//   - does not retry: the caller owns retries, so they cannot multiply.
type Provider struct {
	client      anthropic.Client
	model       string
	timeout     time.Duration
	idleTimeout time.Duration
	effort      string
	purpose     string
	usage       llmusage.Func
}

// Option configures a Provider.
type Option func(*Provider)

// WithRequestTimeout bounds one request, from sending it to the end of the
// response stream. Zero or a negative value disables the bound.
func WithRequestTimeout(d time.Duration) Option {
	return func(p *Provider) { p.timeout = max(d, 0) }
}

// WithStreamIdleTimeout sets how long the response stream may stay silent.
// Zero or a negative value disables the check.
func WithStreamIdleTimeout(d time.Duration) Option {
	return func(p *Provider) { p.idleTimeout = max(d, 0) }
}

// WithEffort sets output_config.effort ("low", "medium", "high", "xhigh" or
// "max"). The empty string sends no effort field, which leaves the model's
// default in place.
func WithEffort(level string) Option {
	return func(p *Provider) { p.effort = level }
}

// WithUsage makes the provider report the token usage of every call that
// produced a response to fn, labelled with purpose ("classification", "ocr").
func WithUsage(purpose string, fn llmusage.Func) Option {
	return func(p *Provider) { p.purpose, p.usage = purpose, fn }
}

// New creates a provider for the given model and API key.
func New(model, apiKey string, opts ...Option) (*Provider, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("ANTHROPIC_API_KEY is not set")
	}
	if model == "" {
		return nil, fmt.Errorf("anthropic model is not set")
	}
	p := &Provider{
		// The SDK's own retries are off: the callers retry transient
		// failures themselves, and two layers would multiply.
		client:      anthropic.NewClient(option.WithAPIKey(apiKey), option.WithMaxRetries(0)),
		model:       model,
		timeout:     DefaultRequestTimeout,
		idleTimeout: DefaultStreamIdleTimeout,
	}
	return p.With(opts...)
}

// With returns a copy of the provider with the options applied. The copy
// shares the HTTP client of the original.
func (p *Provider) With(opts ...Option) (*Provider, error) {
	clone := *p
	for _, opt := range opts {
		opt(&clone)
	}
	if err := ValidateEffort(clone.effort); err != nil {
		return nil, err
	}
	return &clone, nil
}

// ClassifiesErrors reports that every failure of this provider that is worth
// retrying wraps llmerrors.ErrTransient, so a caller must not retry its other
// errors.
func (p *Provider) ClassifiesErrors() bool { return true }

// GenerateContent implements the llms.Model interface. It maps langchaingo
// message parts (text and binary/URL images) to Anthropic content blocks.
//
// It returns an error, not a response, when the answer is not usable: the
// output was cut off (llmerrors.ErrTruncated), the request was declined
// (llmerrors.ErrRefused) or the response carries no text (llmerrors.ErrNoText).
// Failures of the request wrap llmerrors.ErrAccount or llmerrors.ErrTransient
// where they apply; an error without a class (for example an invalid request)
// is about this request and will fail the same way again.
func (p *Provider) GenerateContent(ctx context.Context, messages []llms.MessageContent, opts ...llms.CallOption) (*llms.ContentResponse, error) {
	callOpts := llms.CallOptions{}
	for _, o := range opts {
		o(&callOpts)
	}

	maxTokens := int64(DefaultMaxTokens)
	if callOpts.MaxTokens > 0 {
		maxTokens = int64(callOpts.MaxTokens)
	}

	var system []anthropic.TextBlockParam
	var apiMessages []anthropic.MessageParam

	for _, m := range messages {
		blocks, systemText, err := anthropicBlocksFromParts(m.Parts)
		if err != nil {
			return nil, err
		}
		switch m.Role {
		case llms.ChatMessageTypeSystem:
			if systemText != "" {
				system = append(system, anthropic.TextBlockParam{Text: systemText})
			}
		case llms.ChatMessageTypeAI:
			apiMessages = append(apiMessages, anthropic.NewAssistantMessage(blocks...))
		default: // Human and anything else -> user
			apiMessages = append(apiMessages, anthropic.NewUserMessage(blocks...))
		}
	}

	if len(apiMessages) == 0 {
		return nil, fmt.Errorf("no message content provided")
	}

	// Sampling parameters (temperature, top_p, top_k) from the call options
	// are dropped on purpose: current models reject them and the request type
	// has no fields for them.
	params := anthropic.MessageNewParams{
		Model:     anthropic.Model(p.model),
		MaxTokens: maxTokens,
		Messages:  apiMessages,
	}
	if len(system) > 0 {
		params.System = system
	}
	if p.effort != "" {
		params.OutputConfig = anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffort(p.effort)}
	}

	requestCtx := ctx
	if p.timeout > 0 {
		var cancel context.CancelFunc
		requestCtx, cancel = context.WithTimeout(ctx, p.timeout)
		defer cancel()
	}

	// Stream the response. The API requires streaming for requests whose
	// max_tokens could exceed the ~10-minute non-streaming limit, so always
	// streaming makes the provider work with any configured max_tokens. The
	// accumulated Message is equivalent to a non-streaming response (same
	// Content/StopReason/Usage).
	started := time.Now()
	stream := p.client.Messages.NewStreaming(requestCtx, params, option.WithStreamIdleTimeout(p.idleTimeout))
	// Closing releases the connection on every path: success, a stream that
	// ended in an error, and a cancelled or timed-out request.
	defer func() { _ = stream.Close() }()

	var resp anthropic.Message
	for stream.Next() {
		if err := resp.Accumulate(stream.Current()); err != nil {
			return nil, fmt.Errorf("%w: anthropic response stream is inconsistent: %w", llmerrors.ErrTransient, err)
		}
	}
	if err := stream.Err(); err != nil {
		return nil, p.requestError(ctx, requestCtx, err)
	}

	// The response is complete as far as the API is concerned, whatever the
	// stop reason, and it is billed: report what it used.
	p.usage.Report(llmusage.Record{
		Provider:                 p.ProviderName(),
		Model:                    p.model,
		Purpose:                  p.purpose,
		InputTokens:              int(resp.Usage.InputTokens),
		OutputTokens:             int(resp.Usage.OutputTokens),
		CacheCreationInputTokens: int(resp.Usage.CacheCreationInputTokens),
		CacheReadInputTokens:     int(resp.Usage.CacheReadInputTokens),
		StopReason:               string(resp.StopReason),
		Duration:                 time.Since(started),
	})

	var sb strings.Builder
	for _, block := range resp.Content {
		if tb, ok := block.AsAny().(anthropic.TextBlock); ok {
			sb.WriteString(tb.Text)
		}
	}
	text := sb.String()

	switch resp.StopReason {
	case anthropic.StopReasonEndTurn, anthropic.StopReasonStopSequence:
		// A complete answer.
	case anthropic.StopReasonMaxTokens:
		return nil, fmt.Errorf("%w: anthropic stopped with stop reason %q at max_tokens=%d after %d output tokens (%d bytes of text so far)",
			llmerrors.ErrTruncated, resp.StopReason, maxTokens, resp.Usage.OutputTokens, len(text))
	case anthropic.StopReasonModelContextWindowExceeded:
		return nil, fmt.Errorf("%w: anthropic stopped with stop reason %q: the model's context window is full (%d input tokens, %d output tokens)",
			llmerrors.ErrTruncated, resp.StopReason, resp.Usage.InputTokens, resp.Usage.OutputTokens)
	case anthropic.StopReasonRefusal:
		return nil, refusalError(resp.StopDetails)
	case "":
		// The stream closed without an error before the message was
		// finished: the connection was cut between two events.
		return nil, fmt.Errorf("%w: anthropic response stream ended before the message was complete", llmerrors.ErrTransient)
	default:
		return nil, fmt.Errorf("anthropic stopped with unexpected stop reason %q", resp.StopReason)
	}

	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("%w: anthropic answered with stop reason %q and %d output tokens but no text block",
			llmerrors.ErrNoText, resp.StopReason, resp.Usage.OutputTokens)
	}

	totalTokens := int(resp.Usage.InputTokens + resp.Usage.OutputTokens)
	genInfo := map[string]any{
		"StopReason":   string(resp.StopReason),
		"InputTokens":  int(resp.Usage.InputTokens),
		"OutputTokens": int(resp.Usage.OutputTokens),
		"TotalTokens":  totalTokens,
	}

	return &llms.ContentResponse{
		Choices: []*llms.ContentChoice{
			{
				Content:        text,
				StopReason:     string(resp.StopReason),
				GenerationInfo: genInfo,
			},
		},
	}, nil
}

// refusalError describes a declined request. The category and explanation are
// optional in the API response.
func refusalError(details anthropic.RefusalStopDetails) error {
	var parts []string
	if details.Category != "" {
		parts = append(parts, "category "+string(details.Category))
	}
	if details.Explanation != "" {
		parts = append(parts, details.Explanation)
	}
	if len(parts) == 0 {
		return fmt.Errorf("%w: anthropic stopped with stop reason \"refusal\"", llmerrors.ErrRefused)
	}
	return fmt.Errorf("%w: anthropic stopped with stop reason \"refusal\" (%s)", llmerrors.ErrRefused, strings.Join(parts, ": "))
}

// requestError classifies a failed request. ctx is the caller's context and
// requestCtx the one the request ran in, which also carries the provider's
// own timeout.
func (p *Provider) requestError(ctx, requestCtx context.Context, err error) error {
	// The caller gave up (cancelled, or its own deadline passed). That says
	// nothing about the service, so it gets no class; errors.Is still finds
	// the context error.
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(err, ctxErr) {
			return fmt.Errorf("anthropic request stopped: %w", err)
		}
		return fmt.Errorf("anthropic request stopped: %w (%v)", ctxErr, err)
	}

	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		return classifyAPIError(apiErr)
	}

	if requestCtx.Err() != nil {
		return fmt.Errorf("%w: anthropic request did not finish within %s: %w", llmerrors.ErrTransient, p.timeout, context.DeadlineExceeded)
	}
	// Everything else is a failure of the connection: it could not be opened,
	// it dropped, the stream stayed silent past the idle timeout, or an event
	// arrived damaged.
	return fmt.Errorf("%w: anthropic connection failed: %w", llmerrors.ErrTransient, err)
}

// accountErrorCodes are the API error codes that mean the organization cannot
// make requests until someone changes its billing or standing. Some of them
// arrive with status 429, which would otherwise read as a rate limit.
var accountErrorCodes = map[anthropic.ErrorCode]bool{
	anthropic.ErrorCodeEnforcedSpendLimitReached:            true,
	anthropic.ErrorCodeContractSpendLimitReached:            true,
	anthropic.ErrorCodeOrganizationOnHold:                   true,
	anthropic.ErrorCodeLinkedBillingRequired:                true,
	anthropic.ErrorCodeLinkedOrganizationBillingUnavailable: true,
	anthropic.ErrorCodeLinkedOrganizationSpendLimitReached:  true,
}

// statusForErrorType maps the error type of an error event inside a stream to
// the HTTP status the same error has as a response. Such an event has no
// status of its own: the stream had already started with 200.
var statusForErrorType = map[string]int{
	"invalid_request_error": 400,
	"authentication_error":  401,
	"billing_error":         402,
	"permission_error":      403,
	"not_found_error":       404,
	"request_too_large":     413,
	"rate_limit_error":      429,
	"api_error":             500,
	"timeout_error":         504,
	"overloaded_error":      529,
}

// classifyAPIError wraps an error response of the API (or an error event in a
// stream) with the class it belongs to.
func classifyAPIError(apiErr *anthropic.Error) error {
	status := apiErr.StatusCode
	if status < 400 {
		status = statusForErrorType[string(apiErr.Type())]
	}

	class := error(nil)
	switch {
	case accountErrorCodes[apiErr.ErrorCode()]:
		class = llmerrors.ErrAccount
	case status == 401, status == 402, status == 403:
		// Invalid or revoked key, billing problem, or no permission for the
		// model or workspace.
		class = llmerrors.ErrAccount
	case status == 404:
		// On the Messages endpoint this is a model that does not exist or
		// that the key may not use.
		class = llmerrors.ErrAccount
	case status == 400 && isBalanceOrSpendLimitMessage(apiErr.Message):
		class = llmerrors.ErrAccount
	case status == 408, status == 429, status >= 500:
		class = llmerrors.ErrTransient
	case status == 0:
		// An error event of a type this code does not know. The stream
		// broke; treat it like any other broken stream.
		class = llmerrors.ErrTransient
	}

	if class == nil {
		return fmt.Errorf("anthropic rejected the request: %w", apiErr)
	}
	wrapped := fmt.Errorf("%w: %w", class, apiErr)
	if class == llmerrors.ErrTransient {
		return llmerrors.WithRetryAfter(wrapped, retryAfter(apiErr))
	}
	return wrapped
}

// isBalanceOrSpendLimitMessage recognises the two account conditions the API
// reports as a plain 400 invalid_request_error without an error code: an
// exhausted credit balance ("Your credit balance is too low to access the
// Anthropic API...") and a spend limit the organization set for itself.
// There is nothing but the message to tell them from a malformed request.
func isBalanceOrSpendLimitMessage(message string) bool {
	text := strings.ToLower(message)
	return strings.Contains(text, "credit balance") || strings.Contains(text, "spend limit")
}

// anthropicBlocksFromParts converts langchaingo content parts into Anthropic
// content blocks. For a system message, the concatenated text is also returned
// so the caller can place it in the request's System field.
func anthropicBlocksFromParts(parts []llms.ContentPart) (blocks []anthropic.ContentBlockParamUnion, systemText string, err error) {
	for _, part := range parts {
		switch v := part.(type) {
		case llms.TextContent:
			blocks = append(blocks, anthropic.NewTextBlock(v.Text))
			systemText += v.Text
		case llms.BinaryContent:
			mediaType := v.MIMEType
			if mediaType == "" {
				mediaType = "image/jpeg"
			}
			blocks = append(blocks, anthropic.NewImageBlockBase64(mediaType, base64.StdEncoding.EncodeToString(v.Data)))
		case llms.ImageURLContent:
			// Handle both real URLs and data: URIs (the format used by the
			// OpenAI-style image path) so the provider works regardless of caller.
			if mediaType, data, ok := parseDataURI(v.URL); ok {
				blocks = append(blocks, anthropic.NewImageBlockBase64(mediaType, data))
			} else {
				blocks = append(blocks, anthropic.NewImageBlock(anthropic.URLImageSourceParam{URL: v.URL}))
			}
		default:
			return nil, "", fmt.Errorf("unsupported content part type %T", part)
		}
	}
	return blocks, systemText, nil
}

// parseDataURI extracts the media type and base64 payload from a
// "data:<media>;base64,<data>" URI. ok is false for non-data URIs.
func parseDataURI(uri string) (mediaType, data string, ok bool) {
	if !strings.HasPrefix(uri, "data:") {
		return "", "", false
	}
	comma := strings.IndexByte(uri, ',')
	if comma == -1 {
		return "", "", false
	}
	header := uri[len("data:"):comma]
	if !strings.Contains(header, "base64") {
		return "", "", false
	}
	mediaType = strings.TrimSuffix(header, ";base64")
	if mediaType == "" {
		mediaType = "image/jpeg"
	}
	return mediaType, uri[comma+1:], true
}

// Call implements the llms.Model interface for compatibility with langchaingo.
func (p *Provider) Call(ctx context.Context, prompt string, opts ...llms.CallOption) (string, error) {
	resp, err := p.GenerateContent(ctx, []llms.MessageContent{
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: prompt}}},
	}, opts...)
	if err != nil {
		return "", err
	}
	if len(resp.Choices) == 0 {
		return "", fmt.Errorf("anthropic provider returned no choices")
	}
	return resp.Choices[0].Content, nil
}

// ProviderName returns the provider name.
func (p *Provider) ProviderName() string {
	return "anthropic"
}
