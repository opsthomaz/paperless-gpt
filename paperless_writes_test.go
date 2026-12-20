package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setWorkflowTagsForTest sets the control tags to the production names.
func setWorkflowTagsForTest(t *testing.T) {
	t.Helper()
	prevManual, prevAuto, prevAutoOcr, prevComplete, prevFail := manualTag, autoTag, autoOcrTag, pdfOCRCompleteTag, failTag
	manualTag, autoTag, autoOcrTag, pdfOCRCompleteTag, failTag = "paperless-gpt", "paperless-gpt-auto", "paperless-gpt-ocr-auto", "paperless-gpt-ocr-complete", "paperless-gpt-failed"
	t.Cleanup(func() {
		manualTag, autoTag, autoOcrTag, pdfOCRCompleteTag, failTag = prevManual, prevAuto, prevAutoOcr, prevComplete, prevFail
	})
}

func patchBodies(t *testing.T, f *fakePaperless, documentID int) []map[string]interface{} {
	t.Helper()
	var bodies []map[string]interface{}
	for _, req := range f.requests("PATCH", "/api/documents/") {
		var body map[string]interface{}
		require.NoError(t, json.Unmarshal([]byte(req.Body), &body))
		bodies = append(bodies, body)
	}
	return bodies
}

func historyByField(t *testing.T, env *historyEnv) map[string][]ModificationHistory {
	t.Helper()
	var mods []ModificationHistory
	require.NoError(t, env.db.Order("id").Find(&mods).Error)
	byField := map[string][]ModificationHistory{}
	for _, m := range mods {
		byField[m.ModField] = append(byField[m.ModField], m)
	}
	return byField
}

func intPtr(n int) *int { return &n }

// Every request names the API version it was written for.
func TestPaperlessRequestsSendAPIVersion(t *testing.T) {
	f := newFakePaperless(t)
	client := f.client()
	ctx := context.Background()
	f.addDoc(&fakeDoc{ID: 1, Title: "t"})

	_, err := client.GetAllTags(ctx)
	require.NoError(t, err)
	_, err = client.ListCorrespondents(ctx)
	require.NoError(t, err)
	_, err = client.GetDocument(ctx, 1)
	require.NoError(t, err)
	require.NoError(t, client.PatchDocument(ctx, 1, map[string]interface{}{"title": "new"}))

	requests := f.requests("", "/api/")
	require.NotEmpty(t, requests)
	for _, req := range requests {
		assert.Equal(t, "application/json; version=10", req.Accept, "%s %s", req.Method, req.Path)
	}

	t.Setenv("PAPERLESS_API_VERSION", "9")
	_, err = client.GetAllTags(ctx)
	require.NoError(t, err)
	last := f.requests("", "/api/")
	assert.Equal(t, "application/json; version=9", last[len(last)-1].Accept)

	// A version the server does not serve is an error, not a silent change
	// of response shapes.
	t.Setenv("PAPERLESS_API_VERSION", "99")
	_, err = client.GetAllTags(ctx)
	assert.Error(t, err)

	t.Setenv("PAPERLESS_API_VERSION", "not-a-number")
	assert.Equal(t, defaultPaperlessAPIVersion, paperlessAPIVersion())
}

