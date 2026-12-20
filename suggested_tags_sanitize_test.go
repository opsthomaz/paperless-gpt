package main

import (
	"context"
	"strings"
	"testing"
	"text/template"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A tag name is short and on one line. Text that leaked into the model's
// answer must not become a tag, least of all when new tags are created.
func TestGetSuggestedTags_DiscardsMalformedTags(t *testing.T) {
	previousTokenLimit := tokenLimit
	tokenLimit = 0
	t.Cleanup(func() { tokenLimit = previousTokenLimit })
	isolateWorkflowSettings(t)

	tmpl := template.Must(template.New("tag").Parse(`{{.Content}}`))
	logger := logrus.NewEntry(logrus.New())
	available := []string{"Invoice", "Receipt"}

	longestAllowed := strings.Repeat("é", maxTagNameLength)
	reply := strings.Join([]string{
		"invoice",
		"Imposto de Renda",
		strings.Repeat("x", maxTagNameLength+1),
		"first line\nsecond line",
		longestAllowed,
	}, ", ")

	for _, createNew := range []bool{true, false} {
		previousCreateNewTags := createNewTags
		createNewTags = createNew
		settingsMutex.Lock()
		previousSetting := settings.TagsAutoCreate
		settings.TagsAutoCreate = false
		settingsMutex.Unlock()
		t.Cleanup(func() {
			createNewTags = previousCreateNewTags
			settingsMutex.Lock()
			settings.TagsAutoCreate = previousSetting
			settingsMutex.Unlock()
		})

		app := &App{LLM: &documentTypeTestLLM{reply: reply}}
		tags, err := app.getSuggestedTags(context.Background(), "content", "title", available, nil, logger, tmpl)
		require.NoError(t, err)

		if createNew {
			assert.ElementsMatch(t, []string{"Invoice", "Imposto de Renda", longestAllowed}, tags)
		} else {
			assert.Equal(t, []string{"Invoice"}, tags)
		}
	}
}
