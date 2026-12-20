package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"paperless-gpt/ocr"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
)

// runtimeStubLLM is a sentinel llms.Model so tests can tell whether the running
// provider was swapped.
type runtimeStubLLM struct{ name string }

func (s *runtimeStubLLM) Call(context.Context, string, ...llms.CallOption) (string, error) {
	return s.name, nil
}
func (s *runtimeStubLLM) GenerateContent(context.Context, []llms.MessageContent, ...llms.CallOption) (*llms.ContentResponse, error) {
	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: s.name}}}, nil
}

// setLLMGlobals sets the env-derived provider globals for a test and restores
// them afterwards.
func setLLMGlobals(t *testing.T, provider, model, vProvider, vModel string) {
	t.Helper()
	oP, oM, oVP, oVM := llmProvider, llmModel, visionLlmProvider, visionLlmModel
	llmProvider, llmModel, visionLlmProvider, visionLlmModel = provider, model, vProvider, vModel
	t.Cleanup(func() { llmProvider, llmModel, visionLlmProvider, visionLlmModel = oP, oM, oVP, oVM })
}

// fakeClaudeOutput is what the stub CLI prints for a call: the session start
// message without tools, and a result that answers "OK".
const fakeClaudeOutput = `{"type":"system","subtype":"init","tools":[],"mcp_servers":[],"model":"claude-test"}
{"type":"result","subtype":"success","is_error":false,"num_turns":1,"stop_reason":"end_turn","result":"OK","usage":{"input_tokens":3,"output_tokens":1}}`

// fakeClaudeBinary installs a stub `claude` executable and points
// CLAUDE_CODE_BINARY at it. It answers every call with "OK" and reports a
// logged-in subscription to the status probes.
func fakeClaudeBinary(t *testing.T) string {
	t.Helper()
	return fakeClaudeScript(t, "cat > /dev/null\ncat <<'STUB_EOF'\n"+fakeClaudeOutput+"\nSTUB_EOF\n")
}

// fakeClaudeScript installs a stub `claude` whose calls run body (a shell
// snippet that must consume stdin). The status probes are answered first.
func fakeClaudeScript(t *testing.T, body string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "claude")
	script := `#!/bin/sh
case "$1" in
  --version) echo '9.9.9 (Claude Code)'; exit 0;;
  auth) echo '{"loggedIn":true,"authMethod":"claude.ai"}'; exit 0;;
esac
` + body
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o700))
	t.Setenv("CLAUDE_CODE_BINARY", bin)
	return bin
}

func newRuntimeTestApp(initial llms.Model) *App {
	return &App{
		LLM:            initial,
		ocrConfigBase:  ocr.Config{Provider: "llm", VisionLLMPrompt: "ocr prompt"},
		ocrProcessMode: "image",
	}
}

func TestDefaultLLMSettings_FromEnv(t *testing.T) {
	setLLMGlobals(t, "anthropic", "claude-opus-4-8", "anthropic", "claude-opus-4-8")
	s := defaultLLMSettings()
	assert.Equal(t, LLMModeAPI, s.Mode)
	assert.Equal(t, LLMModeConfig{TextModel: "claude-opus-4-8", VisionModel: "claude-opus-4-8"}, s.API)
	assert.Equal(t, LLMModeConfig{TextModel: personalDefaultModel, VisionModel: personalDefaultModel}, s.Personal)

	setLLMGlobals(t, "claudecode", "opus", "claudecode", "sonnet")
	s = defaultLLMSettings()
	assert.Equal(t, LLMModePersonal, s.Mode)
	assert.Equal(t, LLMModeConfig{TextModel: "opus", VisionModel: "sonnet"}, s.Personal)
	assert.Equal(t, LLMModeConfig{}, s.API)
}

