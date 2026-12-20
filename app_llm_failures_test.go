package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"text/template"
	"unicode/utf8"

	"paperless-gpt/internal/llmerrors"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
)

// fieldAnswer is what the fake LLM returns for one field.
type fieldAnswer struct {
	text       string
	err        error
	stopReason string
}

// fieldLLM is a fake LLM that answers by field: each prompt template in
// these tests starts with the name of its field.
type fieldLLM struct {
	mu      sync.Mutex
	answers map[string]fieldAnswer
	prompts map[string]string
}

func (m *fieldLLM) Call(ctx context.Context, prompt string, options ...llms.CallOption) (string, error) {
	return "", errors.New("not used")
}

func (m *fieldLLM) GenerateContent(_ context.Context, messages []llms.MessageContent, _ ...llms.CallOption) (*llms.ContentResponse, error) {
	prompt := messages[0].Parts[0].(llms.TextContent).Text
	field := strings.SplitN(prompt, "|", 2)[0]
	m.mu.Lock()
	if m.prompts == nil {
		m.prompts = map[string]string{}
	}
	m.prompts[field] = prompt
	answer, ok := m.answers[field]
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("fieldLLM: no answer for %q", field)
	}
	if answer.err != nil {
		return nil, answer.err
	}
	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: answer.text, StopReason: answer.stopReason}}}, nil
}

// useFieldTemplates installs one-line prompt templates that start with the
// name of their field.
func useFieldTemplates(t *testing.T) {
	t.Helper()
	parse := func(field string) *template.Template {
		return template.Must(template.New(field).Funcs(promptFuncMap()).Parse(field + "|{{.Content}}"))
	}
	templateMutex.Lock()
	prev := []*template.Template{titleTemplate, tagTemplate, correspondentTemplate, documentTypeTemplate, createdDateTemplate, summaryTemplate}
	titleTemplate, tagTemplate, correspondentTemplate = parse("title"), parse("tags"), parse("correspondent")
	documentTypeTemplate, createdDateTemplate, summaryTemplate = parse("document_type"), parse("created_date"), parse("summary")
	templateMutex.Unlock()
	prevLimit := tokenLimit
	tokenLimit = 0
	t.Cleanup(func() {
		templateMutex.Lock()
		titleTemplate, tagTemplate, correspondentTemplate, documentTypeTemplate, createdDateTemplate, summaryTemplate = prev[0], prev[1], prev[2], prev[3], prev[4], prev[5]
		templateMutex.Unlock()
		tokenLimit = prevLimit
	})
}

func allFieldsRequest() GenerateSuggestionsRequest {
	return GenerateSuggestionsRequest{
		GenerateTitles: true, GenerateTags: true, GenerateCorrespondents: true,
		GenerateDocumentTypes: true, GenerateCreatedDate: true,
	}
}

func goodAnswers() map[string]fieldAnswer {
	return map[string]fieldAnswer{
		"title":         {text: "Fatura de energia - março 2026"},
		"tags":          {text: "contas, energia"},
		"correspondent": {text: "Companhia de Energia"},
		"document_type": {text: "Fatura"},
		"created_date":  {text: "2026-03-05"},
		"summary":       {text: "Resumo."},
	}
}

var testGenerationContext = suggestionGenerationContext{
	availableTagNames:           []string{"contas", "energia", "inbox"},
	availableCorrespondentNames: []string{"Companhia de Energia"},
	availableDocumentTypeNames:  []string{"Fatura", "Carta"},
}

func generateForTest(t *testing.T, answers map[string]fieldAnswer) (DocumentSuggestion, *fieldLLM, error) {
	t.Helper()
	useFieldTemplates(t)
	llm := &fieldLLM{answers: answers}
	app := &App{LLM: llm}
	doc := Document{ID: 7, Title: "scan_0007", Content: "texto do documento", Tags: []string{"inbox"}}
	suggestion, err := app.generateSingleDocumentSuggestion(context.Background(), allFieldsRequest(), doc, testGenerationContext, logrus.WithField("test", t.Name()))
	return suggestion, llm, err
}

