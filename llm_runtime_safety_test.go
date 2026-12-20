package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"paperless-gpt/internal/llmerrors"
	"paperless-gpt/ocr"

	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
)

// anthropicEndpoint is a stand-in for the Messages API that counts requests,
// keeps their bodies and answers each with a short complete message.
type anthropicEndpoint struct {
	requests atomic.Int32
	mu       sync.Mutex
	bodies   []map[string]any
	times    []time.Time
}

func (e *anthropicEndpoint) lastBody(t *testing.T) map[string]any {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	require.NotEmpty(t, e.bodies)
	return e.bodies[len(e.bodies)-1]
}

// newAnthropicEndpoint starts the stand-in and points the SDK at it.
func newAnthropicEndpoint(t *testing.T) *anthropicEndpoint {
	t.Helper()
	endpoint := &anthropicEndpoint{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		endpoint.mu.Lock()
		endpoint.bodies = append(endpoint.bodies, body)
		endpoint.times = append(endpoint.times, time.Now())
		endpoint.mu.Unlock()
		endpoint.requests.Add(1)

		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{
			`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":4800,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"TRANSCRIBED-PAGE-TEXT"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":350}}`,
			`{"type":"message_stop"}`,
		} {
			var decoded struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal([]byte(event), &decoded)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", decoded.Type, event)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
	return endpoint
}

func humanMessage(text string) []llms.MessageContent {
	return []llms.MessageContent{{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: text}}}}
}

// testPageImage returns a small valid JPEG.
func testPageImage(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 32, 32)), nil))
	return buf.Bytes()
}

var (
	apiSelection = LLMSettings{Mode: LLMModeAPI,
		API:      LLMModeConfig{TextModel: "claude-opus-5-5", VisionModel: "claude-opus-5-5"},
		Personal: LLMModeConfig{TextModel: "sonnet", VisionModel: "sonnet"}}
	personalSelection = LLMSettings{Mode: LLMModePersonal,
		API:      LLMModeConfig{TextModel: "claude-opus-5-5", VisionModel: "claude-opus-5-5"},
		Personal: LLMModeConfig{TextModel: "sonnet", VisionModel: "haiku"}}
)

// runtimeEnv prepares an environment in which both modes could work: an
// Anthropic key with a counting endpoint, and a stub CLI.
func runtimeEnv(t *testing.T) *anthropicEndpoint {
	t.Helper()
	setLLMGlobals(t, "anthropic", "claude-opus-5-5", "anthropic", "claude-opus-5-5")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	t.Setenv("OCR_PROVIDER", "llm")
	t.Setenv("LLM_REQUESTS_PER_MINUTE", "")
	t.Setenv("VISION_LLM_REQUESTS_PER_MINUTE", "")
	fakeClaudeBinary(t)
	t.Chdir(t.TempDir())
	invalidatePersonalStatus()
	return newAnthropicEndpoint(t)
}

func writeSavedSelection(t *testing.T, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(configDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, llmSettingsFile), []byte(content), 0o600))
}

func selectionJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return string(data)
}

