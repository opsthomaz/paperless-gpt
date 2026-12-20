package anthropicllm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"paperless-gpt/internal/llmerrors"
	"paperless-gpt/internal/llmusage"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
)

// classes lists every error class, to assert that an error has exactly the
// expected one.
var classes = map[string]error{
	"ErrTruncated": llmerrors.ErrTruncated,
	"ErrRefused":   llmerrors.ErrRefused,
	"ErrAccount":   llmerrors.ErrAccount,
	"ErrTransient": llmerrors.ErrTransient,
	"ErrNoText":    llmerrors.ErrNoText,
}

// assertClass checks that err wraps want and no other class. want nil means
// the error must have no class at all.
func assertClass(t *testing.T, err error, want error) {
	t.Helper()
	require.Error(t, err)
	for name, class := range classes {
		if class == want {
			assert.ErrorIs(t, err, class, "expected class %s in: %v", name, err)
		} else {
			assert.NotErrorIs(t, err, class, "unexpected class %s in: %v", name, err)
		}
	}
}

func errorBody(errorType, message string) string {
	return fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":%q},"request_id":"req_test"}`, errorType, message)
}

func errorBodyWithCode(errorType, message, code string) string {
	return fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":%q,"details":{"error_code":%q}},"request_id":"req_test"}`, errorType, message, code)
}

// Each HTTP error of the Messages API maps to one error class. The errors are
// produced by the SDK from real error responses of a fake endpoint. Every case
// must reach the API exactly once: the provider does not retry, and neither
// may the SDK underneath it.
func TestGenerateContent_HTTPErrorClasses(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		headers    map[string]string
		want       error
		retryAfter time.Duration
	}{
		{name: "400 invalid request has no class", status: 400,
			body: errorBody("invalid_request_error", "max_tokens: 200000 > 128000, which is the maximum allowed number of output tokens")},
		{name: "400 credit balance too low", status: 400, want: llmerrors.ErrAccount,
			body: errorBody("invalid_request_error", "Your credit balance is too low to access the Anthropic API. Please go to Plans & Billing to upgrade or purchase credits.")},
		{name: "400 organization on hold", status: 400, want: llmerrors.ErrAccount,
			body: errorBodyWithCode("invalid_request_error", "This organization has been disabled.", "organization_on_hold")},
		{name: "401 invalid key", status: 401, want: llmerrors.ErrAccount,
			body: errorBody("authentication_error", "invalid x-api-key")},
		{name: "402 billing", status: 402, want: llmerrors.ErrAccount,
			body: errorBody("billing_error", "There is an issue with your billing or payment information.")},
		{name: "403 permission", status: 403, want: llmerrors.ErrAccount,
			body: errorBody("permission_error", "Your API key does not have permission to use the specified resource.")},
		{name: "404 model not found", status: 404, want: llmerrors.ErrAccount,
			body: errorBody("not_found_error", "model: claude-does-not-exist")},
		{name: "413 request too large has no class", status: 413,
			body: errorBody("request_too_large", "Request exceeds the maximum allowed number of bytes.")},
		{name: "408 request timeout", status: 408, want: llmerrors.ErrTransient,
			body: errorBody("timeout_error", "Request timed out.")},
		{name: "429 rate limit with Retry-After", status: 429, want: llmerrors.ErrTransient,
			body:    errorBody("rate_limit_error", "This request would exceed your organization's rate limit."),
			headers: map[string]string{"Retry-After": "7"}, retryAfter: 7 * time.Second},
		{name: "429 rate limit with Retry-After-Ms", status: 429, want: llmerrors.ErrTransient,
			body:    errorBody("rate_limit_error", "This request would exceed your organization's rate limit."),
			headers: map[string]string{"Retry-After-Ms": "1500", "Retry-After": "9"}, retryAfter: 1500 * time.Millisecond},
		{name: "429 without Retry-After", status: 429, want: llmerrors.ErrTransient,
			body: errorBody("rate_limit_error", "Number of request tokens has exceeded your per-minute rate limit.")},
		{name: "429 monthly spend cap is an account problem", status: 429, want: llmerrors.ErrAccount,
			body: errorBodyWithCode("rate_limit_error", "You have reached your API usage limits.", "enforced_spend_limit_reached")},
		{name: "429 contract spend limit is an account problem", status: 429, want: llmerrors.ErrAccount,
			body: errorBodyWithCode("rate_limit_error", "The organization has reached the spend limit of its contract.", "contract_spend_limit_reached")},
		{name: "500 api error", status: 500, want: llmerrors.ErrTransient,
			body: errorBody("api_error", "Internal server error")},
		{name: "503 unavailable", status: 503, want: llmerrors.ErrTransient,
			body: errorBody("overloaded_error", "Service unavailable")},
		{name: "504 timeout", status: 504, want: llmerrors.ErrTransient,
			body: errorBody("timeout_error", "The request timed out while processing.")},
		{name: "529 overloaded", status: 529, want: llmerrors.ErrTransient,
			body: errorBody("overloaded_error", "Overloaded")},
		{name: "502 from a proxy without a JSON body", status: 502, want: llmerrors.ErrTransient,
			body: "<html>bad gateway</html>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := &fakeAPI{status: tt.status, response: tt.body, responseHeaders: tt.headers}
			provider := newTestProvider(t, api, "claude-opus-5-5")

			resp, err := provider.GenerateContent(context.Background(), humanText("Hello"))
			assert.Nil(t, resp)
			assertClass(t, err, tt.want)
			assert.Equal(t, 1, api.requests(), "one logical call must be one HTTP request")

			// The SDK error stays reachable for callers that want the status.
			var apiErr *anthropic.Error
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, tt.status, apiErr.StatusCode)

			delay, ok := llmerrors.RetryAfter(err)
			assert.Equal(t, tt.retryAfter > 0, ok)
			assert.Equal(t, tt.retryAfter, delay)
		})
	}
}