// A field whose answer was cut off or declined gets no suggestion, the
// failure is reported, and the other fields are unaffected. Nothing of the
// failed answer is used.
func TestGenerateSuggestion_TruncatedOrRefusedFieldGetsNoSuggestion(t *testing.T) {
	cases := []struct {
		name   string
		answer fieldAnswer
		reason string
	}{
		{"provider reports truncation", fieldAnswer{err: fmt.Errorf("anthropic: %w", llmerrors.ErrTruncated)}, "cut off"},
		{"provider reports refusal", fieldAnswer{err: fmt.Errorf("anthropic: %w", llmerrors.ErrRefused)}, "declined"},
		{"stop reason max_tokens with partial text", fieldAnswer{text: "Fatura de ener", stopReason: "max_tokens"}, "cut off"},
		{"stop reason length with partial text", fieldAnswer{text: "Fatura de ener", stopReason: "length"}, "cut off"},
		{"stop reason refusal with text", fieldAnswer{text: "I can't help with that", stopReason: "refusal"}, "declined"},
	}
	for _, field := range []string{"title", "tags", "correspondent", "document_type", "created_date"} {
		for _, tc := range cases {
			t.Run(field+"/"+tc.name, func(t *testing.T) {
				answers := goodAnswers()
				answers[field] = tc.answer
				suggestion, _, err := generateForTest(t, answers)
				require.NoError(t, err)

				require.Len(t, suggestion.FailedFields, 1)
				assert.True(t, strings.HasPrefix(suggestion.FailedFields[0], field+": "), suggestion.FailedFields[0])
				assert.Contains(t, suggestion.FailedFields[0], tc.reason)

				want := DocumentSuggestion{
					SuggestedTitle:         "Fatura de energia - março 2026",
					SuggestedTags:          []string{"contas", "energia", "inbox"},
					SuggestedCorrespondent: "Companhia de Energia",
					SuggestedDocumentType:  "Fatura",
					SuggestedCreatedDate:   "2026-03-05",
				}
				switch field {
				case "title":
					want.SuggestedTitle = "scan_0007" // the title it has: no change
				case "tags":
					want.SuggestedTags = []string{"inbox"} // the tags it has
				case "correspondent":
					want.SuggestedCorrespondent = ""
				case "document_type":
					want.SuggestedDocumentType = ""
				case "created_date":
					want.SuggestedCreatedDate = ""
				}
				assert.Equal(t, want.SuggestedTitle, suggestion.SuggestedTitle)
				assert.ElementsMatch(t, want.SuggestedTags, suggestion.SuggestedTags)
				assert.Equal(t, want.SuggestedCorrespondent, suggestion.SuggestedCorrespondent)
				assert.Equal(t, want.SuggestedDocumentType, suggestion.SuggestedDocumentType)
				assert.Equal(t, want.SuggestedCreatedDate, suggestion.SuggestedCreatedDate)
			})
		}
	}
}

// Account and service failures say nothing about the document: they end its
// run and reach the caller in a form errors.Is still recognizes.
func TestGenerateSuggestion_AccountAndTransientErrorsPropagate(t *testing.T) {
	for _, sentinel := range []error{llmerrors.ErrAccount, llmerrors.ErrTransient} {
		for _, field := range []string{"title", "tags", "correspondent", "document_type", "created_date"} {
			t.Run(fmt.Sprintf("%v/%s", sentinel, field), func(t *testing.T) {
				answers := goodAnswers()
				answers[field] = fieldAnswer{err: fmt.Errorf("provider said: %w", sentinel)}
				suggestion, _, err := generateForTest(t, answers)
				require.Error(t, err)
				assert.ErrorIs(t, err, sentinel)
				assert.True(t, llmerrors.IsDocumentIndependent(err))
				assert.Equal(t, DocumentSuggestion{}, suggestion, "no partial suggestion for the document")
			})
		}
	}

	// The same through the entry point the background loop calls.
	useFieldTemplates(t)
	answers := goodAnswers()
	answers["tags"] = fieldAnswer{err: fmt.Errorf("429: %w", llmerrors.ErrTransient)}
	app := &App{LLM: &fieldLLM{answers: answers}, Client: newFakePaperless(t).client()}
	_, err := app.generateDocumentSuggestions(context.Background(), GenerateSuggestionsRequest{
		Documents: []Document{{ID: 7, Title: "t", Content: "c"}}, GenerateTitles: true, GenerateTags: true,
	}, logrus.WithField("test", t.Name()))
	require.Error(t, err)
	assert.ErrorIs(t, err, llmerrors.ErrTransient)

	// An error of no known class also ends the run: it is not turned into
	// a document with a missing field.
	answers = goodAnswers()
	answers["correspondent"] = fieldAnswer{err: errors.New("connection reset")}
	_, _, err = generateForTest(t, answers)
	require.Error(t, err)
}

