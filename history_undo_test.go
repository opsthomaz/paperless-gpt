package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func historyRouter(env *historyEnv) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	app := &App{Client: env.client, Database: env.db}
	router.GET("/api/modifications", app.getModificationHistoryHandler)
	router.GET("/api/modifications/:id", app.getModificationHandler)
	router.POST("/api/undo-modification/:id", app.undoModificationHandler)
	return router
}

func postUndo(t *testing.T, router *gin.Engine, id uint) (int, map[string]interface{}) {
	t.Helper()
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/undo-modification/%d", id), nil))
	body := map[string]interface{}{}
	if response.Body.Len() > 0 {
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body), response.Body.String())
	}
	return response.Code, body
}

func listHistory(t *testing.T, router *gin.Engine, query string) (items []ModificationListItem, raw string) {
	t.Helper()
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/modifications"+query, nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var page struct {
		Items      []ModificationListItem `json:"items"`
		TotalItems int                    `json:"totalItems"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
	return page.Items, response.Body.String()
}

func insertLegacyRow(t *testing.T, env *historyEnv, documentID int, field, previous, current string) uint {
	t.Helper()
	row := ModificationHistory{DocumentID: documentID, ModField: field, PreviousValue: previous, NewValue: current}
	require.NoError(t, InsertModification(env.db, &row))
	return row.ID
}

func isUndone(t *testing.T, env *historyEnv, id uint) bool {
	t.Helper()
	row, err := GetModification(env.db, int(id))
	require.NoError(t, err)
	return row.Undone
}

// Undo restores the previous value of every field type.
func TestUndo_RestoresEveryField(t *testing.T) {
	setWorkflowTagsForTest(t)
	env := newHistoryEnv(t)
	f := env.fake
	f.customFields = []map[string]interface{}{{"id": 1, "name": "Número", "data_type": "string"}, {"id": 2, "name": "Valor", "data_type": "string"}}
	oldCorr := f.addCorrespondent("Antigo")
	f.addCorrespondent("Novo")
	oldType := f.addDocType("Carta")
	f.addDocType("Fatura")
	tagA, auto := f.addTag("a"), f.addTag("paperless-gpt-auto")
	f.addTag("b")
	oldFields := []map[string]interface{}{{"field": float64(2), "value": "R$ 10,00"}}
	original := fakeDoc{ID: 2, Title: "old title", Content: "old text\nsecond line", Created: "2024-01-01",
		Tags: []int{tagA, auto}, Correspondent: intPtr(oldCorr), DocumentType: intPtr(oldType), CustomFields: oldFields}
	doc := original
	f.addDoc(&doc)

	require.NoError(t, env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
		ID:                     2,
		OriginalDocument:       Document{ID: 2, Title: "old title", Tags: []string{"a", "paperless-gpt-auto"}},
		SuggestedTitle:         "new title",
		SuggestedContent:       "new text",
		SuggestedTags:          []string{"b"},
		RemoveTags:             []string{"paperless-gpt-auto"},
		SuggestedCorrespondent: "Novo",
		SuggestedDocumentType:  "Fatura",
		SuggestedCreatedDate:   "2024-02-02",
		SuggestedCustomFields:  []CustomFieldSuggestion{{ID: 1, Name: "Número", Value: "NF-1"}},
		CustomFieldsEnable:     true,
		CustomFieldsWriteMode:  "append",
	}}, env.db, false))
	changed := f.doc(2)
	require.Equal(t, "new title", changed.Title)
	require.Len(t, changed.CustomFields, 2)

	router := historyRouter(env)
	items, _ := listHistory(t, router, "?pageSize=50")
	require.Len(t, items, 7, "title, content, tags, correspondent, document type, created date, custom fields")
	for _, item := range items {
		assert.True(t, item.Undoable, "%s: %s", item.ModField, item.UndoBlockedReason)
		code, body := postUndo(t, router, item.ID)
		require.Equal(t, http.StatusOK, code, "%s: %v", item.ModField, body)
		assert.True(t, isUndone(t, env, item.ID))
	}

	restored := f.doc(2)
	assert.Equal(t, original.Title, restored.Title)
	assert.Equal(t, original.Content, restored.Content)
	assert.Equal(t, original.Created, restored.Created)
	assert.Equal(t, oldCorr, *restored.Correspondent)
	assert.Equal(t, oldType, *restored.DocumentType)
	assert.Equal(t, oldFields, restored.CustomFields)
	assert.Equal(t, []string{"a"}, f.tagNames(restored.Tags), "the tag is back; the trigger tag is not put back")

	// Each undo is itself in the history, and a second undo is refused.
	var total int64
	require.NoError(t, env.db.Model(&ModificationHistory{}).Count(&total).Error)
	assert.EqualValues(t, 14, total)
	code, _ := postUndo(t, router, items[0].ID)
	assert.Equal(t, http.StatusBadRequest, code)
}

// A correspondent or document type the document did not have before is
// removed again by the undo.
func TestUndo_RestoresNoCorrespondent(t *testing.T) {
	env := newHistoryEnv(t)
	env.fake.addDoc(&fakeDoc{ID: 3, Title: "t"})
	require.NoError(t, env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
		ID: 3, OriginalDocument: Document{ID: 3, Title: "t"},
		SuggestedCorrespondent: "Novo Remetente", SuggestedDocumentType: "Novo Tipo",
	}}, env.db, false))
	require.NotNil(t, env.fake.doc(3).Correspondent)

	router := historyRouter(env)
	items, _ := listHistory(t, router, "")
	require.Len(t, items, 2)
	for _, item := range items {
		code, body := postUndo(t, router, item.ID)
		require.Equal(t, http.StatusOK, code, "%v", body)
	}
	assert.Nil(t, env.fake.doc(3).Correspondent)
	assert.Nil(t, env.fake.doc(3).DocumentType)
}

// Undo refuses, with a message and without writing, when the document was
// changed again after the entry.
func TestUndo_RefusesWhenTheDocumentChangedSince(t *testing.T) {
	setWorkflowTagsForTest(t)
	env := newHistoryEnv(t)
	f := env.fake
	tagA, tagB, tagC := f.addTag("a"), f.addTag("b"), f.addTag("c")
	corrA, corrB, corrC := f.addCorrespondent("A"), f.addCorrespondent("B"), f.addCorrespondent("C")
	doc := &fakeDoc{ID: 2, Title: "old", Content: "old text", Created: "2024-01-01", Tags: []int{tagA}, Correspondent: intPtr(corrA)}
	f.addDoc(doc)
	require.NoError(t, env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
		ID: 2, OriginalDocument: Document{ID: 2},
		SuggestedTitle: "new", SuggestedContent: "new text", SuggestedTags: []string{"b"},
		SuggestedCorrespondent: "B", SuggestedCreatedDate: "2024-02-02",
	}}, env.db, false))
	_ = tagB
	_ = corrB

	// A person edits every field afterwards.
	f.mu.Lock()
	doc.Title, doc.Content, doc.Created = "edited by hand", "corrected text", "2024-03-03"
	doc.Tags, doc.Correspondent = []int{tagC}, intPtr(corrC)
	f.mu.Unlock()
	patchesBefore := len(f.requests("PATCH", "/api/documents/"))

	router := historyRouter(env)
	items, _ := listHistory(t, router, "")
	require.Len(t, items, 5)
	for _, item := range items {
		code, body := postUndo(t, router, item.ID)
		assert.Equal(t, http.StatusConflict, code, "%s: %v", item.ModField, body)
		assert.Contains(t, body["error"], "changed again after this entry", item.ModField)
		assert.False(t, isUndone(t, env, item.ID))
	}
	assert.Len(t, f.requests("PATCH", "/api/documents/"), patchesBefore, "nothing may be written")
	assert.Equal(t, "edited by hand", f.doc(2).Title)
	assert.Equal(t, "corrected text", f.doc(2).Content)
}

// Entries written before structured values existed are undone when their
// text can be read without guessing, and refused with a reason otherwise.
func TestUndo_LegacyEntries(t *testing.T) {
	setWorkflowTagsForTest(t)
	env := newHistoryEnv(t)
	f := env.fake
	auto := f.addTag("paperless-gpt-auto")
	f.addTag("Contas a pagar")
	inbox := f.addTag("inbox")
	banco := f.addTag("Banco")
	// "x y" can be read as one tag or as two.
	f.addTag("x y")
	tagX := f.addTag("x")
	tagY := f.addTag("y")
	corrOld, corrNew := f.addCorrespondent("Receita Federal"), f.addCorrespondent("Prefeitura")
	typeOld, typeNew := f.addDocType("Carta"), f.addDocType("Fatura")
	_ = auto
	router := historyRouter(env)

	type legacyCase struct {
		name            string
		doc             fakeDoc
		field           string
		previous, value string
		wantCode        int
		wantReason      string
		check           func(t *testing.T, doc fakeDoc)
	}
	cases := []legacyCase{
		{
			name: "tags: names with spaces, new value as ids",
			doc:  fakeDoc{Tags: []int{banco, inbox}}, field: "tags",
			previous: "[paperless-gpt-auto Contas a pagar inbox]", value: fmt.Sprintf("[%d %d]", inbox, banco),
			wantCode: http.StatusOK,
			check: func(t *testing.T, doc fakeDoc) {
				assert.Equal(t, []string{"Contas a pagar", "inbox"}, f.tagNames(doc.Tags), "restored without the trigger tag")
			},
		},
		{
			name: "tags: readable in two ways",
			doc:  fakeDoc{Tags: []int{banco}}, field: "tags",
			previous: "[x y]", value: fmt.Sprintf("[%d]", banco),
			wantCode: http.StatusUnprocessableEntity, wantReason: "more than one way",
		},
		{
			name: "tags: a tag that no longer exists",
			doc:  fakeDoc{Tags: []int{banco}}, field: "tags",
			previous: "[inbox apagada]", value: fmt.Sprintf("[%d]", banco),
			wantCode: http.StatusUnprocessableEntity, wantReason: "no longer exists",
		},
		{
			name: "tags: changed since",
			doc:  fakeDoc{Tags: []int{banco, tagX}}, field: "tags",
			previous: "[inbox]", value: fmt.Sprintf("[%d]", banco),
			wantCode: http.StatusConflict,
		},
		{
			name: "tags: only the trigger tag was removed",
			doc:  fakeDoc{Tags: []int{tagY}}, field: "tags",
			previous: "[paperless-gpt-auto y]", value: fmt.Sprintf("[%d]", tagY),
			wantCode: http.StatusUnprocessableEntity, wantReason: "would change nothing",
		},
		{
			name: "title", doc: fakeDoc{Title: "Novo título"}, field: "title",
			previous: "scan_0001", value: "Novo título", wantCode: http.StatusOK,
			check: func(t *testing.T, doc fakeDoc) { assert.Equal(t, "scan_0001", doc.Title) },
		},
		{
			name: "content", doc: fakeDoc{Title: "t", Content: "texto do OCR"}, field: "content",
			previous: "texto anterior\ncom duas linhas", value: "texto do OCR\n", wantCode: http.StatusOK,
			check: func(t *testing.T, doc fakeDoc) { assert.Equal(t, "texto anterior\ncom duas linhas", doc.Content) },
		},
		{
			name: "content: previous text not recorded", doc: fakeDoc{Title: "t", Content: "texto do OCR"}, field: "content",
			previous: "", value: "texto do OCR", wantCode: http.StatusUnprocessableEntity, wantReason: "was not recorded",
		},
		{
			name: "created date, older field name", doc: fakeDoc{Title: "t", Created: "2026-03-10"}, field: "created",
			previous: "2026-01-05", value: "2026-03-10", wantCode: http.StatusOK,
			check: func(t *testing.T, doc fakeDoc) { assert.Equal(t, "2026-01-05", doc.Created) },
		},
		{
			name: "created date: nothing changed", doc: fakeDoc{Title: "t", Created: "2026-03-10"}, field: "created_date",
			previous: "2026-03-10", value: "2026-03-10", wantCode: http.StatusUnprocessableEntity, wantReason: "changed nothing",
		},
		{
			name: "created date: new value not recorded", doc: fakeDoc{Title: "t", Created: "2026-03-10"}, field: "created_date",
			previous: "2026-01-05", value: "<nil>", wantCode: http.StatusUnprocessableEntity, wantReason: "was not recorded",
		},
		{
			name: "correspondent: name before, id after", doc: fakeDoc{Title: "t", Correspondent: intPtr(corrNew)}, field: "correspondent",
			previous: "Receita Federal", value: fmt.Sprint(corrNew), wantCode: http.StatusOK,
			check: func(t *testing.T, doc fakeDoc) { assert.Equal(t, corrOld, *doc.Correspondent) },
		},
		{
			name: "correspondent: none before", doc: fakeDoc{Title: "t", Correspondent: intPtr(corrNew)}, field: "correspondent",
			previous: "", value: fmt.Sprint(corrNew), wantCode: http.StatusOK,
			check: func(t *testing.T, doc fakeDoc) { assert.Nil(t, doc.Correspondent) },
		},
		{
			name: "correspondent: renamed since", doc: fakeDoc{Title: "t", Correspondent: intPtr(corrNew)}, field: "correspondent",
			previous: "Receita Federal do Brasil", value: fmt.Sprint(corrNew), wantCode: http.StatusUnprocessableEntity, wantReason: "no longer exists",
		},
		{
			name: "document type: name before", doc: fakeDoc{Title: "t", DocumentType: intPtr(typeNew)}, field: "document_type",
			previous: "Carta", value: fmt.Sprint(typeNew), wantCode: http.StatusOK,
			check: func(t *testing.T, doc fakeDoc) { assert.Equal(t, typeOld, *doc.DocumentType) },
		},
		{
			name: "document type: previous value not recorded", doc: fakeDoc{Title: "t", DocumentType: intPtr(typeNew)}, field: "document_type",
			previous: "", value: fmt.Sprint(typeNew), wantCode: http.StatusUnprocessableEntity, wantReason: "was not recorded",
		},
		{
			name: "custom fields: previous value not recorded", doc: fakeDoc{Title: "t"}, field: "custom_fields",
			previous: "null", value: `[{"field":1,"value":"x"}]`, wantCode: http.StatusUnprocessableEntity, wantReason: "were not recorded",
		},
		{
			name: "unknown field", doc: fakeDoc{Title: "t"}, field: "storage_path",
			previous: "a", value: "b", wantCode: http.StatusUnprocessableEntity, wantReason: "not available",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := tc.doc
			doc.ID = 1000 + i
			if doc.Title == "" {
				doc.Title = "t"
			}
			f.addDoc(&doc)
			id := insertLegacyRow(t, env, doc.ID, tc.field, tc.previous, tc.value)
			before := f.doc(doc.ID)

			// The list says the same as the undo itself.
			items, _ := listHistory(t, router, "?pageSize=100")
			var listed *ModificationListItem
			for j := range items {
				if items[j].ID == id {
					listed = &items[j]
				}
			}
			require.NotNil(t, listed)
			if tc.wantCode == http.StatusUnprocessableEntity {
				assert.False(t, listed.Undoable)
				assert.Contains(t, listed.UndoBlockedReason, tc.wantReason)
			} else {
				assert.True(t, listed.Undoable, listed.UndoBlockedReason)
			}

			code, body := postUndo(t, router, id)
			require.Equal(t, tc.wantCode, code, "%v", body)
			if tc.wantCode == http.StatusOK {
				assert.True(t, isUndone(t, env, id))
				tc.check(t, f.doc(doc.ID))
				return
			}
			assert.False(t, isUndone(t, env, id))
			assert.Equal(t, before, f.doc(doc.ID), "a refused undo writes nothing")
			if tc.wantReason != "" {
				assert.Contains(t, body["error"], tc.wantReason)
			}
			// The stored entry is left exactly as it was.
			row, err := GetModification(env.db, int(id))
			require.NoError(t, err)
			assert.Equal(t, tc.previous, row.PreviousValue)
			assert.Equal(t, tc.value, row.NewValue)
		})
	}
}

// The previous content is kept in full, the list does not carry it, and one
// entry can be read in full.
func TestHistory_ContentIsKeptWholeAndListedShort(t *testing.T) {
	env := newHistoryEnv(t)
	previousText := strings.TrimSpace(strings.Repeat("Página anterior com acentuação: ção, ã, é. ", 20000)) // about 900 KB
	env.fake.addDoc(&fakeDoc{ID: 1, Title: "t", Content: previousText})
	require.NoError(t, env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
		ID: 1, OriginalDocument: Document{ID: 1, Title: "t"}, SuggestedContent: "texto novo do OCR",
	}}, env.db, false))

	router := historyRouter(env)
	items, raw := listHistory(t, router, "")
	require.Len(t, items, 1)
	item := items[0]
	assert.Less(t, len(raw), 20000, "the list response must not carry the document text")
	assert.True(t, item.PreviousTruncated)
	assert.Equal(t, len([]rune(previousText)), item.PreviousLength)
	assert.Len(t, []rune(item.PreviousValue), historyListValueLimit)
	assert.True(t, strings.HasPrefix(previousText, item.PreviousValue), "cut between characters")
	assert.False(t, item.NewTruncated)
	assert.True(t, item.Undoable)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/modifications/%d", item.ID), nil))
	require.Equal(t, http.StatusOK, response.Code)
	var full ModificationHistory
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &full))
	assert.True(t, previousText == full.PreviousValue, "the earlier text is recoverable in full")

	code, body := postUndo(t, router, item.ID)
	require.Equal(t, http.StatusOK, code, "%v", body)
	assert.True(t, previousText == env.fake.doc(1).Content, "the earlier text is restored in full")
}

// A document whose text really was empty can be set back to empty: the
// structured values say so, which an older entry could not.
func TestUndo_RestoresEmptyContentWhenRecorded(t *testing.T) {
	env := newHistoryEnv(t)
	env.fake.addDoc(&fakeDoc{ID: 1, Title: "t", Content: ""})
	require.NoError(t, env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
		ID: 1, OriginalDocument: Document{ID: 1, Title: "t"}, SuggestedContent: "texto do OCR",
	}}, env.db, false))
	router := historyRouter(env)
	items, _ := listHistory(t, router, "")
	require.Len(t, items, 1)
	require.True(t, items[0].Undoable, items[0].UndoBlockedReason)
	code, body := postUndo(t, router, items[0].ID)
	require.Equal(t, http.StatusOK, code, "%v", body)
	assert.Equal(t, "", env.fake.doc(1).Content)
}

func TestUndo_UnknownAndInvalidIDs(t *testing.T) {
	env := newHistoryEnv(t)
	router := historyRouter(env)
	code, _ := postUndo(t, router, 999)
	assert.Equal(t, http.StatusNotFound, code)

	for _, path := range []string{"/api/undo-modification/abc", "/api/undo-modification/0", "/api/undo-modification/-3"} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, nil))
		assert.Equal(t, http.StatusBadRequest, response.Code, path)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/modifications/999", nil))
	assert.Equal(t, http.StatusNotFound, response.Code)
}

// The list orders entries of the same second by id and pages through them.
func TestHistory_ListPagesInStableOrder(t *testing.T) {
	env := newHistoryEnv(t)
	for i := 0; i < 25; i++ {
		insertLegacyRow(t, env, i, "title", "a", fmt.Sprintf("b%d", i))
	}
	router := historyRouter(env)
	first, _ := listHistory(t, router, "?page=1&pageSize=10")
	second, _ := listHistory(t, router, "?page=2&pageSize=10")
	require.Len(t, first, 10)
	require.Len(t, second, 10)
	for i := 1; i < len(first); i++ {
		assert.Greater(t, first[i-1].ID, first[i].ID)
	}
	assert.Greater(t, first[9].ID, second[0].ID)
}

func TestSegmentLegacyTags(t *testing.T) {
	known := map[string]int{"Inbox": 4, "Boîte de réception": 3, "Boîte": 9, "a b": 1, "a": 2, "b": 5}

	ids, names, reason := segmentLegacyTags(strings.Fields("Inbox Boîte de réception"), known)
	require.Empty(t, reason)
	assert.Equal(t, []int{4, 3}, ids)
	assert.Equal(t, []string{"Inbox", "Boîte de réception"}, names)

	ids, names, reason = segmentLegacyTags(strings.Fields("inbox"), known)
	require.Empty(t, reason)
	assert.Equal(t, []int{4}, ids)
	assert.Equal(t, []string{"Inbox"}, names, "the stored spelling")

	ids, _, reason = segmentLegacyTags(nil, known)
	assert.Empty(t, reason)
	assert.Empty(t, ids)

	_, _, reason = segmentLegacyTags(strings.Fields("a b"), known)
	assert.Contains(t, reason, "more than one way")
	_, _, reason = segmentLegacyTags(strings.Fields("Inbox Deleted Tag"), known)
	assert.Contains(t, reason, "no longer exists")
	_, _, reason = segmentLegacyTags(strings.Fields("3 2"), known)
	assert.NotEmpty(t, reason, "ids where names are expected are not guessed at")
}