// A stop reason other than a normal end means the text is not an answer. The
// provider must return the matching error and no response, even when text
// arrived before the stop.
func TestGenerateContent_StopReasonClasses(t *testing.T) {
	tests := []struct {
		name       string
		stopReason string
		blocks     [][2]string
		want       error
	}{
		{name: "max_tokens after partial text", stopReason: "max_tokens", want: llmerrors.ErrTruncated,
			blocks: [][2]string{{"thinking", ""}, {"text", "# Page 1\nFirst half of the page, cut mid-sent"}}},
		{name: "max_tokens spent on thinking alone", stopReason: "max_tokens", want: llmerrors.ErrTruncated,
			blocks: [][2]string{{"thinking", ""}}},
		{name: "context window full", stopReason: "model_context_window_exceeded", want: llmerrors.ErrTruncated,
			blocks: [][2]string{{"text", "partial"}}},
		{name: "refusal without text", stopReason: "refusal", want: llmerrors.ErrRefused},
		{name: "refusal in mid-stream after text", stopReason: "refusal", want: llmerrors.ErrRefused,
			blocks: [][2]string{{"thinking", ""}, {"text", "The first lines of the page were already transcribed"}}},
		{name: "end_turn without any text", stopReason: "end_turn", want: llmerrors.ErrNoText,
			blocks: [][2]string{{"thinking", ""}}},
		{name: "end_turn with whitespace only", stopReason: "end_turn", want: llmerrors.ErrNoText,
			blocks: [][2]string{{"text", " \n"}}},
		{name: "pause_turn is unexpected and has no class", stopReason: "pause_turn",
			blocks: [][2]string{{"text", "partial"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := &fakeAPI{response: messageStream(tt.stopReason, 1800, 8192, tt.blocks...)}
			provider := newTestProvider(t, api, "claude-opus-5-5")

			resp, err := provider.GenerateContent(context.Background(), humanText("Transcribe"))
			assert.Nil(t, resp, "no partial text may be returned as an answer")
			assertClass(t, err, tt.want)
			assert.Contains(t, err.Error(), tt.stopReason)
		})
	}
}

// A refusal carries its category and explanation when the API gives them.
func TestGenerateContent_RefusalDetails(t *testing.T) {
	stream := sseEvent("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}`) +
		sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"refusal","stop_sequence":null,"stop_details":{"type":"refusal","category":"cyber","explanation":"The request was declined by a safety classifier."}},"usage":{"output_tokens":3}}`) +
		sseEvent("message_stop", `{"type":"message_stop"}`)
	provider := newTestProvider(t, &fakeAPI{response: stream}, "claude-opus-5-5")

	_, err := provider.GenerateContent(context.Background(), humanText("Transcribe"))
	assertClass(t, err, llmerrors.ErrRefused)
	assert.Contains(t, err.Error(), "cyber")
	assert.Contains(t, err.Error(), "declined by a safety classifier")
}

// Complete answers keep their stop reason on the choice.
func TestGenerateContent_CompleteAnswersKeepStopReason(t *testing.T) {
	for _, stopReason := range []string{"end_turn", "stop_sequence"} {
		t.Run(stopReason, func(t *testing.T) {
			api := &fakeAPI{response: messageStream(stopReason, 100, 20, [2]string{"thinking", ""}, [2]string{"text", "Invoice"})}
			provider := newTestProvider(t, api, "claude-opus-5-5")

			resp, err := provider.GenerateContent(context.Background(), humanText("Classify"))
			require.NoError(t, err)
			assert.Equal(t, "Invoice", resp.Choices[0].Content)
			assert.Equal(t, stopReason, resp.Choices[0].StopReason)
			assert.Equal(t, stopReason, resp.Choices[0].GenerationInfo["StopReason"])
			assert.Equal(t, 100, resp.Choices[0].GenerationInfo["InputTokens"])
			assert.Equal(t, 20, resp.Choices[0].GenerationInfo["OutputTokens"])
			assert.Equal(t, 120, resp.Choices[0].GenerationInfo["TotalTokens"])
		})
	}
}

// streamPrefix is the start of a response stream up to and including a text
// delta, without the events that finish the message.
func streamPrefix() string {
	full := messageStream("end_turn", 10, 5, [2]string{"text", "partial text"})
	cut := len(full) - len(sseEvent("content_block_stop", `{"type":"content_block_stop","index":0}`)) -
		len(sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}}`)) -
		len(sseEvent("message_stop", `{"type":"message_stop"}`))
	return full[:cut]
}

