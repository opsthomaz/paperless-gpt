package anthropicllm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
)

// sseEvent renders one server-sent event the way the Messages API streams it.
func sseEvent(eventType string, data string) string {
	return fmt.Sprintf("event: %s\ndata: %s\n\n", eventType, data)
}

// messageStream builds a complete Messages API event stream. Each content
// block is given as its type ("thinking" or "text") and the text it carries.
func messageStream(stopReason string, inputTokens, outputTokens int, blocks ...[2]string) string {
	var sb strings.Builder
	sb.WriteString(sseEvent("message_start", fmt.Sprintf(
		`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":%d,"output_tokens":1}}}`,
		inputTokens)))
	for i, block := range blocks {
		kind, text := block[0], block[1]
		encoded, _ := json.Marshal(text)
		switch kind {
		case "thinking":
			sb.WriteString(sseEvent("content_block_start", fmt.Sprintf(
				`{"type":"content_block_start","index":%d,"content_block":{"type":"thinking","thinking":"","signature":""}}`, i)))
			if text != "" {
				sb.WriteString(sseEvent("content_block_delta", fmt.Sprintf(
					`{"type":"content_block_delta","index":%d,"delta":{"type":"thinking_delta","thinking":%s}}`, i, encoded)))
			}
			sb.WriteString(sseEvent("content_block_delta", fmt.Sprintf(
				`{"type":"content_block_delta","index":%d,"delta":{"type":"signature_delta","signature":"c2ln"}}`, i)))
		default:
			sb.WriteString(sseEvent("content_block_start", fmt.Sprintf(
				`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, i)))
			// Split the text over two deltas, as the API does for longer answers.
			half := len(text) / 2
			for _, piece := range []string{text[:half], text[half:]} {
				if piece == "" {
					continue
				}
				pieceJSON, _ := json.Marshal(piece)
				sb.WriteString(sseEvent("content_block_delta", fmt.Sprintf(
					`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":%s}}`, i, pieceJSON)))
			}
		}
		sb.WriteString(sseEvent("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i)))
	}
	sb.WriteString(sseEvent("message_delta", fmt.Sprintf(
		`{"type":"message_delta","delta":{"stop_reason":%q,"stop_sequence":null},"usage":{"output_tokens":%d}}`,
		stopReason, outputTokens)))
	sb.WriteString(sseEvent("message_stop", `{"type":"message_stop"}`))
	return sb.String()
}

// fakeAPI is a stand-in for the Messages API that records request bodies and
// answers every request with the same response.
type fakeAPI struct {
	mu       sync.Mutex
	bodies   []map[string]any
	headers  []http.Header
	status   int
	response string
}

func (f *fakeAPI) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var body map[string]any
		require.NoError(t, json.Unmarshal(raw, &body))
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		f.headers = append(f.headers, r.Header.Clone())
		f.mu.Unlock()

		assert.Equal(t, "/v1/messages", r.URL.Path)
		if f.status != 0 && f.status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			// Tell the SDK not to retry, so error tests stay fast.
			w.Header().Set("x-should-retry", "false")
			w.WriteHeader(f.status)
			_, _ = w.Write([]byte(f.response))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(f.response))
	}
}

func (f *fakeAPI) lastBody(t *testing.T) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	require.NotEmpty(t, f.bodies, "no request reached the fake API")
	return f.bodies[len(f.bodies)-1]
}

// newTestProvider points a provider at a fake Messages API. The SDK reads the
// base URL from ANTHROPIC_BASE_URL when the client is created.
func newTestProvider(t *testing.T, api *fakeAPI, model string) *Provider {
	t.Helper()
	srv := httptest.NewServer(api.handler(t))
	t.Cleanup(srv.Close)
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
	provider, err := New(model, "test-key")
	require.NoError(t, err)
	return provider
}

func humanText(text string) []llms.MessageContent {
	return []llms.MessageContent{{
		Role:  llms.ChatMessageTypeHuman,
		Parts: []llms.ContentPart{llms.TextContent{Text: text}},
	}}
}

func TestNew_RequiresKeyAndModel(t *testing.T) {
	_, err := New("claude-opus-5-5", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ANTHROPIC_API_KEY is not set")

	_, err = New("", "test-key")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "model is not set")

	provider, err := New("claude-opus-5-5", "test-key")
	require.NoError(t, err)
	assert.Equal(t, "anthropic", provider.ProviderName())
}

