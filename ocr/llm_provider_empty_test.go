package ocr

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"paperless-gpt/internal/llmerrors"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms/openai"
)

// A thinking model behind an OpenAI-compatible server (e.g. Qwen in LM Studio)
// can spend its whole token budget on reasoning and return empty content with
// finish_reason "length". That is a cut-off answer: the page has not been
// transcribed, so it must not come back as a successful blank page (it would
// be stored as the page's text and the document marked complete). The log
// must say why there is no text.
func TestProcessImage_EmptyContentFromTokenLimitIsTruncatedNotBlank(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"qwen3.5-9b","choices":[{"index":0,` +
			`"message":{"role":"assistant","content":"","reasoning_content":"Let me look at the image..."},` +
			`"finish_reason":"length"}],"usage":{"prompt_tokens":900,"completion_tokens":4096,"total_tokens":4996}}`))
	}))
	defer srv.Close()

	llm, err := openai.New(openai.WithModel("qwen3.5-9b"), openai.WithToken("test-key"), openai.WithBaseURL(srv.URL))
	require.NoError(t, err)

	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(logrus.StandardLogger().Out)

	provider := &LLMProvider{provider: "openai", model: "qwen3.5-9b", llm: llm, prompt: "OCR this"}
	result, err := provider.ProcessImage(context.Background(), testJPEG(t), 3)

	require.Error(t, err)
	assert.Nil(t, result)
	assert.ErrorIs(t, err, llmerrors.ErrTruncated)
	degenerate := AsDegenerateOutput(err)
	require.NotNil(t, degenerate)
	assert.Equal(t, DegenerateReasonTokenLimit, degenerate.Reason)
	assert.False(t, degenerate.NoText, "a cut-off answer is not a page without text")
	assert.Equal(t, 2, requests, "the page is regenerated once before it is rejected")
	assert.Contains(t, logs.String(), "Vision model returned no text for this page")
	assert.Contains(t, logs.String(), "stop_reason=length")
}