// Errors that arrive after the response started (HTTP 200) are classified by
// their error type; a stream that just ends is a dropped connection.
func TestGenerateContent_MidStreamFailures(t *testing.T) {
	tests := []struct {
		name string
		tail string // what follows the partial stream
		want error
	}{
		{name: "overloaded_error event", want: llmerrors.ErrTransient,
			tail: sseEvent("error", errorBody("overloaded_error", "Overloaded"))},
		{name: "api_error event", want: llmerrors.ErrTransient,
			tail: sseEvent("error", errorBody("api_error", "Internal server error"))},
		{name: "rate_limit_error event", want: llmerrors.ErrTransient,
			tail: sseEvent("error", errorBody("rate_limit_error", "rate limited"))},
		{name: "authentication_error event", want: llmerrors.ErrAccount,
			tail: sseEvent("error", errorBody("authentication_error", "invalid x-api-key"))},
		{name: "billing_error event", want: llmerrors.ErrAccount,
			tail: sseEvent("error", errorBody("billing_error", "billing problem"))},
		{name: "invalid_request_error event has no class",
			tail: sseEvent("error", errorBody("invalid_request_error", "image exceeds the size limit"))},
		{name: "error event of an unknown type", want: llmerrors.ErrTransient,
			tail: sseEvent("error", errorBody("some_future_error", "something new"))},
		{name: "stream closed cleanly before the message was complete", want: llmerrors.ErrTransient},
		{name: "damaged event", want: llmerrors.ErrTransient,
			tail: sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_del`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := &fakeAPI{response: streamPrefix() + tt.tail}
			provider := newTestProvider(t, api, "claude-opus-5-5")

			resp, err := provider.GenerateContent(context.Background(), humanText("Transcribe"))
			assert.Nil(t, resp, "partial text must not be returned")
			assertClass(t, err, tt.want)
			assert.Equal(t, 1, api.requests())
		})
	}
}

// connTracker records the state of every connection of a test server, so a
// test can prove the provider left none open and busy.
type connTracker struct {
	mu     sync.Mutex
	states map[net.Conn]http.ConnState
}

func (c *connTracker) track(conn net.Conn, state http.ConnState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.states == nil {
		c.states = map[net.Conn]http.ConnState{}
	}
	c.states[conn] = state
}

// busy returns the number of connections that are neither closed nor idle.
func (c *connTracker) busy() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, state := range c.states {
		if state != http.StateClosed && state != http.StateIdle && state != http.StateHijacked {
			n++
		}
	}
	return n
}

// newTrackedProvider is newHandlerProvider with connection tracking.
func newTrackedProvider(t *testing.T, handler http.HandlerFunc, opts ...Option) (*Provider, *connTracker) {
	t.Helper()
	tracker := &connTracker{}
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ConnState = tracker.track
	srv.Start()
	t.Cleanup(srv.Close)
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
	provider, err := New("claude-opus-5-5", "test-key", opts...)
	require.NoError(t, err)
	return provider, tracker
}

// stallAfterStart answers with the first stream event and then stays silent
// until the client goes away or the test ends.
func stallAfterStart(t *testing.T) http.HandlerFunc {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	first := sseEvent("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}`)
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = readAll(r)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(first))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
}

