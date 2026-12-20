package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The OCR provider follows the AI provider mode and can be gone by the time a
// queued job starts. That must be an error for the job, not a crash.
func TestProcessDocumentOCR_WithoutProvider(t *testing.T) {
	app := &App{}
	require.False(t, app.isOcrEnabled())

	doc, err := app.ProcessDocumentOCR(context.Background(), 1, OCROptions{}, "job-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "OCR is not enabled")
	assert.Nil(t, doc)
}