// A document's custom fields survive an update that does not concern them,
// also when the caller's copy of the document comes from a list and carries
// no custom fields, and when the feature is on with no field defined.
func TestUpdateDocuments_NeverWipesCustomFields(t *testing.T) {
	setWorkflowTagsForTest(t)
	existing := []map[string]interface{}{
		{"field": float64(2), "value": "EUR10.00"},
		{"field": float64(3), "value": "REF-KEEP-ME"},
	}

	t.Run("update without custom fields, feature on, none selected", func(t *testing.T) {
		env := newHistoryEnv(t)
		auto := env.fake.addTag("paperless-gpt-auto")
		env.fake.addDoc(&fakeDoc{ID: 7, Title: "scan_0001", Content: "old", Tags: []int{auto}, CustomFields: existing})

		// The copy the OCR path passes in: from the list, no custom fields.
		err := env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
			ID:                    7,
			OriginalDocument:      Document{ID: 7, Title: "scan_0001", Content: "old", Tags: []string{"paperless-gpt-auto"}},
			SuggestedTitle:        "Fatura de energia",
			SuggestedContent:      "fresh OCR text",
			RemoveTags:            []string{"paperless-gpt-auto"},
			CustomFieldsEnable:    true,
			CustomFieldsWriteMode: "update",
		}}, env.db, false)
		require.NoError(t, err)

		for _, body := range patchBodies(t, env.fake, 7) {
			assert.NotContains(t, body, "custom_fields", "an update that suggests no custom field must not send the field at all")
		}
		assert.Equal(t, existing, env.fake.doc(7).CustomFields)
		assert.Equal(t, "Fatura de energia", env.fake.doc(7).Title)
	})

	for _, mode := range []string{"append", "update"} {
		t.Run("suggested field is merged into the current fields, mode "+mode, func(t *testing.T) {
			env := newHistoryEnv(t)
			env.fake.customFields = []map[string]interface{}{
				{"id": 1, "name": "Invoice Number", "data_type": "string"},
				{"id": 2, "name": "Amount", "data_type": "string"},
				{"id": 3, "name": "Reference", "data_type": "string"},
			}
			env.fake.addDoc(&fakeDoc{ID: 7, Title: "t", CustomFields: existing})

			err := env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
				ID:                    7,
				OriginalDocument:      Document{ID: 7, Title: "t"}, // no custom fields in the copy
				SuggestedCustomFields: []CustomFieldSuggestion{{ID: 1, Name: "Invoice Number", Value: "INV-1"}},
				CustomFieldsEnable:    true,
				CustomFieldsWriteMode: mode,
			}}, env.db, false)
			require.NoError(t, err)

			got := env.fake.doc(7).CustomFields
			require.Len(t, got, 3, "the two existing fields stay, the suggested one is added")
			assert.Equal(t, "EUR10.00", got[0]["value"])
			assert.Equal(t, "REF-KEEP-ME", got[1]["value"])
			assert.Equal(t, "INV-1", got[2]["value"])

			// The history holds what the document had, so it can be undone.
			row := historyByField(t, env)["custom_fields"]
			require.Len(t, row, 1)
			detail, err := getModificationDetail(env.db, row[0].ID)
			require.NoError(t, err)
			require.NotNil(t, detail)
			var previous historyCustomFields
			require.NoError(t, json.Unmarshal([]byte(detail.PreviousData), &previous))
			assert.Len(t, previous.Fields, 2)
		})
	}
}

