package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newLLMSettingsTestRouter returns an app running in API mode with the
// Anthropic provider, a stub Claude Code CLI for personal mode, and a router
// with the /api/llm-settings routes. The working directory is empty.
func newLLMSettingsTestRouter(t *testing.T) (*App, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	setLLMGlobals(t, "anthropic", "claude-opus-5-5", "anthropic", "claude-opus-5-5")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	t.Setenv("OCR_PROVIDER", "llm")
	fakeClaudeBinary(t)
	t.Chdir(t.TempDir())

	app := newRuntimeTestApp(nil)
	_, err := app.applyLLMSettings(defaultLLMSettings(), false)
	require.NoError(t, err)

	router := gin.New()
	api := router.Group("/api")
	api.GET("/llm-settings", app.getLLMSettingsHandler)
	api.PUT("/llm-settings", app.updateLLMSettingsHandler)
	api.POST("/llm-settings/test", app.testLLMSettingsHandler)
	api.GET("/config", app.getConfigHandler)
	return app, router
}

func doJSON(t *testing.T, router *gin.Engine, method, path string, body any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var reader *bytes.Reader
	switch b := body.(type) {
	case nil:
		reader = bytes.NewReader(nil)
	case string:
		reader = bytes.NewReader([]byte(b))
	default:
		encoded, err := json.Marshal(b)
		require.NoError(t, err)
		reader = bytes.NewReader(encoded)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &decoded), rec.Body.String())
	return rec, decoded
}

func TestGetLLMSettingsHandler(t *testing.T) {
	_, router := newLLMSettingsTestRouter(t)

	rec, body := doJSON(t, router, http.MethodGet, "/api/llm-settings?refresh=true", nil)
	require.Equal(t, http.StatusOK, rec.Code)

	settings := body["settings"].(map[string]any)
	assert.Equal(t, "api", settings["mode"])
	assert.Equal(t, map[string]any{"text_model": "claude-opus-5-5", "vision_model": "claude-opus-5-5"}, settings["api"])
	assert.Equal(t, map[string]any{"text_model": personalDefaultModel, "vision_model": personalDefaultModel}, settings["personal"])

	active := body["active"].(map[string]any)
	assert.Equal(t, "api", active["mode"])
	assert.Equal(t, "anthropic", active["text_provider"])
	assert.Equal(t, "claude-opus-5-5", active["text_model"])
	assert.Equal(t, "anthropic", active["vision_provider"])
	assert.Equal(t, true, active["ocr_enabled"])

	catalog := body["catalog"].(map[string]any)
	for _, mode := range []string{"api", "personal"} {
		entries := catalog[mode].([]any)
		require.NotEmpty(t, entries, mode)
		first := entries[0].(map[string]any)
		assert.NotEmpty(t, first["id"])
		assert.NotEmpty(t, first["label"])
	}

	status := body["status"].(map[string]any)
	apiStatus := status["api"].(map[string]any)
	assert.Equal(t, "anthropic", apiStatus["provider"])
	assert.Equal(t, true, apiStatus["configured"])
	assert.NotContains(t, rec.Body.String(), "sk-ant-test", "the key itself is never sent")
	personal := status["personal"].(map[string]any)
	assert.Equal(t, true, personal["cli_found"])
	assert.Equal(t, true, personal["logged_in"], "the stub CLI reports a login")
}

