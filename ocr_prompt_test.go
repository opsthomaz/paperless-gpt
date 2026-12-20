package main

import (
	"os"
	"testing"
	"text/template"

	"github.com/Masterminds/sprig/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRenderOCRPrompt_WithContent(t *testing.T) {
	tmpl, err := template.New("test").Funcs(sprig.FuncMap()).Parse(
		`OCR this.{{- if .Content}} Existing text: {{.Content}}{{- end}}`)
	require.NoError(t, err)

	templateMutex.Lock()
	origTemplate := ocrTemplate
	ocrTemplate = tmpl
	templateMutex.Unlock()
	defer func() {
		templateMutex.Lock()
		ocrTemplate = origTemplate
		templateMutex.Unlock()
	}()

	result, err := renderOCRPrompt("existing tesseract text")
	require.NoError(t, err)
	assert.Contains(t, result, "existing tesseract text")
	assert.Contains(t, result, "OCR this.")
}

func TestRenderOCRPrompt_WithoutContent(t *testing.T) {
	tmpl, err := template.New("test").Funcs(sprig.FuncMap()).Parse(
		`OCR this.{{- if .Content}} Existing text: {{.Content}}{{- end}}`)
	require.NoError(t, err)

	templateMutex.Lock()
	origTemplate := ocrTemplate
	ocrTemplate = tmpl
	templateMutex.Unlock()
	defer func() {
		templateMutex.Lock()
		ocrTemplate = origTemplate
		templateMutex.Unlock()
	}()

	result, err := renderOCRPrompt("")
	require.NoError(t, err)
	assert.Equal(t, "OCR this.", result)
	assert.NotContains(t, result, "Existing text")
}

func TestRenderOCRPrompt_LanguageIncluded(t *testing.T) {
	t.Setenv("LLM_LANGUAGE", "German")

	tmpl, err := template.New("test").Funcs(sprig.FuncMap()).Parse(
		`Language: {{.Language}}`)
	require.NoError(t, err)

	templateMutex.Lock()
	origTemplate := ocrTemplate
	ocrTemplate = tmpl
	templateMutex.Unlock()
	defer func() {
		templateMutex.Lock()
		ocrTemplate = origTemplate
		templateMutex.Unlock()
	}()

	result, err := renderOCRPrompt("")
	require.NoError(t, err)
	assert.Equal(t, "Language: German", result)
}

// The shipped default must say plainly what the task is, and must keep
// working with the data the code passes to it.
func TestDefaultOCRPrompt(t *testing.T) {
	raw, err := os.ReadFile("default_prompts/ocr_prompt.tmpl")
	require.NoError(t, err)
	tmpl, err := template.New("ocr_prompt.tmpl").Funcs(promptFuncMap()).Parse(string(raw))
	require.NoError(t, err)

	templateMutex.Lock()
	origTemplate := ocrTemplate
	ocrTemplate = tmpl
	templateMutex.Unlock()
	defer func() {
		templateMutex.Lock()
		ocrTemplate = origTemplate
		templateMutex.Unlock()
	}()

	plain, err := renderOCRPrompt("")
	require.NoError(t, err)
	for _, want := range []string{
		"Transcribe this page image exactly",
		"everything that is visible",
		"reading order",
		"Do not summarise",
		"do not skip",
		"Do not correct",
		"Do not translate",
		"[ilegível]",
		"If the page has no content at all, answer with nothing",
	} {
		assert.Contains(t, plain, want)
	}
	assert.NotContains(t, plain, "For reference only", "without existing content there is no reference section")
	assert.NotContains(t, plain, "Correct any errors", "the model is not asked to correct anything")

	withContent, err := renderOCRPrompt("existing tesseract text")
	require.NoError(t, err)
	assert.Contains(t, withContent, "existing tesseract text")
	assert.Contains(t, withContent, "never copy from the reference what is not visible on this page")
}
