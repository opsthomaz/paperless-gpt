package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"text/template"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
)

// documentTypeTestLLM answers every prompt with a fixed reply.
type documentTypeTestLLM struct{ reply string }

func (m *documentTypeTestLLM) Call(context.Context, string, ...llms.CallOption) (string, error) {
	return m.reply, nil
}

func (m *documentTypeTestLLM) GenerateContent(context.Context, []llms.MessageContent, ...llms.CallOption) (*llms.ContentResponse, error) {
	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: m.reply}}}, nil
}

// A suggested document type that paperless-ngx does not have yet is kept, so
// it can be created when the suggestion is applied. One that exists is
// returned in the stored spelling.
func TestGetSuggestedDocumentType_KeepsNewType(t *testing.T) {
	previousTokenLimit := tokenLimit
	tokenLimit = 0
	t.Cleanup(func() { tokenLimit = previousTokenLimit })

	tmpl := template.Must(template.New("document-type").Parse(`{{.Content}}`))
	logger := logrus.NewEntry(logrus.New())
	available := []string{"Invoice", "Contrato de Locação"}

	tests := []struct {
		name  string
		reply string
		want  string
	}{
		{name: "existing type, other case", reply: "contrato de locação", want: "Contrato de Locação"},
		{name: "new type", reply: " Certidão de Nascimento \n", want: "Certidão de Nascimento"},
		{name: "no suggestion", reply: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := &App{LLM: &documentTypeTestLLM{reply: tt.reply}}
			got, err := app.getSuggestedDocumentType(context.Background(), "content", "title", available, logger, tmpl)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// documentTypeUpdateEnv prepares the mock paperless-ngx endpoints an update
// with a document type needs and records what was sent.
type documentTypeUpdateEnv struct {
	*testEnv
	patched     map[string]interface{}
	created     []map[string]interface{}
	createCode  int
	createReply string
}

func newDocumentTypeUpdateEnv(t *testing.T, existingTypes string) *documentTypeUpdateEnv {
	env := &documentTypeUpdateEnv{testEnv: newTestEnv(t), createCode: http.StatusCreated, createReply: `{"id":42,"name":"created"}`}
	t.Cleanup(env.teardown)

	env.setMockResponse("/api/tags/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"results":[]}`))
	})
	env.setMockResponse("/api/documents/1/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			_ = json.NewDecoder(r.Body).Decode(&env.patched)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	})
	env.setMockResponse("/api/document_types/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			env.created = append(env.created, body)
			w.WriteHeader(env.createCode)
			_, _ = w.Write([]byte(env.createReply))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"results":[` + existingTypes + `]}`))
	})
	return env
}

func TestUpdateDocuments_CreatesMissingDocumentType(t *testing.T) {
	env := newDocumentTypeUpdateEnv(t, `{"id":9,"name":"Invoice"}`)

	doc := DocumentSuggestion{
		ID:                    1,
		OriginalDocument:      Document{ID: 1, Title: "Scan", DocumentTypeName: "Invoice"},
		SuggestedDocumentType: " Certidão de Nascimento ",
	}
	require.NoError(t, env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{doc}, env.db, false))

	require.Len(t, env.created, 1, "the missing document type is created once")
	assert.Equal(t, "Certidão de Nascimento", env.created[0]["name"])
	assert.EqualValues(t, 1, env.created[0]["matching_algorithm"])
	assert.Equal(t, true, env.created[0]["is_insensitive"])
	assert.NotContains(t, env.created[0], "owner", "an unset owner is left to paperless-ngx")
	assert.EqualValues(t, 42, env.patched["document_type"])

	var history []ModificationHistory
	require.NoError(t, env.db.Where("document_id = ? AND mod_field = ?", 1, "document_type").Find(&history).Error)
	require.Len(t, history, 1)
	assert.Equal(t, "Invoice", history[0].PreviousValue)
}

func TestUpdateDocuments_ExistingDocumentTypeIsNotCreatedAgain(t *testing.T) {
	env := newDocumentTypeUpdateEnv(t, `{"id":9,"name":"Certidão de Nascimento"}`)

	doc := DocumentSuggestion{
		ID:                    1,
		OriginalDocument:      Document{ID: 1, Title: "Scan"},
		SuggestedDocumentType: "CERTIDÃO DE NASCIMENTO",
	}
	require.NoError(t, env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{doc}, env.db, false))

	assert.Empty(t, env.created)
	assert.EqualValues(t, 9, env.patched["document_type"])
}

// If the document type cannot be created, the other suggestions are still
// applied and the document is flagged, like for a correspondent.
func TestUpdateDocuments_DocumentTypeFailureDoesNotDropOtherFields(t *testing.T) {
	env := newDocumentTypeUpdateEnv(t, ``)
	env.createCode = http.StatusBadRequest
	env.createReply = `{"name":["document type with this name already exists."]}`

	doc := DocumentSuggestion{
		ID:                    1,
		OriginalDocument:      Document{ID: 1, Title: "Scan"},
		SuggestedTitle:        "Certidão 2024",
		SuggestedDocumentType: "Certidão de Nascimento",
	}
	err := env.client.UpdateDocuments(context.Background(), []DocumentSuggestion{doc}, env.db, false)

	var partial *PartialUpdateError
	require.ErrorAs(t, err, &partial, "the document is flagged, not failed")
	assert.Contains(t, partial.DroppedFields, "document_type")
	assert.Equal(t, "Certidão 2024", env.patched["title"], "the title is applied anyway")
	assert.NotContains(t, env.patched, "document_type")
}

func TestCreateOrGetDocumentType(t *testing.T) {
	env := newDocumentTypeUpdateEnv(t, `{"id":9,"name":"Invoice"}`)
	ctx := context.Background()

	id, err := env.client.CreateOrGetDocumentType(ctx, "invoice", nil)
	require.NoError(t, err)
	assert.Equal(t, 9, id, "an existing name is reused regardless of case")
	assert.Empty(t, env.created)

	owner := 3
	id, err = env.client.CreateOrGetDocumentType(ctx, "Receipt", &ObjPermissions{Owner: &owner})
	require.NoError(t, err)
	assert.Equal(t, 42, id)
	require.Len(t, env.created, 1)
	assert.Equal(t, "Receipt", env.created[0]["name"])
	assert.EqualValues(t, 3, env.created[0]["owner"])

	env.createCode = http.StatusForbidden
	env.createReply = `{"detail":"forbidden"}`
	_, err = env.client.CreateOrGetDocumentType(ctx, "Letter", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "403")
}