// A saved selection that cannot be started is held: the service stays in that
// mode, makes no LLM call of any kind, says why, and above all sends nothing
// to the metered API although a key for it is configured.
func TestInitLLMRuntime_NeverFallsBackToAnotherMode(t *testing.T) {
	tests := []struct {
		name       string
		saved      func(t *testing.T) // writes the settings file
		breakCLI   bool
		wantMode   LLMMode
		wantReason string
	}{
		{name: "personal selected, CLI missing", breakCLI: true, wantMode: LLMModePersonal, wantReason: "Claude Code CLI",
			saved: func(t *testing.T) { writeSavedSelection(t, selectionJSON(t, personalSelection)) }},
		{name: "settings file torn by a crash", wantMode: LLMModeAPI, wantReason: "which mode had been selected is unknown",
			saved: func(t *testing.T) { writeSavedSelection(t, `{"mode": "personal", "perso`) }},
		{name: "settings file empty", wantMode: LLMModeAPI, wantReason: "which mode had been selected is unknown",
			saved: func(t *testing.T) { writeSavedSelection(t, "") }},
		{name: "personal selected without models", wantMode: LLMModePersonal, wantReason: "classification model is required",
			saved: func(t *testing.T) { writeSavedSelection(t, `{"mode":"personal"}`) }},
		{name: "settings file unreadable", wantMode: LLMModeAPI, wantReason: "reading",
			saved: func(t *testing.T) {
				// A directory in place of the file cannot be read as one.
				require.NoError(t, os.MkdirAll(filepath.Join(configDir, llmSettingsFile), 0o750))
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint := runtimeEnv(t)
			tt.saved(t)
			if tt.breakCLI {
				t.Setenv("CLAUDE_CODE_BINARY", filepath.Join(t.TempDir(), "missing-claude"))
			}
			hook := logtest.NewLocal(log)
			defer hook.Reset()

			app := newRuntimeTestApp(nil)
			app.initLLMRuntime()

			settings, active := app.currentLLMState()
			assert.Equal(t, tt.wantMode, settings.Mode)
			assert.Equal(t, tt.wantMode, active.Mode)
			assert.Contains(t, active.Error, tt.wantReason)
			assert.False(t, active.OCREnabled)

			// Classification and OCR both fail with the reason, as an
			// account/configuration error that is not retried.
			_, err := app.getLLM().GenerateContent(context.Background(), humanMessage("classify"))
			require.ErrorIs(t, err, llmerrors.ErrAccount)
			assert.Contains(t, err.Error(), tt.wantReason)
			assert.False(t, (&RateLimitedLLM{classified: true}).shouldRetry(err))

			require.NotNil(t, app.getOCRProvider(), "OCR must fail with the reason, not report itself disabled")
			_, err = app.getOCRProvider().ProcessImage(context.Background(), testPageImage(t), 1)
			require.ErrorIs(t, err, llmerrors.ErrAccount)

			assert.Zero(t, endpoint.requests.Load(), "nothing may be sent to the metered API")

			var logged bool
			for _, entry := range hook.AllEntries() {
				if entry.Level == logrus.ErrorLevel && strings.Contains(entry.Message, "does not switch to another mode") {
					logged = true
				}
			}
			assert.True(t, logged, "the problem must be logged as an error")
		})
	}
}

// The normal starts: a usable saved selection is applied as saved, and
// without a saved selection the environment decides.
func TestInitLLMRuntime_AppliesWhatWasSelected(t *testing.T) {
	t.Run("saved personal selection", func(t *testing.T) {
		endpoint := runtimeEnv(t)
		writeSavedSelection(t, selectionJSON(t, personalSelection))
		app := newRuntimeTestApp(nil)
		app.initLLMRuntime()

		_, active := app.currentLLMState()
		assert.Equal(t, LLMModePersonal, active.Mode)
		assert.Empty(t, active.Error)
		resp, err := app.getLLM().GenerateContent(context.Background(), humanMessage("classify"))
		require.NoError(t, err)
		assert.Equal(t, "OK", resp.Choices[0].Content)
		assert.Zero(t, endpoint.requests.Load(), "personal mode never calls the metered API")
	})

	t.Run("saved API selection", func(t *testing.T) {
		endpoint := runtimeEnv(t)
		writeSavedSelection(t, selectionJSON(t, apiSelection))
		app := newRuntimeTestApp(nil)
		app.initLLMRuntime()

		_, active := app.currentLLMState()
		assert.Equal(t, LLMModeAPI, active.Mode)
		assert.Empty(t, active.Error)
		_, err := app.getLLM().GenerateContent(context.Background(), humanMessage("classify"))
		require.NoError(t, err)
		assert.Equal(t, int32(1), endpoint.requests.Load())
	})

	t.Run("nothing saved: environment defaults", func(t *testing.T) {
		runtimeEnv(t)
		app := newRuntimeTestApp(nil)
		app.initLLMRuntime()
		settings, active := app.currentLLMState()
		assert.Equal(t, LLMModeAPI, settings.Mode)
		assert.Empty(t, active.Error)
		assert.NoFileExists(t, filepath.Join(configDir, llmSettingsFile), "starting up writes no selection")
	})

	t.Run("nothing saved, environment selects the personal account, CLI missing", func(t *testing.T) {
		endpoint := runtimeEnv(t)
		setLLMGlobals(t, "claudecode", "sonnet", "claudecode", "sonnet")
		t.Setenv("CLAUDE_CODE_BINARY", filepath.Join(t.TempDir(), "missing-claude"))
		app := newRuntimeTestApp(nil)
		app.initLLMRuntime()

		_, active := app.currentLLMState()
		assert.Equal(t, LLMModePersonal, active.Mode)
		assert.Contains(t, active.Error, "Claude Code CLI")
		_, err := app.getLLM().GenerateContent(context.Background(), humanMessage("classify"))
		require.ErrorIs(t, err, llmerrors.ErrAccount)
		assert.Zero(t, endpoint.requests.Load())
	})
}