// neverAnswer reads the request and then sends nothing at all. Reading comes
// first for a reason: a Go HTTP server only notices that a client has gone
// once the request body was consumed. A handler that skips it and waits on the
// request context never returns, whatever the client does, and the test
// server then cannot shut down.
func neverAnswer(t *testing.T) http.HandlerFunc {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	return func(_ http.ResponseWriter, r *http.Request) {
		_, _ = readAll(r)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
}

func readAll(r *http.Request) (int64, error) {
	buf := make([]byte, 32*1024)
	var total int64
	for {
		n, err := r.Body.Read(buf)
		total += int64(n)
		if err != nil {
			return total, err
		}
	}
}

// waitNotBusy waits until the server has no connection in use.
func waitNotBusy(t *testing.T, tracker *connTracker) {
	t.Helper()
	require.Eventually(t, func() bool { return tracker.busy() == 0 }, 5*time.Second, 10*time.Millisecond,
		"the provider left a connection open and in use")
}

// A request the caller cancels or lets time out returns promptly, keeps the
// context error visible, gets no error class (it says nothing about the
// service) and leaves no connection behind. The handlers here do not finish on
// their own, so a connection left open would keep the test server from
// shutting down.
func TestGenerateContent_CallerContextEnds(t *testing.T) {
	handlers := map[string]func(*testing.T) http.HandlerFunc{
		"before the response starts": neverAnswer,
		"in mid-stream":              stallAfterStart,
	}
	for name, handler := range handlers {
		t.Run("deadline "+name, func(t *testing.T) {
			provider, tracker := newTrackedProvider(t, handler(t))
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()

			start := time.Now()
			_, err := provider.GenerateContent(ctx, humanText("Hello"))
			assert.Less(t, time.Since(start), 5*time.Second)
			assertClass(t, err, nil)
			assert.ErrorIs(t, err, context.DeadlineExceeded)
			waitNotBusy(t, tracker)
		})
		t.Run("cancel "+name, func(t *testing.T) {
			provider, tracker := newTrackedProvider(t, handler(t))
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(300*time.Millisecond, cancel)

			start := time.Now()
			_, err := provider.GenerateContent(ctx, humanText("Hello"))
			assert.Less(t, time.Since(start), 5*time.Second)
			assertClass(t, err, nil)
			assert.ErrorIs(t, err, context.Canceled)
			waitNotBusy(t, tracker)
		})
	}
}

// The provider's own request timeout ends a request that takes too long, as a
// temporary failure. The caller's context is still alive.
func TestGenerateContent_RequestTimeout(t *testing.T) {
	handlers := map[string]func(*testing.T) http.HandlerFunc{
		"before the response starts": neverAnswer,
		"in mid-stream":              stallAfterStart,
	}
	for name, handler := range handlers {
		t.Run(name, func(t *testing.T) {
			provider, tracker := newTrackedProvider(t, handler(t), WithRequestTimeout(300*time.Millisecond))

			start := time.Now()
			_, err := provider.GenerateContent(context.Background(), humanText("Hello"))
			assert.Less(t, time.Since(start), 5*time.Second)
			assertClass(t, err, llmerrors.ErrTransient)
			assert.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Contains(t, err.Error(), "300ms")
			waitNotBusy(t, tracker)
		})
	}
}

// A stream that stops delivering bytes ends with a temporary failure once the
// idle timeout passes, long before the request timeout.
func TestGenerateContent_StalledStream(t *testing.T) {
	provider, tracker := newTrackedProvider(t, stallAfterStart(t),
		WithRequestTimeout(time.Minute), WithStreamIdleTimeout(300*time.Millisecond))

	start := time.Now()
	_, err := provider.GenerateContent(context.Background(), humanText("Hello"))
	assert.Less(t, time.Since(start), 5*time.Second)
	assertClass(t, err, llmerrors.ErrTransient)
	waitNotBusy(t, tracker)
}

// With both timeouts disabled the request is bounded by the caller alone.
func TestGenerateContent_TimeoutsCanBeDisabled(t *testing.T) {
	provider, tracker := newTrackedProvider(t, stallAfterStart(t), WithRequestTimeout(0), WithStreamIdleTimeout(0))
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := provider.GenerateContent(ctx, humanText("Hello"))
	assert.GreaterOrEqual(t, time.Since(start), 500*time.Millisecond, "nothing but the caller's deadline may end the request")
	assertClass(t, err, nil)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	waitNotBusy(t, tracker)
}

// A connection that is reset, or a server that cannot be reached, is a
// temporary failure.
func TestGenerateContent_ConnectionFailures(t *testing.T) {
	t.Run("connection closed without a response", func(t *testing.T) {
		provider := newHandlerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = readAll(r)
			conn, _, err := w.(http.Hijacker).Hijack()
			require.NoError(t, err)
			_ = conn.Close()
		}, "claude-opus-5-5")

		_, err := provider.GenerateContent(context.Background(), humanText("Hello"))
		assertClass(t, err, llmerrors.ErrTransient)
	})

	t.Run("connection reset in mid-stream", func(t *testing.T) {
		provider := newHandlerProvider(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = readAll(r)
			conn, buf, err := w.(http.Hijacker).Hijack()
			require.NoError(t, err)
			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
			chunk := streamPrefix()
			_, _ = fmt.Fprintf(buf, "%x\r\n%s\r\n", len(chunk), chunk)
			_ = buf.Flush()
			// An abortive close: the client sees a reset, not a clean end.
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetLinger(0)
			}
			_ = conn.Close()
		}, "claude-opus-5-5")

		_, err := provider.GenerateContent(context.Background(), humanText("Hello"))
		assertClass(t, err, llmerrors.ErrTransient)
	})

	t.Run("server not reachable", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
		srv.Close()
		provider, err := New("claude-opus-5-5", "test-key")
		require.NoError(t, err)

		_, err = provider.GenerateContent(context.Background(), humanText("Hello"))
		assertClass(t, err, llmerrors.ErrTransient)
	})
}