// One correspondent and one document type per real name: an entry that
// differs only by capitals, accents or punctuation is reused, never
// duplicated; one that differs by a word is a different entry.
func TestUpdateDocuments_ReusesEntriesWithTheSameNormalizedName(t *testing.T) {
	setWorkflowTagsForTest(t)
	env := newHistoryEnv(t)
	f := env.fake
	withoutDot := f.addCorrespondent("ADM do Brasil Ltda")
	withDot := f.addCorrespondent("ADM do Brasil Ltda.")
	notaFiscal := f.addDocType("Nota Fiscal de Serviço")
	// Eleven documents on the entry without the dot, two on the other.
	for i := 0; i < 13; i++ {
		corr := withoutDot
		if i < 2 {
			corr = withDot
		}
		f.addDoc(&fakeDoc{ID: 500 + i, Title: "x", Correspondent: intPtr(corr)})
	}
	ctx := context.Background()

	apply := func(id int, correspondent, documentType string) error {
		f.addDoc(&fakeDoc{ID: id, Title: "doc"})
		return env.client.UpdateDocuments(ctx, []DocumentSuggestion{{
			ID:                     id,
			OriginalDocument:       Document{ID: id, Title: "doc"},
			SuggestedCorrespondent: correspondent,
			SuggestedDocumentType:  documentType,
		}}, env.db, false)
	}

	for i, name := range []string{"adm do brasil ltda", "ADM DO BRASIL LTDA.", "ADM do Brasil, Ltda", " ADM  do Brasil Ltda "} {
		require.NoError(t, apply(10+i, name, "NOTA FISCAL DE SERVICO"))
		doc := f.doc(10 + i)
		require.NotNil(t, doc.Correspondent, name)
		assert.Equal(t, withoutDot, *doc.Correspondent, "%q is the correspondent with the most documents", name)
		require.NotNil(t, doc.DocumentType)
		assert.Equal(t, notaFiscal, *doc.DocumentType)
	}
	assert.Empty(t, f.requests("POST", "/api/correspondents/"), "no correspondent may be created")
	assert.Empty(t, f.requests("POST", "/api/document_types/"), "no document type may be created")

	// A name that exists exactly as given is an explicit choice.
	require.NoError(t, apply(20, "ADM do Brasil Ltda.", ""))
	assert.Equal(t, withDot, *f.doc(20).Correspondent)

	// Different words: a different correspondent and a different type.
	require.NoError(t, apply(21, "ADM do Brasil S.A.", "Nota Fiscal"))
	created := f.requests("POST", "/api/correspondents/")
	require.Len(t, created, 1)
	assert.Contains(t, created[0].Body, "ADM do Brasil S.A.")
	assert.Len(t, f.requests("POST", "/api/document_types/"), 1)
	assert.NotEqual(t, withoutDot, *f.doc(21).Correspondent)
	assert.NotEqual(t, notaFiscal, *f.doc(21).DocumentType)

	// The one just created is found again in every spelling.
	require.NoError(t, apply(22, "adm do brasil sa", "nota fiscal"))
	assert.Equal(t, *f.doc(21).Correspondent, *f.doc(22).Correspondent)
	assert.Equal(t, *f.doc(21).DocumentType, *f.doc(22).DocumentType)
	assert.Len(t, f.requests("POST", "/api/correspondents/"), 1)
	assert.Len(t, f.requests("POST", "/api/document_types/"), 1)

	// CreateOrGet itself applies the rule, for callers that go to it directly.
	id, err := env.client.CreateOrGetCorrespondent(ctx, instantiateCorrespondent("Adm do Brasil LTDA"), nil)
	require.NoError(t, err)
	assert.Equal(t, withoutDot, id)
	id, err = env.client.CreateOrGetDocumentType(ctx, "nota fiscal de serviço.", nil)
	require.NoError(t, err)
	assert.Equal(t, notaFiscal, id)
}

// What a document already has is not sent again, not created again and not
// recorded as a change, also when the caller's copy does not carry it.
func TestUpdateDocuments_UnchangedValuesAreNotWritten(t *testing.T) {
	setWorkflowTagsForTest(t)
	env := newHistoryEnv(t)
	f := env.fake
	corr := f.addCorrespondent("Receita Federal")
	docType := f.addDocType("Declaração")
	keep := f.addTag("impostos")
	f.addDoc(&fakeDoc{ID: 3, Title: "IRPF 2025", Content: "texto", Created: "2025-04-30",
		Tags: []int{keep}, Correspondent: intPtr(corr), DocumentType: intPtr(docType)})

	// A copy from the document list: no document type, no correspondent.
	err := env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
		ID:                     3,
		OriginalDocument:       Document{ID: 3, Title: "IRPF 2025", Content: "texto", Tags: []string{"impostos"}},
		SuggestedTitle:         "IRPF 2025",
		SuggestedTags:          []string{"impostos"},
		SuggestedCorrespondent: "RECEITA FEDERAL.",
		SuggestedDocumentType:  "declaracao",
		SuggestedCreatedDate:   "2025-04-30",
		SuggestedContent:       "texto",
	}}, env.db, false)
	require.NoError(t, err)

	assert.Empty(t, f.requests("PATCH", "/api/documents/"), "nothing changed, nothing is written")
	assert.Empty(t, f.requests("POST", "/api/"), "nothing is created")
	assert.Empty(t, historyByField(t, env), "a no-op is not a history entry")

	// A date in another notation that is the same day is no change either.
	err = env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
		ID: 3, OriginalDocument: Document{ID: 3, Title: "IRPF 2025", CreatedDate: "2020-01-01"},
		SuggestedCreatedDate: "2025.04.30",
	}}, env.db, false)
	require.NoError(t, err)
	assert.Empty(t, f.requests("PATCH", "/api/documents/"))
	assert.Empty(t, historyByField(t, env)["created_date"])

	// A different day is written and recorded with the date the document had.
	err = env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
		ID: 3, OriginalDocument: Document{ID: 3, Title: "IRPF 2025", CreatedDate: "2020-01-01"},
		SuggestedCreatedDate: "2025-05-02",
	}}, env.db, false)
	require.NoError(t, err)
	assert.Equal(t, "2025-05-02", f.doc(3).Created)
	rows := historyByField(t, env)["created_date"]
	require.Len(t, rows, 1)
	assert.Equal(t, "2025-04-30", rows[0].PreviousValue, "the previous value is what the document held, not the caller's stale copy")
	assert.Equal(t, "2025-05-02", rows[0].NewValue)
}