// A personal selection whose CLI is not logged in stays selected; the startup
// log says so once.
func TestInitLLMRuntime_PersonalNotLoggedInIsReported(t *testing.T) {
	endpoint := runtimeEnv(t)
	bin := filepath.Join(t.TempDir(), "claude")
	require.NoError(t, os.WriteFile(bin, []byte(`#!/bin/sh
case "$1" in
  --version) echo '9.9.9 (Claude Code)'; exit 0;;
  auth) echo '{"loggedIn":false}'; exit 1;;
esac
cat > /dev/null
cat <<'STUB_EOF'
{"type":"system","subtype":"init","tools":[],"mcp_servers":[]}
{"type":"result","subtype":"success","is_error":true,"api_error":"no_credential","result":"Not logged in · Please run /login"}
STUB_EOF
exit 1
`), 0o700))
	t.Setenv("CLAUDE_CODE_BINARY", bin)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	writeSavedSelection(t, selectionJSON(t, personalSelection))
	hook := logtest.NewLocal(log)
	defer hook.Reset()

	app := newRuntimeTestApp(nil)
	app.initLLMRuntime()

	_, active := app.currentLLMState()
	assert.Equal(t, LLMModePersonal, active.Mode, "the mode stays selected")
	var logged bool
	for _, entry := range hook.AllEntries() {
		if entry.Level == logrus.ErrorLevel && strings.Contains(entry.Message, "not logged in") {
			logged = true
		}
	}
	assert.True(t, logged, "a missing login must be logged at startup")

	_, err := app.getLLM().GenerateContent(context.Background(), humanMessage("classify"))
	require.ErrorIs(t, err, llmerrors.ErrAccount)
	assert.Zero(t, endpoint.requests.Load(), "a missing login must not move calls to the metered API")
}