// Text that says "I found none", in a word or a sentence, arriving as a
// normal answer never becomes metadata.
func TestGenerateSuggestion_RefusalTextIsNotStoredAsMetadata(t *testing.T) {
	refusals := []string{
		"I cannot determine the correspondent",
		"Não foi possível identificar o remetente deste documento.",
		"Desconhecido", "Não identificado", "Não informado", "Sem remetente", "N/A", "Unknown", "None", "-", "",
	}
	for _, refusal := range refusals {
		t.Run(refusal, func(t *testing.T) {
			answers := goodAnswers()
			answers["correspondent"] = fieldAnswer{text: refusal}
			answers["document_type"] = fieldAnswer{text: refusal}
			answers["created_date"] = fieldAnswer{text: refusal}
			suggestion, _, err := generateForTest(t, answers)
			require.NoError(t, err)
			assert.Empty(t, suggestion.SuggestedCorrespondent)
			assert.Empty(t, suggestion.SuggestedDocumentType)
			assert.Empty(t, suggestion.SuggestedCreatedDate)
			assert.Empty(t, suggestion.FailedFields, "having found none is an answer, not a failure")
			assert.Equal(t, "Fatura de energia - março 2026", suggestion.SuggestedTitle)
		})
	}

	t.Run("text that is not a value at all is reported", func(t *testing.T) {
		answers := goodAnswers()
		answers["title"] = fieldAnswer{text: "I'm sorry, but I can't help with that request."}
		answers["correspondent"] = fieldAnswer{text: "Companhia de Energia\n\nEscolhi este remetente porque aparece no cabeçalho."}
		answers["document_type"] = fieldAnswer{text: strings.Repeat("fatura de energia elétrica residencial ", 6)}
		suggestion, _, err := generateForTest(t, answers)
		require.NoError(t, err)
		assert.Equal(t, "scan_0007", suggestion.SuggestedTitle)
		assert.Empty(t, suggestion.SuggestedCorrespondent)
		assert.Empty(t, suggestion.SuggestedDocumentType)
		require.Len(t, suggestion.FailedFields, 3)
		for _, failed := range suggestion.FailedFields {
			assert.NotContains(t, failed, "sorry", "the report never quotes the answer")
			assert.NotContains(t, failed, "Escolhi")
		}
	})

	t.Run("a refusal is not created as a tag", func(t *testing.T) {
		settingsMutex.Lock()
		previous := settings.TagsAutoCreate
		settings.TagsAutoCreate = true
		settingsMutex.Unlock()
		t.Cleanup(func() {
			settingsMutex.Lock()
			settings.TagsAutoCreate = previous
			settingsMutex.Unlock()
		})
		for _, answer := range []string{"I cannot determine the tags", "Não foi possível identificar tags", "Nenhuma", "N/A", "Desculpe, não consigo ajudar"} {
			answers := goodAnswers()
			answers["tags"] = fieldAnswer{text: answer}
			suggestion, _, err := generateForTest(t, answers)
			require.NoError(t, err)
			assert.ElementsMatch(t, []string{"inbox"}, suggestion.SuggestedTags, answer)
		}
		answers := goodAnswers()
		answers["tags"] = fieldAnswer{text: "contas, Imposto de Renda"}
		suggestion, _, err := generateForTest(t, answers)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"contas", "Imposto de Renda", "inbox"}, suggestion.SuggestedTags, "a real new tag is still suggested")
	})
}

