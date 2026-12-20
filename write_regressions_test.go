package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The trigger tag is removed also when paperless-ngx spells it with other
// capitals than the configuration and the document needs no other change.
// Otherwise the document stays in the queue and is classified again on
// every cycle.
func TestUpdateDocuments_RemovesTriggerTagSpelledWithOtherCapitals(t *testing.T) {
	setWorkflowTagsForTest(t)
	env := newHistoryEnv(t)
	auto := env.fake.addTag("Paperless-GPT-Auto")
	env.fake.addDoc(&fakeDoc{ID: 1, Title: "same", Tags: []int{auto}})

	doc, err := env.client.GetDocument(context.Background(), 1)
	require.NoError(t, err)
	err = env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
		ID: 1, OriginalDocument: doc, SuggestedTitle: "same", SuggestedTags: nil,
		RemoveTags: []string{manualTag, autoTag},
	}}, env.db, false)
	require.NoError(t, err)
	assert.Empty(t, env.fake.doc(1).Tags)
}

// A null or empty value from the model does not erase the value a custom
// field holds, in any write mode.
func TestUpdateDocuments_EmptyCustomFieldValueDoesNotErase(t *testing.T) {
	for _, mode := range []string{"update", "append", "replace"} {
		for _, value := range []interface{}{nil, "", "   ", []interface{}{}} {
			env := newHistoryEnv(t)
			env.fake.customFields = []map[string]interface{}{{"id": 1, "name": "Invoice Number", "data_type": "string"}}
			existing := []map[string]interface{}{{"field": float64(1), "value": "INV-HAND-TYPED"}}
			env.fake.addDoc(&fakeDoc{ID: 1, Title: "t", CustomFields: existing})

			err := env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
				ID: 1, OriginalDocument: Document{ID: 1, Title: "t"},
				SuggestedCustomFields: []CustomFieldSuggestion{{ID: 1, Name: "Invoice Number", Value: value}},
				CustomFieldsEnable:    true, CustomFieldsWriteMode: mode,
			}}, env.db, false)
			require.NoError(t, err, "%s %v", mode, value)
			assert.Equal(t, existing, env.fake.doc(1).CustomFields, "%s %v", mode, value)
			assert.Empty(t, env.fake.requests("PATCH", "/api/documents/"), "%s %v", mode, value)
		}
	}
}

// A select field is written with the id of its option when the model
// answers with the option's label.
func TestUpdateDocuments_SelectLabelIsSentAsOptionID(t *testing.T) {
	env := newHistoryEnv(t)
	env.fake.customFields = []map[string]interface{}{
		{"id": 1, "name": "Status", "data_type": "select", "extra_data": map[string]interface{}{
			"select_options": []map[string]interface{}{{"id": "abc123", "label": "Paid"}, {"id": "def456", "label": "Open"}},
		}},
		{"id": 2, "name": "Note", "data_type": "string"},
	}
	env.fake.addDoc(&fakeDoc{ID: 1, Title: "t"})

	for _, answer := range []string{"Paid", " paid ", "abc123"} {
		env.fake.mu.Lock()
		env.fake.docs[1].CustomFields = nil
		env.fake.mu.Unlock()
		err := env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
			ID: 1, OriginalDocument: Document{ID: 1, Title: "t"},
			SuggestedCustomFields: []CustomFieldSuggestion{{ID: 1, Name: "Status", Value: answer}, {ID: 2, Name: "Note", Value: "Paid"}},
			CustomFieldsEnable:    true, CustomFieldsWriteMode: "update",
		}}, env.db, false)
		require.NoError(t, err, answer)
		got := env.fake.doc(1).CustomFields
		require.Len(t, got, 2)
		assert.Equal(t, "abc123", got[0]["value"], answer)
		assert.Equal(t, "Paid", got[1]["value"], "a text field keeps the text")
	}
}

// When the trigger tag could not be removed, the update is not reported as
// a success: the caller would process the same document again at once.
func TestUpdateDocuments_FailedTriggerTagRemovalIsAnError(t *testing.T) {
	setWorkflowTagsForTest(t)
	env := newHistoryEnv(t)
	auto := env.fake.addTag("paperless-gpt-auto")
	env.fake.addDoc(&fakeDoc{ID: 1, Title: "old", Tags: []int{auto}})
	// The separate request that empties the tag list is refused.
	env.fake.rejectPatch = func(body map[string]interface{}) bool {
		tags, onlyTags := body["tags"].([]interface{})
		return onlyTags && len(tags) == 0 && len(body) == 1
	}

	err := env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
		ID: 1, OriginalDocument: Document{ID: 1, Title: "old", Tags: []string{"paperless-gpt-auto"}, TagIDs: []int{auto}},
		SuggestedTitle: "new", SuggestedTags: []string{"paperless-gpt-auto"},
		RemoveTags: []string{"paperless-gpt", "paperless-gpt-auto"},
	}}, env.db, false)
	require.Error(t, err)
	var partial *PartialUpdateError
	assert.False(t, errors.As(err, &partial), "not a partial success either")
	assert.Contains(t, err.Error(), "processing tag")

	assert.Equal(t, "new", env.fake.doc(1).Title, "the title was written")
	assert.Equal(t, []int{auto}, env.fake.doc(1).Tags, "the tag is still there, and the caller knows")
	assert.Len(t, historyByField(t, env)["title"], 1, "what was written is in the history")
}

// The correspondent list is read page by page, also when paperless-ngx
// builds its "next" links with its public address.
func TestListCorrespondents_FollowsNextLinksOnTheConfiguredAddress(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "2" {
			_, _ = w.Write([]byte(`{"results":[{"id":2,"name":"B","document_count":0}],"next":null}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"id":1,"name":"A","document_count":7}],"next":"https://paperless.example.invalid/api/correspondents/?page=2&page_size=1000"}`))
	}))
	defer server.Close()
	client := NewPaperlessClient(server.URL, "test-token")
	client.HTTPClient = server.Client()

	entries, err := client.ListCorrespondents(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []NamedEntry{{ID: 1, Name: "A", DocumentCount: 7}, {ID: 2, Name: "B", DocumentCount: 0}}, entries)
}