// The answer is the text block. Current models always think first, so the
// response starts with a thinking block that must not be taken for the answer.
func TestGenerateContent_ReadsTextNotThinking(t *testing.T) {
	api := &fakeAPI{response: messageStream("end_turn", 25, 15,
		[2]string{"thinking", ""},
		[2]string{"text", "Invoice 42"},
	)}
	provider := newTestProvider(t, api, "claude-opus-5-5")

	resp, err := provider.GenerateContent(context.Background(), humanText("What is this?"))
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)
	choice := resp.Choices[0]
	assert.Equal(t, "Invoice 42", choice.Content)
	assert.Equal(t, "end_turn", choice.StopReason)
	assert.Equal(t, "end_turn", choice.GenerationInfo["StopReason"])
	assert.Equal(t, 25, choice.GenerationInfo["InputTokens"])
	assert.Equal(t, 15, choice.GenerationInfo["OutputTokens"])
	assert.Equal(t, 40, choice.GenerationInfo["TotalTokens"])
}

// A summarized thinking block carries text of its own; it still is not part of
// the answer, and several text blocks are joined in order.
func TestGenerateContent_SkipsThinkingTextAndJoinsTextBlocks(t *testing.T) {
	api := &fakeAPI{response: messageStream("end_turn", 10, 20,
		[2]string{"thinking", "The scan shows an invoice."},
		[2]string{"text", "Line one\n"},
		[2]string{"text", "Line two"},
	)}
	provider := newTestProvider(t, api, "claude-opus-5-5")

	resp, err := provider.GenerateContent(context.Background(), humanText("Transcribe"))
	require.NoError(t, err)
	assert.Equal(t, "Line one\nLine two", resp.Choices[0].Content)
}

// Sampling parameters and thinking configuration are rejected by current
// models, so the request must carry none of them. It always streams, and the
// system message goes into the top-level system field.
func TestGenerateContent_RequestShape(t *testing.T) {
	api := &fakeAPI{response: messageStream("end_turn", 5, 5, [2]string{"text", "ok"})}
	provider := newTestProvider(t, api, "claude-opus-5-5")

	messages := []llms.MessageContent{
		{Role: llms.ChatMessageTypeSystem, Parts: []llms.ContentPart{llms.TextContent{Text: "You are terse."}}},
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: "Hello"}}},
	}
	_, err := provider.GenerateContent(context.Background(), messages,
		llms.WithTemperature(0.7), llms.WithTopP(0.9), llms.WithTopK(40), llms.WithMaxTokens(64000))
	require.NoError(t, err)

	body := api.lastBody(t)
	assert.Equal(t, "claude-opus-5-5", body["model"])
	assert.Equal(t, float64(64000), body["max_tokens"])
	assert.Equal(t, true, body["stream"])
	for _, forbidden := range []string{"temperature", "top_p", "top_k", "thinking"} {
		assert.NotContains(t, body, forbidden)
	}

	system, ok := body["system"].([]any)
	require.True(t, ok, "system should be a list of text blocks: %v", body["system"])
	require.Len(t, system, 1)
	assert.Equal(t, "You are terse.", system[0].(map[string]any)["text"])

	apiMessages, ok := body["messages"].([]any)
	require.True(t, ok)
	require.Len(t, apiMessages, 1)
	message := apiMessages[0].(map[string]any)
	assert.Equal(t, "user", message["role"])

	api.mu.Lock()
	header := api.headers[len(api.headers)-1]
	api.mu.Unlock()
	assert.Equal(t, "test-key", header.Get("X-Api-Key"))
}

func TestGenerateContent_DefaultMaxTokens(t *testing.T) {
	api := &fakeAPI{response: messageStream("end_turn", 5, 5, [2]string{"text", "ok"})}
	provider := newTestProvider(t, api, "claude-opus-5-5")

	_, err := provider.GenerateContent(context.Background(), humanText("Hello"))
	require.NoError(t, err)
	assert.Equal(t, float64(anthropicDefaultMaxTokens), api.lastBody(t)["max_tokens"])
}

// Page images arrive as binary parts (the OCR path) or as data: URIs (the
// OpenAI-style path); both become base64 image blocks with their media type.
func TestGenerateContent_ImageParts(t *testing.T) {
	api := &fakeAPI{response: messageStream("end_turn", 1500, 30, [2]string{"text", "page text"})}
	provider := newTestProvider(t, api, "claude-opus-5-5")

	jpegBytes := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}
	pngBase64 := base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x4E, 0x47})
	messages := []llms.MessageContent{{
		Role: llms.ChatMessageTypeHuman,
		Parts: []llms.ContentPart{
			llms.BinaryPart("image/jpeg", jpegBytes),
			llms.BinaryContent{Data: jpegBytes}, // no MIME type: treated as JPEG
			llms.ImageURLPart("data:image/png;base64," + pngBase64),
			llms.ImageURLPart("https://example.com/page.png"),
			llms.TextPart("Transcribe this page."),
		},
	}}
	resp, err := provider.GenerateContent(context.Background(), messages)
	require.NoError(t, err)
	assert.Equal(t, "page text", resp.Choices[0].Content)

	content := api.lastBody(t)["messages"].([]any)[0].(map[string]any)["content"].([]any)
	require.Len(t, content, 5)

	source := func(i int) map[string]any {
		block := content[i].(map[string]any)
		require.Equal(t, "image", block["type"])
		return block["source"].(map[string]any)
	}
	wantJPEG := base64.StdEncoding.EncodeToString(jpegBytes)
	assert.Equal(t, map[string]any{"type": "base64", "media_type": "image/jpeg", "data": wantJPEG}, source(0))
	assert.Equal(t, map[string]any{"type": "base64", "media_type": "image/jpeg", "data": wantJPEG}, source(1))
	assert.Equal(t, map[string]any{"type": "base64", "media_type": "image/png", "data": pngBase64}, source(2))
	assert.Equal(t, map[string]any{"type": "url", "url": "https://example.com/page.png"}, source(3))
	assert.Equal(t, "Transcribe this page.", content[4].(map[string]any)["text"])
}