// A suggested name that already exists in another spelling comes back as the
// existing name, and of two existing entries that are the same name always
// as the same one.
func TestGenerateSuggestion_UsesTheExistingNameForTheSameName(t *testing.T) {
	useFieldTemplates(t)
	generationContext := suggestionGenerationContext{
		correspondentEntries: []NamedEntry{
			{ID: 9, Name: "ADM do Brasil Ltda.", DocumentCount: 2},
			{ID: 5, Name: "ADM do Brasil Ltda", DocumentCount: 11},
		},
		documentTypeEntries: []NamedEntry{{ID: 3, Name: "Nota Fiscal de Serviço", DocumentCount: 4}},
	}
	generationContext.availableCorrespondentNames = dedupeNamesByKey(generationContext.correspondentEntries)
	generationContext.availableDocumentTypeNames = dedupeNamesByKey(generationContext.documentTypeEntries)
	assert.Equal(t, []string{"ADM do Brasil Ltda"}, generationContext.availableCorrespondentNames, "the prompt lists one of the two")

	for _, answer := range []string{"ADM do Brasil Ltda.", "adm do brasil ltda", "ADM DO BRASIL LTDA", "ADM do Brasil, Ltda."} {
		llm := &fieldLLM{answers: map[string]fieldAnswer{
			"correspondent": {text: answer},
			"document_type": {text: "nota fiscal de servico"},
		}}
		app := &App{LLM: llm}
		suggestion, err := app.generateSingleDocumentSuggestion(context.Background(),
			GenerateSuggestionsRequest{GenerateCorrespondents: true, GenerateDocumentTypes: true},
			Document{ID: 1, Title: "t", Content: "c"}, generationContext, logrus.WithField("test", t.Name()))
		require.NoError(t, err)
		assert.Equal(t, "ADM do Brasil Ltda", suggestion.SuggestedCorrespondent, answer)
		assert.Equal(t, "Nota Fiscal de Serviço", suggestion.SuggestedDocumentType)
	}

	// A different company is not folded into it.
	llm := &fieldLLM{answers: map[string]fieldAnswer{"correspondent": {text: "ADM do Brasil S.A."}, "document_type": {text: "Nota Fiscal"}}}
	suggestion, err := (&App{LLM: llm}).generateSingleDocumentSuggestion(context.Background(),
		GenerateSuggestionsRequest{GenerateCorrespondents: true, GenerateDocumentTypes: true},
		Document{ID: 1, Title: "t", Content: "c"}, generationContext, logrus.WithField("test", t.Name()))
	require.NoError(t, err)
	assert.Equal(t, "ADM do Brasil S.A.", suggestion.SuggestedCorrespondent)
	assert.Equal(t, "Nota Fiscal", suggestion.SuggestedDocumentType)
}

// The blacklist is enforced on the answer, not only requested in the prompt.
func TestGetSuggestedCorrespondent_EnforcesBlacklist(t *testing.T) {
	useFieldTemplates(t)
	app := &App{LLM: &fieldLLM{answers: map[string]fieldAnswer{"correspondent": {text: "Blocked Corp."}}}}
	got, err := app.getSuggestedCorrespondent(context.Background(), "content", "title", nil, []string{" blocked corp ", ""}, nil)
	require.NoError(t, err)
	assert.Empty(t, got)

	got, err = app.getSuggestedCorrespondent(context.Background(), "content", "title", nil, []string{""}, nil)
	require.NoError(t, err)
	assert.Equal(t, "Blocked Corp.", got)
}