func TestUpdateLLMSettingsHandler_SwitchesAndPersists(t *testing.T) {
	app, router := newLLMSettingsTestRouter(t)
	assert.Equal(t, "llm (anthropic/claude-opus-5-5)", app.getOCRProviderLabel())
	before := app.getLLM()

	requested := LLMSettings{
		Mode:     LLMModePersonal,
		API:      LLMModeConfig{TextModel: "claude-opus-5-5", VisionModel: "claude-opus-5-5"},
		Personal: LLMModeConfig{TextModel: "sonnet", VisionModel: "haiku"},
	}
	rec, body := doJSON(t, router, http.MethodPut, "/api/llm-settings", requested)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, body["message"], "personal account")
	assert.Equal(t, "claudecode", body["active"].(map[string]any)["text_provider"])

	assert.NotSame(t, before, app.getLLM(), "the running LLM was swapped")
	assert.Equal(t, "llm (claudecode/haiku)", app.getOCRProviderLabel(), "run records name the new OCR provider")

	saved, ok, err := loadLLMSettings()
	require.NoError(t, err)
	require.True(t, ok, "the selection is persisted")
	assert.Equal(t, requested, saved)
	assert.FileExists(t, filepath.Join(configDir, llmSettingsFile))

	// The configuration view shows that the saved selection shadows the environment.
	rec, config := doJSON(t, router, http.MethodGet, "/api/config", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	entries := map[string]map[string]any{}
	for _, raw := range config["entries"].([]any) {
		entry := raw.(map[string]any)
		entries[entry["name"].(string)] = entry
	}
	for name, want := range map[string]string{
		"LLM_PROVIDER":        "claudecode",
		"LLM_MODEL":           "sonnet",
		"VISION_LLM_PROVIDER": "claudecode",
		"VISION_LLM_MODEL":    "haiku",
	} {
		assert.Equal(t, "saved", entries[name]["source"], name)
		assert.Equal(t, want, entries[name]["value"], name)
		assert.Equal(t, "/settings", entries[name]["editable_at"], name)
	}
}

func TestUpdateLLMSettingsHandler_RejectsInvalidSelection(t *testing.T) {
	app, router := newLLMSettingsTestRouter(t)
	before := app.getLLM()

	for name, body := range map[string]any{
		"not json":      "{not json",
		"unknown mode":  map[string]any{"mode": "banana"},
		"missing model": map[string]any{"mode": "personal", "personal": map[string]any{"vision_model": "sonnet"}},
	} {
		rec, decoded := doJSON(t, router, http.MethodPut, "/api/llm-settings", body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, name)
		assert.NotEmpty(t, decoded["error"], name)
	}

	assert.Same(t, before, app.getLLM(), "a rejected selection leaves the running LLM in place")
	assert.NoFileExists(t, filepath.Join(configDir, llmSettingsFile))
	settings, _ := app.currentLLMState()
	assert.Equal(t, LLMModeAPI, settings.Mode)
}

// While the selection matches the environment, the configuration view reports
// the environment as the source.
func TestLLMConfigOverrides_EmptyWhenSelectionMatchesEnvironment(t *testing.T) {
	app, _ := newLLMSettingsTestRouter(t)
	assert.Empty(t, app.llmConfigOverrides())

	// An app that never applied a selection (as in most tests) reports none.
	assert.Empty(t, (&App{}).llmConfigOverrides())
}

func TestTestLLMSettingsHandler(t *testing.T) {
	app, router := newLLMSettingsTestRouter(t)
	before := app.getLLM()

	// Personal mode goes through the (stub) CLI and reports its reply.
	rec, body := doJSON(t, router, http.MethodPost, "/api/llm-settings/test", map[string]any{"mode": "personal", "model": "sonnet"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, true, body["ok"])
	assert.Equal(t, "OK", body["reply"])
	assert.Equal(t, "claudecode", body["provider"])
	assert.Equal(t, "sonnet", body["model"])

	// A test never changes the running configuration.
	assert.Same(t, before, app.getLLM())
	settings, _ := app.currentLLMState()
	assert.Equal(t, LLMModeAPI, settings.Mode)

	rec, body = doJSON(t, router, http.MethodPost, "/api/llm-settings/test", map[string]any{"mode": "personal", "model": ""})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, false, body["ok"])

	rec, body = doJSON(t, router, http.MethodPost, "/api/llm-settings/test", "{not json")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, false, body["ok"])

	// Without the CLI, personal mode cannot be tested.
	t.Setenv("CLAUDE_CODE_BINARY", filepath.Join(t.TempDir(), "missing-claude"))
	rec, body = doJSON(t, router, http.MethodPost, "/api/llm-settings/test", map[string]any{"mode": "personal", "model": "sonnet"})
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Equal(t, false, body["ok"])
	assert.Contains(t, body["error"], "CLI not found")

	// API mode without a key fails when the provider is built, before any request is sent.
	t.Setenv("ANTHROPIC_API_KEY", "")
	rec, body = doJSON(t, router, http.MethodPost, "/api/llm-settings/test", map[string]any{"mode": "api", "model": "claude-opus-5-5"})
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Equal(t, false, body["ok"])
	assert.Contains(t, body["error"], "ANTHROPIC_API_KEY")
}
