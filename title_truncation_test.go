package main

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// paperless-ngx limits a title to 128 characters, not bytes: an accented
// title is cut at a character boundary and keeps all 128 characters.
func TestUpdateDocuments_TitleIsCutByCharacters(t *testing.T) {
	env := newDocumentTypeUpdateEnv(t, ``)

	longTitle := strings.Repeat("ação ", 40) // 200 characters, 280 bytes
	doc := DocumentSuggestion{
		ID:               1,
		OriginalDocument: Document{ID: 1, Title: "Scan"},
		SuggestedTitle:   longTitle,
	}
	require.NoError(t, env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{doc}, env.db, false))

	title, ok := env.patched["title"].(string)
	require.True(t, ok)
	assert.True(t, utf8.ValidString(title))
	assert.Equal(t, maxTitleLength, utf8.RuneCountInString(title))
	assert.Equal(t, string([]rune(longTitle)[:maxTitleLength]), title)
}
