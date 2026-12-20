package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func postJSON(router *gin.Engine, path string, payload interface{}) *httptest.ResponseRecorder {
	body, _ := json.Marshal(payload)
	request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

// A prompt that cannot be rendered within the limits is refused when it is
// saved: stored, it would fail (or take down) every later classification.
func TestUpdatePromptsHandler_RefusesTemplatesBeyondTheRenderLimits(t *testing.T) {
	router := setupTestRouter(t)
	router.POST("/api/prompts", updatePromptsHandler)
	promptPath := filepath.Join("prompts", "title_prompt.tmpl")
	require.NoError(t, os.WriteFile(promptPath, []byte("Initial {{.Content}}"), 0600))

	for _, content := range []string{
		`{{ repeat 2000000000 "A" }}`,
		`{{ range until 100000 }}{{ $.Content }}{{ end }}`,
		`{{ $l := until 1000 }}{{ range $l }}{{ range $l }}{{ range $l }}{{ end }}{{ end }}{{ end }}`,
		`{{ define "a" }}{{ template "a" }}{{ end }}{{ template "a" }}`,
		`{{ genPrivateKey "rsa" }}`,
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		response := postJSON(router, "/api/prompts", gin.H{"filename": "title_prompt.tmpl", "content": content})
		runtime.ReadMemStats(&after)

		assert.Equal(t, http.StatusBadRequest, response.Code, content)
		assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(400<<20), content)
		stored, err := os.ReadFile(promptPath)
		require.NoError(t, err)
		assert.Equal(t, "Initial {{.Content}}", string(stored), "the saved prompt is untouched")
	}

	// An ordinary prompt is saved, with nothing left behind next to it.
	response := postJSON(router, "/api/prompts", gin.H{"filename": "title_prompt.tmpl", "content": "Title for: {{.Content}} {{.AvailableTags | join \", \"}}"})
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	stored, err := os.ReadFile(promptPath)
	require.NoError(t, err)
	assert.Contains(t, string(stored), "Title for:")
	entries, err := os.ReadDir("prompts")
	require.NoError(t, err)
	for _, entry := range entries {
		assert.Equal(t, ".tmpl", filepath.Ext(entry.Name()), "no temporary file left in prompts/: %s", entry.Name())
		assert.NotEqual(t, '.', rune(entry.Name()[0]), entry.Name())
	}
}

// A prompt is a file directly in prompts/, nothing else.
func TestUpdatePromptsHandler_RefusesPathsOutsideThePromptFolder(t *testing.T) {
	router := setupTestRouter(t)
	router.POST("/api/prompts", updatePromptsHandler)
	require.NoError(t, os.MkdirAll(filepath.Join("prompts", "sub"), 0750))

	for _, name := range []string{"sub/x.tmpl", "../evil.tmpl", "/etc/x.tmpl", ".tmpl", "a/../b.tmpl", `sub\x.tmpl/y.tmpl`} {
		response := postJSON(router, "/api/prompts", gin.H{"filename": name, "content": "x"})
		assert.Equal(t, http.StatusBadRequest, response.Code, name)
	}
	entries, err := os.ReadDir(filepath.Join("prompts", "sub"))
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// The ad-hoc analysis renders a caller-supplied template: one that exceeds
// the limits is refused before anything is sent to the LLM.
func TestAnalyzeDocumentsHandler_RefusesTemplateBomb(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fake := newFakePaperless(t)
	fake.addDoc(&fakeDoc{ID: 1, Title: "t", Content: "conteúdo"})
	llm := &mockLLM{Response: "analysis"}
	app := &App{Client: fake.client(), LLM: llm}
	router := gin.New()
	router.POST("/api/analyze-documents", app.analyzeDocumentsHandler)

	for _, prompt := range []string{
		`{{ repeat 2000000000 "A" }}`,
		`{{ range until 100000 }}{{ range $.Documents }}{{ .Content }}{{ .Content }}{{ .Content }}{{ .Content }}{{ .Content }}{{ end }}{{ end }}`,
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		response := postJSON(router, "/api/analyze-documents", gin.H{"document_ids": []int{1}, "prompt": prompt})
		runtime.ReadMemStats(&after)
		assert.Equal(t, http.StatusBadRequest, response.Code, prompt)
		assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(400<<20), prompt)
		assert.Empty(t, llm.lastPrompt, "nothing reaches the LLM")
	}

	response := postJSON(router, "/api/analyze-documents", gin.H{"document_ids": []int{1}, "prompt": `{{ range .Documents }}{{ .Title }}: {{ .Content }}{{ end }}`})
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, "t: conteúdo", llm.lastPrompt)
}

// What a person applies from the review screen was reviewed: fields that had
// no suggestion do not flag the document there.
func TestUpdateDocumentsHandler_DoesNotFlagReviewedDocuments(t *testing.T) {
	gin.SetMode(gin.TestMode)
	env := newHistoryEnv(t)
	env.fake.addDoc(&fakeDoc{ID: 1, Title: "old"})
	app := &App{Client: env.client, Database: env.db}
	router := gin.New()
	router.PATCH("/api/update-documents", app.updateDocumentsHandler)

	body, _ := json.Marshal([]DocumentSuggestion{{
		ID: 1, OriginalDocument: Document{ID: 1, Title: "old"}, SuggestedTitle: "typed by the reviewer",
		FailedFields: []string{"title: the model's answer was cut off"},
	}})
	request := httptest.NewRequest(http.MethodPatch, "/api/update-documents", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Empty(t, response.Body.String(), "applied in full: no partial report")
	assert.Equal(t, "typed by the reviewer", env.fake.doc(1).Title)
	assert.Empty(t, env.fake.doc(1).Tags, "no fail tag")
}