// Tags are computed from the tags the document has when the update is
// written, and the control tags are handled: the trigger tag comes off, the
// markers stay.
func TestUpdateDocuments_TagsFromCurrentStateAndControlTags(t *testing.T) {
	setWorkflowTagsForTest(t)
	env := newHistoryEnv(t)
	f := env.fake
	auto := f.addTag("paperless-gpt-auto")
	ocrAuto := f.addTag("paperless-gpt-ocr-auto")
	ocrDone := f.addTag("paperless-gpt-ocr-complete")
	failed := f.addTag("paperless-gpt-failed")
	inbox := f.addTag("inbox")
	taxes := f.addTag("taxes-2026")
	f.addTag("finance")

	// The copy was taken when the document had [auto, inbox]. Since then a
	// person removed "inbox", added "taxes-2026", and OCR marked it complete.
	f.addDoc(&fakeDoc{ID: 5, Title: "t", Tags: []int{auto, taxes, ocrDone, failed}})
	staleCopy := Document{ID: 5, Title: "t", Tags: []string{"paperless-gpt-auto", "inbox"}, TagIDs: []int{auto, inbox}}

	t.Run("classification replaces the tags", func(t *testing.T) {
		err := env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
			ID:               5,
			OriginalDocument: staleCopy,
			SuggestedTags:    []string{"finance", "taxes-2026"},
			RemoveTags:       []string{"paperless-gpt", "paperless-gpt-auto"},
		}}, env.db, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"finance", "paperless-gpt-failed", "paperless-gpt-ocr-complete", "taxes-2026"}, f.tagNames(f.doc(5).Tags),
			"the trigger tag is gone, the markers stay, the removed tag does not come back")
	})

	t.Run("OCR keeps the tags and swaps the control tags", func(t *testing.T) {
		f.addDoc(&fakeDoc{ID: 6, Title: "t", Tags: []int{ocrAuto, taxes}})
		err := env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
			ID:               6,
			OriginalDocument: Document{ID: 6, Title: "t", Tags: []string{"paperless-gpt-ocr-auto", "inbox"}, TagIDs: []int{ocrAuto, inbox}},
			SuggestedContent: "ocr text",
			SuggestedTags:    []string{"paperless-gpt-ocr-complete"},
			KeepOriginalTags: true,
			RemoveTags:       []string{"paperless-gpt-ocr-auto"},
		}}, env.db, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"paperless-gpt-ocr-complete", "taxes-2026"}, f.tagNames(f.doc(6).Tags))

		// The history records the tags the document really had, with ids.
		rows := historyByField(t, env)["tags"]
		last := rows[len(rows)-1]
		detail, err := getModificationDetail(env.db, last.ID)
		require.NoError(t, err)
		var previous, current historyTags
		require.NoError(t, json.Unmarshal([]byte(detail.PreviousData), &previous))
		require.NoError(t, json.Unmarshal([]byte(detail.NewData), &current))
		assert.ElementsMatch(t, []historyTag{{ID: ocrAuto, Name: "paperless-gpt-ocr-auto"}, {ID: taxes, Name: "taxes-2026"}}, previous.Tags)
		assert.ElementsMatch(t, []historyTag{{ID: ocrDone, Name: "paperless-gpt-ocr-complete"}, {ID: taxes, Name: "taxes-2026"}}, current.Tags)
	})

	t.Run("only the trigger tag left: it is still removed", func(t *testing.T) {
		f.addDoc(&fakeDoc{ID: 8, Title: "t", Tags: []int{auto}})
		err := env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
			ID:               8,
			OriginalDocument: Document{ID: 8, Title: "t", Tags: []string{"paperless-gpt-auto"}, TagIDs: []int{auto}},
			SuggestedTitle:   "t",
			RemoveTags:       []string{"paperless-gpt", "paperless-gpt-auto"},
		}}, env.db, false)
		require.NoError(t, err)
		assert.Empty(t, f.doc(8).Tags)
	})
}