// A finished request leaves its connection idle, ready for reuse, and an
// error response does not leave it in use either.
func TestGenerateContent_ReleasesConnection(t *testing.T) {
	t.Run("after a complete answer", func(t *testing.T) {
		api := &fakeAPI{response: messageStream("end_turn", 5, 5, [2]string{"text", "ok"})}
		provider, tracker := newTrackedProvider(t, api.handler(t))
		for range 3 {
			_, err := provider.GenerateContent(context.Background(), humanText("Hello"))
			require.NoError(t, err)
		}
		waitNotBusy(t, tracker)
		tracker.mu.Lock()
		defer tracker.mu.Unlock()
		assert.Len(t, tracker.states, 1, "three sequential requests should reuse one connection")
	})

	t.Run("after a truncated answer", func(t *testing.T) {
		api := &fakeAPI{response: messageStream("max_tokens", 5, 5, [2]string{"text", "cut"})}
		provider, tracker := newTrackedProvider(t, api.handler(t))
		_, err := provider.GenerateContent(context.Background(), humanText("Hello"))
		require.ErrorIs(t, err, llmerrors.ErrTruncated)
		waitNotBusy(t, tracker)
	})

	t.Run("after an error response", func(t *testing.T) {
		api := &fakeAPI{status: 529, response: errorBody("overloaded_error", "Overloaded")}
		provider, tracker := newTrackedProvider(t, api.handler(t))
		_, err := provider.GenerateContent(context.Background(), humanText("Hello"))
		require.ErrorIs(t, err, llmerrors.ErrTransient)
		waitNotBusy(t, tracker)
	})
}