// Content cut to TOKEN_LIMIT is cut between characters and says that it was
// cut; content that fits is passed through untouched.
func TestFitContentIntoPrompt_TruncatesOnCharacterBoundariesAndSaysSo(t *testing.T) {
	prevLimit := tokenLimit
	t.Cleanup(func() { tokenLimit = prevLimit })
	tmpl := template.Must(template.New("t").Parse("Prompt.\n<content>\n{{.Content}}\n</content>"))

	// Portuguese text, an emoji, and letters written with combining accents
	// (two code points each) so that a cut can fall inside a character.
	sentence := "A declarac\u0327a\u0303o de ajuste anual não foi entregue à Receita Federal — atenção ao prazo 📄. "
	content := strings.Repeat(sentence, 200)

	for limit := 60; limit < 140; limit++ {
		tokenLimit = limit
		data := map[string]interface{}{}
		require.NoError(t, fitContentIntoPrompt(tmpl, data, content), "limit %d", limit)
		fitted := data["Content"].(string)

		assert.Equal(t, true, data["ContentTruncated"])
		require.True(t, utf8.ValidString(fitted), "limit %d: invalid UTF-8", limit)
		require.True(t, strings.HasSuffix(fitted, contentTruncationNotice), "limit %d: the cut is not announced", limit)
		kept := strings.TrimSuffix(fitted, contentTruncationNotice)
		require.True(t, strings.HasPrefix(content, kept))
		require.NotEmpty(t, kept)
		next, _ := utf8.DecodeRuneInString(content[len(kept):])
		assert.NotContains(t, []rune{'\u0327', '\u0303'}, next, "limit %d: cut between a letter and its accent", limit)

		prompt, err := renderPrompt(tmpl, data)
		require.NoError(t, err)
		tokens, err := getTokenCount(prompt)
		require.NoError(t, err)
		assert.LessOrEqual(t, tokens, limit, "the prompt with the notice still fits")
		assert.Contains(t, prompt, "shortened here")
	}

	tokenLimit = 100000
	data := map[string]interface{}{}
	require.NoError(t, fitContentIntoPrompt(tmpl, data, content))
	assert.Equal(t, content, data["Content"])
	assert.Equal(t, false, data["ContentTruncated"])

	tokenLimit = 0 // no limit
	data = map[string]interface{}{}
	require.NoError(t, fitContentIntoPrompt(tmpl, data, content))
	assert.Equal(t, content, data["Content"])

	// A limit the prompt alone uses up is an error, not a prompt without
	// the document.
	tokenLimit = 14
	err := fitContentIntoPrompt(tmpl, map[string]interface{}{}, content)
	require.Error(t, err)
}

// Wherever the cut falls, a letter is never separated from its accent.
func TestTruncateContentWithNotice_NeverSplitsALetterFromItsAccent(t *testing.T) {
	prevLimit := tokenLimit
	tokenLimit = 1000 // any limit: availableTokens is passed directly
	t.Cleanup(func() { tokenLimit = prevLimit })

	accented := strings.Repeat("a\u0303", 4000) // every letter carries a combining tilde
	for _, prefix := range []string{"", "x", "xy", "xyz"} {
		content := prefix + accented
		for available := 30; available < 60; available++ {
			fitted, truncated, err := truncateContentWithNotice(content, available)
			require.NoError(t, err)
			require.True(t, truncated)
			kept := strings.TrimPrefix(strings.TrimSuffix(fitted, contentTruncationNotice), prefix)
			require.NotEmpty(t, kept)
			assert.Zero(t, utf8.RuneCountInString(kept)%2, "prefix %q, %d tokens: the text ends with a letter whose accent was cut off", prefix, available)
			assert.True(t, strings.HasSuffix(kept, "\u0303"))
		}
	}
}

func TestTrimToCharacterBoundary(t *testing.T) {
	content := "ac\u0327a\u0303o fim"
	assert.Equal(t, "a", trimToCharacterBoundary("ac", content), "the accent of c is past the cut: c goes too")
	assert.Equal(t, "ac\u0327", trimToCharacterBoundary("ac\u0327a", content))
	assert.Equal(t, "ac\u0327a\u0303", trimToCharacterBoundary("ac\u0327a\u0303", content))
	assert.Equal(t, content, trimToCharacterBoundary(content, content))
	assert.Equal(t, "", trimToCharacterBoundary("", content))
}

func TestLLMAnswer(t *testing.T) {
	_, err := llmAnswer(nil)
	assert.Error(t, err)
	_, err = llmAnswer(&llms.ContentResponse{})
	assert.Error(t, err)

	text, err := llmAnswer(&llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: "ok", StopReason: "end_turn"}}})
	require.NoError(t, err)
	assert.Equal(t, "ok", text)
	text, err = llmAnswer(&llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: "", StopReason: "stop"}}})
	require.NoError(t, err)
	assert.Empty(t, text)

	_, err = llmAnswer(&llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: "partial", StopReason: "max_tokens"}}})
	assert.ErrorIs(t, err, llmerrors.ErrTruncated)
	_, err = llmAnswer(&llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: "no", StopReason: "refusal"}}})
	assert.ErrorIs(t, err, llmerrors.ErrRefused)
}
