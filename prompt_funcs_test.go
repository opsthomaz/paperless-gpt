package main

import (
	"bytes"
	"testing"
	"text/template"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A prompt template must not be able to read the process environment, which
// holds the paperless-ngx token and the provider keys.
func TestPromptFuncMap_CannotReadEnvironment(t *testing.T) {
	t.Setenv("PAPERLESS_GPT_TEST_SECRET", "s3cret")

	for _, source := range []string{
		`{{ env "PAPERLESS_GPT_TEST_SECRET" }}`,
		`{{ expandenv "$PAPERLESS_GPT_TEST_SECRET" }}`,
		`{{ getHostByName "localhost" }}`,
	} {
		_, err := template.New("prompt").Funcs(promptFuncMap()).Parse(source)
		assert.Error(t, err, "%s must not parse", source)
	}
}

// What the default prompts rely on stays available.
func TestPromptFuncMap_KeepsTextHelpers(t *testing.T) {
	tmpl, err := template.New("prompt").Funcs(promptFuncMap()).Parse(
		`{{.Tags | join ", "}} / {{ "Rechnung" | upper }} / {{ .Missing | default "none" }}`)
	require.NoError(t, err)

	var out bytes.Buffer
	require.NoError(t, tmpl.Execute(&out, map[string]interface{}{"Tags": []string{"a", "b"}}))
	assert.Equal(t, "a, b / RECHNUNG / none", out.String())
}

// The OCR prompt override of a run goes through the same restricted set.
func TestRenderOCRPromptOverride_CannotReadEnvironment(t *testing.T) {
	t.Setenv("PAPERLESS_GPT_TEST_SECRET", "s3cret")

	_, err := renderOCRPromptOverride(`Transcribe. {{ env "PAPERLESS_GPT_TEST_SECRET" }}`, "")
	require.Error(t, err)

	rendered, err := renderOCRPromptOverride(`Transcribe in {{.Language}}.`, "")
	require.NoError(t, err)
	assert.Contains(t, rendered, "Transcribe in ")
}