// The effort setting goes out as output_config.effort; without one the field
// is absent so the model's default applies.
func TestGenerateContent_Effort(t *testing.T) {
	for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
		t.Run(level, func(t *testing.T) {
			api := &fakeAPI{response: messageStream("end_turn", 5, 5, [2]string{"text", "ok"})}
			provider := newTestProvider(t, api, "claude-opus-5-5", WithEffort(level))

			_, err := provider.GenerateContent(context.Background(), humanText("Hello"))
			require.NoError(t, err)
			assert.Equal(t, map[string]any{"effort": level}, api.lastBody(t)["output_config"])
		})
	}

	t.Run("unset sends no field", func(t *testing.T) {
		api := &fakeAPI{response: messageStream("end_turn", 5, 5, [2]string{"text", "ok"})}
		provider := newTestProvider(t, api, "claude-opus-5-5", WithEffort(""))

		_, err := provider.GenerateContent(context.Background(), humanText("Hello"))
		require.NoError(t, err)
		assert.NotContains(t, api.lastBody(t), "output_config")
	})

	t.Run("invalid level is rejected at construction", func(t *testing.T) {
		_, err := New("claude-opus-5-5", "test-key", WithEffort("extreme"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `invalid effort "extreme"`)
		assert.Error(t, ValidateEffort("High"), "levels are case-sensitive, as the API is")
		assert.NoError(t, ValidateEffort(""))
	})
}

// With derives a provider with other settings and leaves the original alone.
func TestProvider_With(t *testing.T) {
	api := &fakeAPI{response: messageStream("end_turn", 5, 5, [2]string{"text", "ok"})}
	base := newTestProvider(t, api, "claude-opus-5-5")

	vision, err := base.With(WithEffort("high"), WithRequestTimeout(20*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, "high", vision.effort)
	assert.Equal(t, 20*time.Minute, vision.timeout)
	assert.Empty(t, base.effort)
	assert.Equal(t, DefaultRequestTimeout, base.timeout)
	assert.Equal(t, DefaultStreamIdleTimeout, base.idleTimeout)

	_, err = base.With(WithEffort("nope"))
	require.Error(t, err)

	_, err = vision.GenerateContent(context.Background(), humanText("Hello"))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"effort": "high"}, api.lastBody(t)["output_config"])
}