// A value that cannot be used costs that one field, visibly, and nothing
// else: the rest is written and the caller is told which field was left out.
func TestUpdateDocuments_UnusableFieldDoesNotAbortTheUpdate(t *testing.T) {
	setWorkflowTagsForTest(t)
	env := newHistoryEnv(t)
	f := env.fake
	auto := f.addTag("paperless-gpt-auto")
	existing := f.addCorrespondent("ACME")
	f.addDoc(&fakeDoc{ID: 9, Title: "scan", Content: "tesseract", Tags: []int{auto}, Correspondent: intPtr(existing)})

	longName := strings.Repeat("Empresa Brasileira de Nomes Muito Compridos ", 8)
	err := env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
		ID:                     9,
		OriginalDocument:       Document{ID: 9, Title: "scan", Content: "tesseract", Tags: []string{"paperless-gpt-auto"}, Correspondent: "ACME"},
		SuggestedTitle:         "Contrato de locação",
		SuggestedContent:       "texto do OCR",
		SuggestedCorrespondent: longName,
		SuggestedDocumentType:  "Tipo\ncom duas linhas",
		RemoveTags:             []string{"paperless-gpt-auto"},
	}}, env.db, false)

	var partial *PartialUpdateError
	require.True(t, errors.As(err, &partial), "the caller is told, got %v", err)
	assert.ElementsMatch(t, []string{"correspondent", "document_type"}, partial.DroppedFields)

	doc := f.doc(9)
	assert.Equal(t, "Contrato de locação", doc.Title)
	assert.Equal(t, "texto do OCR", doc.Content)
	assert.Empty(t, doc.Tags, "the trigger tag is removed: the document must not be processed again")
	assert.Equal(t, existing, *doc.Correspondent, "the correspondent it had is kept")
	assert.Nil(t, doc.DocumentType)
	assert.Empty(t, f.requests("POST", "/api/correspondents/"))
	assert.Empty(t, f.requests("POST", "/api/document_types/"))

	// Words for "none" and refusals are not failures and create nothing.
	for i, answer := range []string{"Unknown", "Desconhecido", "Não identificado", "N/A", "-", "Sem remetente",
		"I cannot determine the correspondent", "Não foi possível identificar o remetente."} {
		id := 30 + i
		f.addDoc(&fakeDoc{ID: id, Title: "scan", Correspondent: intPtr(existing)})
		err := env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
			ID:                     id,
			OriginalDocument:       Document{ID: id, Title: "scan", Correspondent: "ACME"},
			SuggestedTitle:         "Novo título",
			SuggestedCorrespondent: answer,
			SuggestedDocumentType:  answer,
		}}, env.db, false)
		require.NoError(t, err, answer)
		assert.Equal(t, existing, *f.doc(id).Correspondent, answer)
		assert.Nil(t, f.doc(id).DocumentType, answer)
		assert.Equal(t, "Novo título", f.doc(id).Title)
	}
	assert.Empty(t, f.requests("POST", "/api/correspondents/"), "no correspondent named after a refusal")
	assert.Empty(t, f.requests("POST", "/api/document_types/"), "no document type named after a refusal")
}

// Fields the model failed on reach the caller the same way as fields
// paperless-ngx rejected, with the rest applied.
func TestUpdateDocuments_ReportsFailedFields(t *testing.T) {
	setWorkflowTagsForTest(t)
	env := newHistoryEnv(t)
	auto := env.fake.addTag("paperless-gpt-auto")
	env.fake.addDoc(&fakeDoc{ID: 4, Title: "scan", Tags: []int{auto}})

	err := env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
		ID:                   4,
		OriginalDocument:     Document{ID: 4, Title: "scan", Tags: []string{"paperless-gpt-auto"}},
		SuggestedCreatedDate: "2026-03-01",
		RemoveTags:           []string{"paperless-gpt-auto"},
		FailedFields:         []string{"title: the model's answer was cut off"},
	}}, env.db, false)
	var partial *PartialUpdateError
	require.True(t, errors.As(err, &partial), "got %v", err)
	assert.Equal(t, 4, partial.DocumentID)
	assert.Equal(t, []string{"title: the model's answer was cut off"}, partial.DroppedFields)
	assert.Equal(t, "scan", env.fake.doc(4).Title, "nothing was written as a title")
	assert.Equal(t, "2026-03-01", env.fake.doc(4).Created)
	assert.Empty(t, env.fake.doc(4).Tags)
}