// The settings API shows a held selection with its reason, and saving a
// selection that works leaves the held state.
func TestLLMSettingsHandlers_HeldSelection(t *testing.T) {
	endpoint := runtimeEnv(t)
	gin.SetMode(gin.TestMode)
	writeSavedSelection(t, selectionJSON(t, personalSelection))
	missing := filepath.Join(t.TempDir(), "missing-claude")
	working := os.Getenv("CLAUDE_CODE_BINARY")
	t.Setenv("CLAUDE_CODE_BINARY", missing)

	app := newRuntimeTestApp(nil)
	app.initLLMRuntime()
	router := gin.New()
	router.GET("/api/llm-settings", app.getLLMSettingsHandler)
	router.PUT("/api/llm-settings", app.updateLLMSettingsHandler)

	rec, body := doJSON(t, router, http.MethodGet, "/api/llm-settings", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	active := body["active"].(map[string]any)
	assert.Equal(t, "personal", active["mode"])
	assert.Contains(t, active["error"], "Claude Code CLI")
	assert.Equal(t, "personal", body["settings"].(map[string]any)["mode"])
	assert.Equal(t, false, body["status"].(map[string]any)["personal"].(map[string]any)["cli_found"])

	// Saving the same selection while the CLI is still missing changes nothing.
	rec, body = doJSON(t, router, http.MethodPut, "/api/llm-settings", personalSelection)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, body["error"], "Claude Code CLI")
	_, stillHeld := app.currentLLMState()
	assert.NotEmpty(t, stillHeld.Error)

	// With the CLI back, saving the selection starts it.
	t.Setenv("CLAUDE_CODE_BINARY", working)
	rec, body = doJSON(t, router, http.MethodPut, "/api/llm-settings", personalSelection)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, body["active"].(map[string]any), "error")
	_, err := app.getLLM().GenerateContent(context.Background(), humanMessage("classify"))
	require.NoError(t, err)
	assert.Zero(t, endpoint.requests.Load())
}

// Saving replaces the file atomically and leaves nothing else behind.
func TestSaveLLMSettings_Atomic(t *testing.T) {
	t.Chdir(t.TempDir())
	setLLMGlobals(t, "anthropic", "claude-opus-5-5", "anthropic", "claude-opus-5-5")

	require.NoError(t, saveLLMSettings(apiSelection))
	require.NoError(t, saveLLMSettings(personalSelection))

	entries, err := os.ReadDir(configDir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "no temporary file may stay behind")
	assert.Equal(t, llmSettingsFile, entries[0].Name())
	info, err := entries[0].Info()
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	saved, found, err := loadLLMSettings()
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, personalSelection, saved)
}

// When the selection cannot be written, nothing changes: the old file stays
// complete and no temporary file is left.
func TestSaveLLMSettings_FailureKeepsTheOldFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions do not stop root")
	}
	t.Chdir(t.TempDir())
	setLLMGlobals(t, "anthropic", "claude-opus-5-5", "anthropic", "claude-opus-5-5")
	require.NoError(t, saveLLMSettings(apiSelection))

	require.NoError(t, os.Chmod(configDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(configDir, 0o700) })
	require.Error(t, saveLLMSettings(personalSelection))
	require.NoError(t, os.Chmod(configDir, 0o700))

	saved, found, err := loadLLMSettings()
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, apiSelection, saved, "the old selection must still be there, whole")
	entries, err := os.ReadDir(configDir)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

// A switch whose selection cannot be saved is not made at all: the running
// providers, the selection in memory and the file stay as they were, and the
// API says so.
func TestUpdateLLMSettingsHandler_SaveFailureChangesNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions do not stop root")
	}
	app, router := newLLMSettingsTestRouter(t)
	require.NoError(t, saveLLMSettings(apiSelection))
	llmBefore, ocrBefore, labelBefore := app.getLLM(), app.getOCRProvider(), app.getOCRProviderLabel()
	settingsBefore, activeBefore := app.currentLLMState()

	require.NoError(t, os.Chmod(configDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(configDir, 0o700) })

	rec, body := doJSON(t, router, http.MethodPut, "/api/llm-settings", personalSelection)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	assert.Contains(t, body["error"], "nothing was changed")

	assert.Same(t, llmBefore, app.getLLM())
	assert.Same(t, ocrBefore, app.getOCRProvider())
	assert.Equal(t, labelBefore, app.getOCRProviderLabel())
	settingsAfter, activeAfter := app.currentLLMState()
	assert.Equal(t, settingsBefore, settingsAfter)
	assert.Equal(t, activeBefore, activeAfter)

	require.NoError(t, os.Chmod(configDir, 0o700))
	saved, _, err := loadLLMSettings()
	require.NoError(t, err)
	assert.Equal(t, apiSelection, saved)
}