// Sampling parameters never reach the API, whatever the caller passes: current
// models, claude-opus-5-5 among them, reject them, and from API version
// 2026-10-21 every model does.
func TestGenerateContent_NeverSendsSamplingParameters(t *testing.T) {
	for _, model := range []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-4-5", "claude-fable-5-2"} {
		t.Run(model, func(t *testing.T) {
			api := &fakeAPI{response: messageStream("end_turn", 5, 5, [2]string{"text", "ok"})}
			provider := newTestProvider(t, api, model)

			_, err := provider.GenerateContent(context.Background(), humanText("Hello"),
				llms.WithTemperature(0.2), llms.WithTopP(0.9), llms.WithTopK(5), llms.WithStopWords([]string{"END"}))
			require.NoError(t, err)

			body := api.lastBody(t)
			keys := make([]string, 0, len(body))
			for key := range body {
				keys = append(keys, key)
			}
			assert.ElementsMatch(t, []string{"model", "max_tokens", "messages", "stream"}, keys)
		})
	}
}

func TestRetryAfterHeaderParsing(t *testing.T) {
	withHeader := func(name, value string) *anthropic.Error {
		header := http.Header{}
		header.Set(name, value)
		return &anthropic.Error{Response: &http.Response{Header: header}}
	}
	assert.Equal(t, 30*time.Second, retryAfter(withHeader("Retry-After", "30")))
	assert.Equal(t, 250*time.Millisecond, retryAfter(withHeader("Retry-After-Ms", "250")))
	assert.Zero(t, retryAfter(withHeader("Retry-After", "soon")))
	assert.Zero(t, retryAfter(withHeader("Retry-After", "-5")))
	assert.Zero(t, retryAfter(&anthropic.Error{}))
	assert.Zero(t, retryAfter(nil))

	date := time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat)
	got := retryAfter(withHeader("Retry-After", date))
	assert.InDelta(t, 90, got.Seconds(), 5)

	assert.True(t, errors.Is(classifyAPIError(&anthropic.Error{StatusCode: 529}), llmerrors.ErrTransient))
}

// Every call that got a response reports its token usage once, whatever the
// stop reason; a call that failed without a response reports nothing.
func TestGenerateContent_ReportsUsage(t *testing.T) {
	var records []llmusage.Record
	collect := func(record llmusage.Record) { records = append(records, record) }

	stream := sseEvent("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":4800,"cache_creation_input_tokens":120,"cache_read_input_tokens":900,"output_tokens":1}}}`) +
		sseEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
		sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"SECRET PAGE TEXT"}}`) +
		sseEvent("content_block_stop", `{"type":"content_block_stop","index":0}`) +
		sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":350}}`) +
		sseEvent("message_stop", `{"type":"message_stop"}`)
	provider := newTestProvider(t, &fakeAPI{response: stream}, "claude-opus-5-5", WithUsage("ocr", collect))
	_, err := provider.GenerateContent(context.Background(), humanText("SECRET PROMPT"))
	require.NoError(t, err)

	require.Len(t, records, 1)
	got := records[0]
	assert.Positive(t, got.Duration)
	got.Duration = 0
	assert.Equal(t, llmusage.Record{
		Provider: "anthropic", Model: "claude-opus-5-5", Purpose: "ocr",
		InputTokens: 4800, OutputTokens: 350,
		CacheCreationInputTokens: 120, CacheReadInputTokens: 900,
		StopReason: "end_turn",
	}, got)

	// A truncated response is billed too.
	records = nil
	provider = newTestProvider(t, &fakeAPI{response: messageStream("max_tokens", 100, 64000, [2]string{"text", "cut"})},
		"claude-opus-5-5", WithUsage("classification", collect))
	_, err = provider.GenerateContent(context.Background(), humanText("Hello"))
	require.ErrorIs(t, err, llmerrors.ErrTruncated)
	require.Len(t, records, 1)
	assert.Equal(t, "max_tokens", records[0].StopReason)
	assert.Equal(t, 64000, records[0].OutputTokens)
	assert.Equal(t, "classification", records[0].Purpose)

	// No response, no usage.
	records = nil
	provider = newTestProvider(t, &fakeAPI{status: 529, response: errorBody("overloaded_error", "Overloaded")},
		"claude-opus-5-5", WithUsage("ocr", collect))
	_, err = provider.GenerateContent(context.Background(), humanText("Hello"))
	require.ErrorIs(t, err, llmerrors.ErrTransient)
	assert.Empty(t, records)
}
