package anthropicllm

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/tmc/langchaingo/llms"
)

// anthropicDefaultMaxTokens is used when a caller does not specify max_tokens.
// Anthropic requires max_tokens; classification/title prompts are short, but we
// keep generous headroom for summaries / custom-fields JSON / ad-hoc analysis.
const anthropicDefaultMaxTokens = 8192

// Provider implements langchaingo's llms.Model using the official
// anthropic-sdk-go. It exists because langchaingo's bundled Anthropic client
// does not fit current Claude models: they always think before answering, and
// that client takes the leading thinking block for the answer, so the caller
// gets empty text. This provider:
//   - returns the text blocks of the response and ignores thinking blocks;
//   - omits temperature/top_p/top_k entirely (the SDK skips unset param.Opt
//     fields) and sends no thinking configuration, both of which current
//     models reject;
//   - streams responses, so any max_tokens works (the API requires streaming
//     for a large max_tokens); and
//   - handles both text and vision (image) input for classification and OCR.
type Provider struct {
	client anthropic.Client
	model  string
}

// New creates a provider for the given model and API key.
func New(model, apiKey string) (*Provider, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("ANTHROPIC_API_KEY is not set")
	}
	if model == "" {
		return nil, fmt.Errorf("anthropic model is not set")
	}
	return &Provider{
		client: anthropic.NewClient(option.WithAPIKey(apiKey)),
		model:  model,
	}, nil
}

// GenerateContent implements the llms.Model interface. It maps langchaingo
// message parts (text and binary/URL images) to Anthropic content blocks and
// never sends temperature/top_p/top_k.
func (p *Provider) GenerateContent(ctx context.Context, messages []llms.MessageContent, opts ...llms.CallOption) (*llms.ContentResponse, error) {
	callOpts := llms.CallOptions{}
	for _, o := range opts {
		o(&callOpts)
	}

	maxTokens := int64(anthropicDefaultMaxTokens)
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

	params := anthropic.MessageNewParams{
		Model:     anthropic.Model(p.model),
		MaxTokens: maxTokens,
		Messages:  apiMessages,
		// Temperature/TopP/TopK are intentionally left unset — the SDK omits
		// unset param.Opt fields, and Opus 4.7+ reject these parameters.
	}
	if len(system) > 0 {
		params.System = system
	}

	// Stream the response. The API requires streaming for requests whose
	// max_tokens could exceed the ~10-minute non-streaming limit (max_tokens
	// above ~16K), so always streaming makes the provider robust to any
	// configured max_tokens / VISION_LLM_MAX_TOKENS. The accumulated Message is
	// equivalent to a non-streaming response (same Content/StopReason/Usage).
	stream := p.client.Messages.NewStreaming(ctx, params)
	var resp anthropic.Message
	for stream.Next() {
		if err := resp.Accumulate(stream.Current()); err != nil {
			return nil, fmt.Errorf("anthropic stream accumulate error: %w", err)
		}
	}
	if err := stream.Err(); err != nil {
		return nil, fmt.Errorf("anthropic streaming error: %w", err)
	}

	var sb strings.Builder
	for _, block := range resp.Content {
		if tb, ok := block.AsAny().(anthropic.TextBlock); ok {
			sb.WriteString(tb.Text)
		}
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
				Content:        sb.String(),
				StopReason:     string(resp.StopReason),
				GenerationInfo: genInfo,
			},
		},
	}, nil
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