// Switches that overlap end with the file and the running selection in
// agreement, whichever came last.
func TestApplyLLMSettings_ConcurrentSwitchesStayConsistent(t *testing.T) {
	app, _ := newLLMSettingsTestRouter(t)

	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			selection := apiSelection
			if i%2 == 1 {
				selection = personalSelection
			}
			_, err := app.applyLLMSettings(selection, true)
			assert.NoError(t, err)
		}()
	}
	wg.Wait()

	saved, found, err := loadLLMSettings()
	require.NoError(t, err)
	require.True(t, found)
	inMemory, active := app.currentLLMState()
	assert.Equal(t, saved, inMemory, "the file and the running selection must agree")
	assert.Equal(t, saved.Mode, active.Mode)
}

// A connection test that hangs holds no lock of the pipeline: documents keep
// being processed, the selection can still be read and switched, and a second
// test is refused instead of queueing up behind the first.
func TestTestLLMSettingsHandler_StuckTestBlocksNothing(t *testing.T) {
	app, router := newLLMSettingsTestRouter(t)
	// A CLI that hangs on the connection test prompt and answers all else.
	dir := t.TempDir()
	fakeClaudeScript(t, `input=$(cat)
case "$input" in
  *"Connection test"*) touch "`+dir+`/test-started"; sleep 4;;
esac
cat <<'STUB_EOF'
`+fakeClaudeOutput+`
STUB_EOF
`)
	_, err := app.applyLLMSettings(personalSelection, false)
	require.NoError(t, err)

	stuck := make(chan int, 1)
	go func() {
		rec, _ := doJSON(t, router, http.MethodPost, "/api/llm-settings/test", map[string]any{"mode": "personal", "model": "sonnet"})
		stuck <- rec.Code
	}()
	require.Eventually(t, func() bool {
		_, statErr := os.Stat(filepath.Join(dir, "test-started"))
		return statErr == nil
	}, 5*time.Second, 10*time.Millisecond, "the connection test never reached the CLI")

	start := time.Now()
	// The pipeline: a classification call and an OCR call on the running providers.
	resp, err := app.getLLM().GenerateContent(context.Background(), humanMessage("classify this document"))
	require.NoError(t, err)
	assert.Equal(t, "OK", resp.Choices[0].Content)
	_, err = app.getOCRProvider().ProcessImage(context.Background(), testPageImage(t), 1)
	require.NoError(t, err)
	// Reading and switching the selection.
	_, active := app.currentLLMState()
	assert.Equal(t, LLMModePersonal, active.Mode)
	_, err = app.applyLLMSettings(personalSelection, true)
	require.NoError(t, err)
	// A second test does not wait for the first.
	rec, body := doJSON(t, router, http.MethodPost, "/api/llm-settings/test", map[string]any{"mode": "personal", "model": "sonnet"})
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Contains(t, body["error"], "already running")

	assert.Less(t, time.Since(start), 3*time.Second, "all of this must finish while the first test is still stuck")
	select {
	case code := <-stuck:
		t.Fatalf("the stuck test ended early with status %d", code)
	default:
	}
	assert.Equal(t, http.StatusOK, <-stuck)
}