// Every field is recorded with structured previous and new values: ids next
// to names, and the previous document type also when the caller's copy came
// from the list and does not carry it.
func TestUpdateDocuments_RecordsStructuredHistory(t *testing.T) {
	setWorkflowTagsForTest(t)
	env := newHistoryEnv(t)
	f := env.fake
	oldCorr, newCorr := f.addCorrespondent("Antigo"), f.addCorrespondent("Novo")
	oldType, newType := f.addDocType("Carta"), f.addDocType("Fatura")
	tagA, tagB := f.addTag("a"), f.addTag("b")
	f.addDoc(&fakeDoc{ID: 2, Title: "old title", Content: "old text", Created: "2024-01-01",
		Tags: []int{tagA}, Correspondent: intPtr(oldCorr), DocumentType: intPtr(oldType)})

	err := env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{{
		ID:                     2,
		OriginalDocument:       Document{ID: 2, Title: "old title", Content: "old text", Tags: []string{"a"}, Correspondent: "Antigo"},
		SuggestedTitle:         "new title",
		SuggestedContent:       "new text",
		SuggestedTags:          []string{"b"},
		SuggestedCorrespondent: "Novo",
		SuggestedDocumentType:  "Fatura",
		SuggestedCreatedDate:   "2024-02-02",
	}}, env.db, false)
	require.NoError(t, err)

	rows := historyByField(t, env)
	detailOf := func(field string) *ModificationDetail {
		require.Len(t, rows[field], 1, field)
		detail, err := getModificationDetail(env.db, rows[field][0].ID)
		require.NoError(t, err)
		require.NotNil(t, detail, field)
		return detail
	}

	assert.JSONEq(t, `{"text":"old title"}`, detailOf("title").PreviousData)
	assert.JSONEq(t, `{"text":"new title"}`, detailOf("title").NewData)
	assert.JSONEq(t, `{"text":"2024-01-01"}`, detailOf("created_date").PreviousData)
	assert.JSONEq(t, `{"text":"2024-02-02"}`, detailOf("created_date").NewData)

	var previousRef, currentRef historyRef
	require.NoError(t, json.Unmarshal([]byte(detailOf("correspondent").PreviousData), &previousRef))
	require.NoError(t, json.Unmarshal([]byte(detailOf("correspondent").NewData), &currentRef))
	assert.Equal(t, historyRef{ID: &oldCorr, Name: "Antigo"}, previousRef)
	assert.Equal(t, historyRef{ID: &newCorr, Name: "Novo"}, currentRef)

	require.NoError(t, json.Unmarshal([]byte(detailOf("document_type").PreviousData), &previousRef))
	require.NoError(t, json.Unmarshal([]byte(detailOf("document_type").NewData), &currentRef))
	assert.Equal(t, historyRef{ID: &oldType, Name: "Carta"}, previousRef, "read from the document, the copy did not carry it")
	assert.Equal(t, historyRef{ID: &newType, Name: "Fatura"}, currentRef)
	assert.Equal(t, "Carta", rows["document_type"][0].PreviousValue)

	var previousTags, currentTags historyTags
	require.NoError(t, json.Unmarshal([]byte(detailOf("tags").PreviousData), &previousTags))
	require.NoError(t, json.Unmarshal([]byte(detailOf("tags").NewData), &currentTags))
	assert.Equal(t, []historyTag{{ID: tagA, Name: "a"}}, previousTags.Tags)
	assert.Equal(t, []historyTag{{ID: tagB, Name: "b"}}, currentTags.Tags)

	// The content is kept once, in full, in the entry; the detail holds its
	// checksum.
	assert.Equal(t, "old text", rows["content"][0].PreviousValue)
	assert.Equal(t, "new text", rows["content"][0].NewValue)
	var previousContent historyContent
	require.NoError(t, json.Unmarshal([]byte(detailOf("content").PreviousData), &previousContent))
	assert.Equal(t, historyContentOf("old text"), previousContent)
}