func TestResolveLLMSettings(t *testing.T) {
	setLLMGlobals(t, "anthropic", "claude-opus-4-8", "anthropic", "claude-opus-4-8")
	api := LLMSettings{Mode: LLMModeAPI, API: LLMModeConfig{TextModel: "claude-sonnet-5", VisionModel: "claude-haiku-4-5"}}
	r, err := resolveLLMSettings(api)
	require.NoError(t, err)
	assert.Equal(t, resolvedLLM{Mode: LLMModeAPI, TextProvider: "anthropic", TextModel: "claude-sonnet-5",
		VisionProvider: "anthropic", VisionModel: "claude-haiku-4-5", OCREnabled: true}, r)

	personal := LLMSettings{Mode: LLMModePersonal, Personal: LLMModeConfig{TextModel: "sonnet", VisionModel: "opus"}}
	r, err = resolveLLMSettings(personal)
	require.NoError(t, err)
	assert.Equal(t, "claudecode", r.TextProvider)
	assert.Equal(t, "claudecode", r.VisionProvider)
	assert.Equal(t, "opus", r.VisionModel)
	assert.True(t, r.OCREnabled)

	// API mode never resolves to the personal provider, even if the env says claudecode.
	setLLMGlobals(t, "claudecode", "sonnet", "", "")
	r, err = resolveLLMSettings(LLMSettings{Mode: LLMModeAPI, API: LLMModeConfig{TextModel: "claude-opus-5"}})
	require.NoError(t, err)
	assert.Equal(t, "anthropic", r.TextProvider)
	assert.Equal(t, "", r.VisionProvider, "no vision provider in env → OCR disabled in API mode")
	assert.False(t, r.OCREnabled)

	_, err = resolveLLMSettings(LLMSettings{Mode: "banana"})
	assert.Error(t, err)
	_, err = resolveLLMSettings(LLMSettings{Mode: LLMModePersonal, Personal: LLMModeConfig{VisionModel: "sonnet"}})
	assert.ErrorContains(t, err, "classification model")
	_, err = resolveLLMSettings(LLMSettings{Mode: LLMModePersonal, Personal: LLMModeConfig{TextModel: "sonnet"}})
	assert.ErrorContains(t, err, "vision model")
}

func TestLLMSettingsRoundTrip(t *testing.T) {
	setLLMGlobals(t, "anthropic", "claude-opus-4-8", "anthropic", "claude-opus-4-8")
	t.Chdir(t.TempDir())

	_, found, err := loadLLMSettings()
	require.NoError(t, err)
	assert.False(t, found, "no file yet")

	want := LLMSettings{Mode: LLMModePersonal,
		API:      LLMModeConfig{TextModel: "claude-opus-4-8", VisionModel: "claude-opus-4-8"},
		Personal: LLMModeConfig{TextModel: "sonnet", VisionModel: "haiku"}}
	require.NoError(t, saveLLMSettings(want))
	got, found, err := loadLLMSettings()
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, want, got)

	// A damaged or invalid file is reported, not taken for "no selection".
	require.NoError(t, os.WriteFile(filepath.Join(configDir, llmSettingsFile), []byte("{not json"), 0o644))
	_, found, err = loadLLMSettings()
	assert.True(t, found)
	require.ErrorContains(t, err, "parsing")

	require.NoError(t, saveLLMSettings(LLMSettings{Mode: "nope"}))
	_, found, err = loadLLMSettings()
	assert.True(t, found)
	require.ErrorContains(t, err, "invalid selection")

	// What could be read of an unusable selection is returned with the error.
	require.NoError(t, saveLLMSettings(LLMSettings{Mode: LLMModePersonal}))
	got, _, err = loadLLMSettings()
	require.Error(t, err)
	assert.Equal(t, LLMModePersonal, got.Mode)
}

func TestApplyLLMSettings_FailureKeepsRunningProviders(t *testing.T) {
	setLLMGlobals(t, "anthropic", "claude-opus-4-8", "anthropic", "claude-opus-4-8")
	t.Setenv("ANTHROPIC_API_KEY", "")
	initial := &runtimeStubLLM{name: "initial"}
	app := newRuntimeTestApp(initial)

	_, err := app.applyLLMSettings(LLMSettings{Mode: LLMModeAPI, API: LLMModeConfig{TextModel: "claude-opus-4-8", VisionModel: "claude-opus-4-8"}}, false)
	require.ErrorContains(t, err, "ANTHROPIC_API_KEY")
	assert.Same(t, initial, app.getLLM(), "failed apply must not swap the LLM")
	assert.Nil(t, app.getOCRProvider())

	t.Setenv("CLAUDE_CODE_BINARY", filepath.Join(t.TempDir(), "missing-claude"))
	_, err = app.applyLLMSettings(LLMSettings{Mode: LLMModePersonal, Personal: LLMModeConfig{TextModel: "sonnet", VisionModel: "sonnet"}}, false)
	require.ErrorContains(t, err, "Claude Code CLI")
	assert.Same(t, initial, app.getLLM())
}