// The login probe behind the settings page holds its cache lock only to read
// and write the cache: a slow CLI does not block saving a selection, which
// drops the cache. A probe cut short by its request is not cached.
func TestPersonalLLMStatus_SlowProbe(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "claude")
	require.NoError(t, os.WriteFile(bin, []byte(`#!/bin/sh
case "$1" in
  --version) echo '9.9.9 (Claude Code)'; exit 0;;
  auth) sleep 2; echo '{"loggedIn":true}'; exit 0;;
esac
`), 0o700))
	t.Setenv("CLAUDE_CODE_BINARY", bin)
	invalidatePersonalStatus()
	t.Cleanup(invalidatePersonalStatus)

	done := make(chan llmPersonalStatus, 1)
	go func() { done <- personalLLMStatus(context.Background(), true) }()
	time.Sleep(300 * time.Millisecond)

	start := time.Now()
	invalidatePersonalStatus()
	_, cached := cachedPersonalStatus()
	assert.False(t, cached)
	assert.Less(t, time.Since(start), 500*time.Millisecond, "the cache lock must not be held during the probe")
	assert.True(t, (<-done).LoggedIn)

	// A probe whose request went away is not remembered.
	invalidatePersonalStatus()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	interrupted := personalLLMStatus(ctx, true)
	assert.False(t, interrupted.LoggedIn)
	_, cached = cachedPersonalStatus()
	assert.False(t, cached, "an interrupted probe must not be cached as \"not logged in\"")
}

// The vision model of the OCR provider is rate limited by
// VISION_LLM_REQUESTS_PER_MINUTE and uses the OCR request settings; the
// classification model uses its own.
func TestOCRVisionLLM_RateLimitAndRequestSettings(t *testing.T) {
	endpoint := runtimeEnv(t)
	t.Setenv("VISION_LLM_REQUESTS_PER_MINUTE", "600") // one request per 100ms
	t.Setenv("VISION_LLM_EFFORT", "high")
	t.Setenv("LLM_EFFORT", "low")
	hook := logtest.NewLocal(log)
	defer hook.Reset()

	app := newRuntimeTestApp(nil)
	_, err := app.applyLLMSettings(apiSelection, false)
	require.NoError(t, err)

	page := testPageImage(t)
	for pageNumber := 1; pageNumber <= 3; pageNumber++ {
		result, err := app.getOCRProvider().ProcessImage(context.Background(), page, pageNumber)
		require.NoError(t, err)
		assert.Equal(t, "TRANSCRIBED-PAGE-TEXT", result.Text)
	}
	require.Equal(t, int32(3), endpoint.requests.Load())
	endpoint.mu.Lock()
	spread := endpoint.times[2].Sub(endpoint.times[0])
	endpoint.mu.Unlock()
	assert.GreaterOrEqual(t, spread, 180*time.Millisecond, "three pages at 600 requests per minute need about 200ms")
	assert.Equal(t, map[string]any{"effort": "high"}, endpoint.lastBody(t)["output_config"], "OCR requests carry VISION_LLM_EFFORT")

	_, err = app.getLLM().GenerateContent(context.Background(), humanMessage("SECRET-PROMPT-TEXT"))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"effort": "low"}, endpoint.lastBody(t)["output_config"], "classification requests carry LLM_EFFORT")

	// Every completed call left one usage line, without any text of the
	// prompt or the answer.
	var usage []*logrus.Entry
	for _, entry := range hook.AllEntries() {
		if entry.Message == "LLM call completed" {
			usage = append(usage, entry)
		}
		line, _ := entry.String()
		assert.NotContains(t, line, "SECRET-PROMPT-TEXT")
		assert.NotContains(t, line, "TRANSCRIBED-PAGE-TEXT")
	}
	require.Len(t, usage, 4)
	first := usage[0]
	assert.Equal(t, logrus.InfoLevel, first.Level)
	assert.Equal(t, "anthropic", first.Data["provider"])
	assert.Equal(t, "claude-opus-5-5", first.Data["model"])
	assert.Equal(t, "ocr", first.Data["purpose"])
	assert.Equal(t, 4800, first.Data["input_tokens"])
	assert.Equal(t, 350, first.Data["output_tokens"])
	assert.Equal(t, 0, first.Data["cache_read_input_tokens"])
	assert.Equal(t, 0, first.Data["cache_creation_input_tokens"])
	assert.Equal(t, "end_turn", first.Data["stop_reason"])
	assert.Contains(t, first.Data, "duration_ms")
	assert.Equal(t, "classification", usage[3].Data["purpose"])
}