// The stop reason is passed through unchanged so callers can tell a cut-off
// answer ("max_tokens") or a declined request ("refusal") from a complete one.
func TestGenerateContent_PassesStopReasonThrough(t *testing.T) {
	for _, stopReason := range []string{"max_tokens", "refusal"} {
		t.Run(stopReason, func(t *testing.T) {
			api := &fakeAPI{response: messageStream(stopReason, 100, 64000, [2]string{"text", "partial"})}
			provider := newTestProvider(t, api, "claude-opus-5-5")

			resp, err := provider.GenerateContent(context.Background(), humanText("Transcribe"), llms.WithMaxTokens(64000))
			require.NoError(t, err)
			assert.Equal(t, stopReason, resp.Choices[0].StopReason)
			assert.Equal(t, stopReason, resp.Choices[0].GenerationInfo["StopReason"])
			assert.Equal(t, 64000, resp.Choices[0].GenerationInfo["OutputTokens"])
		})
	}
}

// A response without any text block is an empty answer, not an error.
func TestGenerateContent_EmptyContent(t *testing.T) {
	api := &fakeAPI{response: messageStream("end_turn", 12, 1)}
	provider := newTestProvider(t, api, "claude-opus-5-5")

	resp, err := provider.GenerateContent(context.Background(), humanText("67"))
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)
	assert.Empty(t, resp.Choices[0].Content)
}

func TestGenerateContent_APIError(t *testing.T) {
	api := &fakeAPI{
		status:   http.StatusBadRequest,
		response: `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens: too large"}}`,
	}
	provider := newTestProvider(t, api, "claude-opus-5-5")

	_, err := provider.GenerateContent(context.Background(), humanText("Hello"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "anthropic streaming error")
	assert.Contains(t, err.Error(), "400")
	assert.Contains(t, err.Error(), "max_tokens: too large")
}

func TestGenerateContent_RejectsEmptyAndUnsupportedInput(t *testing.T) {
	provider, err := New("claude-opus-5-5", "test-key")
	require.NoError(t, err)

	_, err = provider.GenerateContent(context.Background(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no message content provided")

	// Only a system message: nothing to answer.
	_, err = provider.GenerateContent(context.Background(), []llms.MessageContent{{
		Role:  llms.ChatMessageTypeSystem,
		Parts: []llms.ContentPart{llms.TextContent{Text: "system only"}},
	}})
	require.Error(t, err)

	_, err = provider.GenerateContent(context.Background(), []llms.MessageContent{{
		Role:  llms.ChatMessageTypeHuman,
		Parts: []llms.ContentPart{llms.ToolCall{ID: "1"}},
	}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported content part type")
}

func TestCall(t *testing.T) {
	api := &fakeAPI{response: messageStream("end_turn", 5, 2, [2]string{"thinking", ""}, [2]string{"text", "OK"})}
	provider := newTestProvider(t, api, "claude-opus-5-5")

	reply, err := provider.Call(context.Background(), "Reply with OK")
	require.NoError(t, err)
	assert.Equal(t, "OK", reply)
}

func TestParseDataURI(t *testing.T) {
	tests := []struct {
		uri       string
		mediaType string
		data      string
		ok        bool
	}{
		{"data:image/png;base64,AAAA", "image/png", "AAAA", true},
		{"data:;base64,AAAA", "image/jpeg", "AAAA", true},
		{"data:image/png,AAAA", "", "", false},
		{"data:image/png;base64", "", "", false},
		{"https://example.com/a.png", "", "", false},
	}
	for _, tt := range tests {
		mediaType, data, ok := parseDataURI(tt.uri)
		assert.Equal(t, tt.ok, ok, tt.uri)
		if tt.ok {
			assert.Equal(t, tt.mediaType, mediaType, tt.uri)
			assert.Equal(t, tt.data, data, tt.uri)
		}
	}
}