func TestApplyLLMSettings_SwitchesBothWays(t *testing.T) {
	setLLMGlobals(t, "anthropic", "claude-opus-4-8", "anthropic", "claude-opus-4-8")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	fakeClaudeBinary(t)
	t.Chdir(t.TempDir())
	initial := &runtimeStubLLM{name: "initial"}
	app := newRuntimeTestApp(initial)

	// → personal
	personal := LLMSettings{Mode: LLMModePersonal,
		API:      LLMModeConfig{TextModel: "claude-opus-4-8", VisionModel: "claude-opus-4-8"},
		Personal: LLMModeConfig{TextModel: "sonnet", VisionModel: "haiku"}}
	r, err := app.applyLLMSettings(personal, true)
	require.NoError(t, err)
	assert.Equal(t, LLMModePersonal, r.Mode)
	assert.True(t, r.OCREnabled)
	assert.NotSame(t, initial, app.getLLM())
	require.NotNil(t, app.getOCRProvider())
	_, isLLMOCR := app.getOCRProvider().(*ocr.LLMProvider)
	assert.True(t, isLLMOCR)
	assert.True(t, app.isOcrEnabled())
	gotSettings, gotActive := app.currentLLMState()
	assert.Equal(t, personal, gotSettings)
	assert.Equal(t, "claudecode", gotActive.VisionProvider)
	assert.Equal(t, "haiku", gotActive.VisionModel)
	assert.FileExists(t, filepath.Join(configDir, llmSettingsFile), "persist=true writes the file")

	// The personal-mode LLM really drives the (stub) CLI.
	out, err := app.getLLM().Call(context.Background(), "ping") //nolint:staticcheck
	require.NoError(t, err)
	assert.Equal(t, "OK", out)

	// → back to API
	api := personal
	api.Mode = LLMModeAPI
	r, err = app.applyLLMSettings(api, false)
	require.NoError(t, err)
	assert.Equal(t, "anthropic", r.TextProvider)
	assert.Equal(t, "claude-opus-4-8", r.VisionModel)
	assert.True(t, app.isOcrEnabled())

	// initLLMRuntime prefers the persisted (personal) selection.
	fresh := newRuntimeTestApp(nil)
	fresh.initLLMRuntime()
	_, active := fresh.currentLLMState()
	assert.Equal(t, LLMModePersonal, active.Mode)
}

func TestApplyLLMSettings_NonLLMOCRProviderIsUntouched(t *testing.T) {
	setLLMGlobals(t, "anthropic", "claude-opus-4-8", "anthropic", "claude-opus-4-8")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	fakeClaudeBinary(t)
	fixed := &fixedOCRProvider{}
	app := &App{LLM: &runtimeStubLLM{}, ocrProvider: fixed, ocrConfigBase: ocr.Config{Provider: "azure"}, ocrProcessMode: "image"}

	_, err := app.applyLLMSettings(LLMSettings{Mode: LLMModePersonal, Personal: LLMModeConfig{TextModel: "sonnet", VisionModel: "sonnet"}}, false)
	require.NoError(t, err)
	assert.Same(t, fixed, app.getOCRProvider(), "Azure/Google OCR providers do not follow the mode switch")
}

type fixedOCRProvider struct{}

func (f *fixedOCRProvider) ProcessImage(context.Context, []byte, int) (*ocr.OCRResult, error) {
	return &ocr.OCRResult{Text: "fixed"}, nil
}

func TestAPILLMStatus(t *testing.T) {
	setLLMGlobals(t, "anthropic", "claude-opus-4-8", "", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	st := apiLLMStatus()
	assert.Equal(t, "anthropic", st.Provider)
	assert.False(t, st.Configured)
	assert.Contains(t, st.Detail, "OCR disabled")

	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	assert.True(t, apiLLMStatus().Configured)
}

func TestPersonalLLMStatus(t *testing.T) {
	t.Setenv("CLAUDE_CODE_BINARY", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	st := personalLLMStatus(context.Background(), true)
	assert.False(t, st.CLIFound)
	assert.Contains(t, st.Detail, "not found")

	bin := filepath.Join(t.TempDir(), "claude")
	require.NoError(t, os.WriteFile(bin, []byte(`#!/bin/sh
case "$1" in
  --version) echo '9.9.9 (Claude Code)';;
  auth) echo '{"loggedIn":false}'; exit 1;;
esac
`), 0o755))
	t.Setenv("CLAUDE_CODE_BINARY", bin)
	st = personalLLMStatus(context.Background(), true)
	assert.True(t, st.CLIFound)
	assert.Equal(t, "9.9.9 (Claude Code)", st.CLIVersion)
	assert.False(t, st.LoggedIn)
	assert.Contains(t, st.Detail, "setup-token")

	// Cached: a changed binary is not re-probed until the TTL expires or refresh=true.
	t.Setenv("CLAUDE_CODE_BINARY", filepath.Join(t.TempDir(), "missing-again"))
	assert.True(t, personalLLMStatus(context.Background(), false).CLIFound)
	assert.False(t, personalLLMStatus(context.Background(), true).CLIFound)
}