// In personal mode the OCR path goes through the same limiter wrapper and the
// CLI provider reports its usage as OCR.
func TestOCRVisionLLM_PersonalMode(t *testing.T) {
	endpoint := runtimeEnv(t)
	hook := logtest.NewLocal(log)
	defer hook.Reset()
	app := newRuntimeTestApp(nil)
	_, err := app.applyLLMSettings(personalSelection, false)
	require.NoError(t, err)

	result, err := app.getOCRProvider().ProcessImage(context.Background(), testPageImage(t), 1)
	require.NoError(t, err)
	assert.Equal(t, "OK", result.Text)
	assert.Zero(t, endpoint.requests.Load())

	var purposes []any
	for _, entry := range hook.AllEntries() {
		if entry.Message == "LLM call completed" {
			purposes = append(purposes, entry.Data["purpose"])
			assert.Equal(t, "claudecode", entry.Data["provider"])
		}
	}
	assert.Equal(t, []any{"ocr"}, purposes)
}

func TestLoadLLMRequestSettings(t *testing.T) {
	clear := func() {
		for _, name := range []string{"LLM_REQUEST_TIMEOUT", "VISION_LLM_REQUEST_TIMEOUT", "LLM_EFFORT", "VISION_LLM_EFFORT", "CLAUDE_CLI_MAX_CONCURRENT"} {
			t.Setenv(name, "")
		}
	}

	clear()
	text, err := loadLLMRequestSettings(false)
	require.NoError(t, err)
	assert.Equal(t, llmRequestSettings{Timeout: 10 * time.Minute}, text)
	vision, err := loadLLMRequestSettings(true)
	require.NoError(t, err)
	assert.Equal(t, llmRequestSettings{Timeout: 20 * time.Minute}, vision)
	require.NoError(t, validateLLMEnvironment())

	t.Setenv("LLM_REQUEST_TIMEOUT", "90s")
	t.Setenv("VISION_LLM_REQUEST_TIMEOUT", "0")
	t.Setenv("LLM_EFFORT", "medium")
	t.Setenv("VISION_LLM_EFFORT", " xhigh ")
	text, err = loadLLMRequestSettings(false)
	require.NoError(t, err)
	assert.Equal(t, llmRequestSettings{Timeout: 90 * time.Second, Effort: "medium"}, text)
	vision, err = loadLLMRequestSettings(true)
	require.NoError(t, err)
	assert.Equal(t, llmRequestSettings{Timeout: 0, Effort: "xhigh"}, vision, "0 disables the timeout")

	// Each invalid value is named in the error that stops the startup.
	for name, value := range map[string]string{
		"LLM_REQUEST_TIMEOUT":        "ten minutes",
		"VISION_LLM_REQUEST_TIMEOUT": "-5m",
		"LLM_EFFORT":                 "extreme",
		"VISION_LLM_EFFORT":          "HIGH",
		"CLAUDE_CLI_MAX_CONCURRENT":  "0",
	} {
		clear()
		t.Setenv(name, value)
		err := validateLLMEnvironment()
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), name)
	}

	// A bare number is not a duration: 600 could mean seconds or minutes.
	clear()
	t.Setenv("LLM_REQUEST_TIMEOUT", "600")
	_, err = loadLLMRequestSettings(false)
	require.Error(t, err)
}

// An OCR provider other than the LLM one is not replaced by a held selection.
func TestHoldLLM_LeavesOtherOCRProvidersAlone(t *testing.T) {
	runtimeEnv(t)
	other := &unavailableOCRProvider{}
	app := &App{ocrProvider: other, ocrConfigBase: ocr.Config{Provider: "azure"}, ocrProcessMode: "image"}
	app.holdLLM(personalSelection, fmt.Errorf("the CLI is missing"))
	assert.Same(t, other, app.getOCRProvider())
	_, err := app.getLLM().GenerateContent(context.Background(), []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "hi")})
	require.ErrorIs(t, err, llmerrors.ErrAccount)
}
