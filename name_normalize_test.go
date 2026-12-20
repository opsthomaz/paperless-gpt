package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeNameKey_SameName(t *testing.T) {
	groups := [][]string{
		// The duplicate pattern found in production.
		{"ADM do Brasil Ltda", "ADM do Brasil Ltda.", "adm do brasil ltda", "ADM  do Brasil  Ltda", " ADM do Brasil LTDA. "},
		{"São Paulo Transporte S.A.", "Sao Paulo Transporte SA", "SÃO PAULO TRANSPORTE S/A", "São Paulo Transporte S.A"},
		{"Prefeitura Municipal de Florianópolis", "Prefeitura Municipal de Florianopolis", "prefeitura municipal de florianópolis"},
		{"Receita Federal – Declaração", "Receita Federal - Declaracao", "Receita Federal Declaração"},
		{"D'Ávila Advogados", "D’Avila Advogados", "DAvila Advogados"},
		{"Nota Fiscal de Serviço", "Nota fiscal de serviço", "NOTA FISCAL DE SERVICO"},
		{"2º Tabelionato de Notas", "2o Tabelionato de Notas"},
		{"Johnson & Johnson", "Johnson&Johnson", "JOHNSON  &  JOHNSON"},
		{"Straße GmbH", "STRASSE GMBH"},
	}
	for _, group := range groups {
		want := NormalizeNameKey(group[0])
		require.NotEmpty(t, want, group[0])
		for _, name := range group[1:] {
			assert.Equal(t, want, NormalizeNameKey(name), "%q should be the same name as %q", name, group[0])
		}
	}
}

func TestNormalizeNameKey_DifferentNames(t *testing.T) {
	pairs := [][2]string{
		// Company suffixes are real words: never merged, never stripped.
		{"ADM do Brasil Ltda", "ADM do Brasil S.A."},
		{"ADM do Brasil Ltda", "ADM do Brasil"},
		{"Banco do Brasil", "Banco Brasil"},
		{"Banco Itaú", "Banco Itaú Unibanco"},
		{"Nota Fiscal", "Nota Fiscal de Serviço"},
		{"Contrato", "Contratos"},
		{"C&A", "CA"},
		{"Johnson & Johnson", "Johnson Johnson"},
		{"Canal+", "Canal"},
		{"Casa Nova", "Casanova"},
		{"Fatura 2025", "Fatura 2026"},
	}
	for _, pair := range pairs {
		assert.NotEqual(t, NormalizeNameKey(pair[0]), NormalizeNameKey(pair[1]), "%q and %q are different names", pair[0], pair[1])
	}
}

func TestNormalizeNameKey_Values(t *testing.T) {
	assert.Equal(t, "adm do brasil ltda", NormalizeNameKey("ADM do Brasil Ltda."))
	assert.Equal(t, "sao joao", NormalizeNameKey("  São   João "))
	assert.Equal(t, "", NormalizeNameKey(" - "))
	assert.Equal(t, "", NormalizeNameKey("..."))
	assert.Equal(t, "c & a", NormalizeNameKey("C&A"))
}

func TestLookupEntity(t *testing.T) {
	entries := []NamedEntry{
		{ID: 9, Name: "ADM do Brasil Ltda.", DocumentCount: 2},
		{ID: 5, Name: "ADM do Brasil Ltda", DocumentCount: 11},
		{ID: 12, Name: "ADM do Brasil S.A.", DocumentCount: 40},
		{ID: 3, Name: "Receita Federal", DocumentCount: -1},
		{ID: 2, Name: "RECEITA FEDERAL", DocumentCount: -1},
	}

	got, ok := lookupEntity("Correspondent", entries, "adm do brasil ltda")
	require.True(t, ok)
	assert.Equal(t, 5, got.ID, "the entry with the most documents wins")

	got, ok = lookupEntity("Correspondent", entries, "ADM do Brasil Ltda.")
	require.True(t, ok)
	assert.Equal(t, 9, got.ID, "a name that exists exactly as given is used as given")

	got, ok = lookupEntity("Correspondent", entries, "ADM do Brasil SA")
	require.True(t, ok)
	assert.Equal(t, 12, got.ID, "S.A. is not Ltda, whatever its document count")

	got, ok = lookupEntity("Correspondent", entries, "receita federal")
	require.True(t, ok)
	assert.Equal(t, 2, got.ID, "without document counts the lowest id wins")

	_, ok = lookupEntity("Correspondent", entries, "ADM do Brasil")
	assert.False(t, ok, "a name missing a word is a different name")
	_, ok = lookupEntity("Correspondent", entries, "-")
	assert.False(t, ok)
}

func TestCanonicalEntryIgnoresExactSpelling(t *testing.T) {
	entries := []NamedEntry{
		{ID: 9, Name: "ADM do Brasil Ltda.", DocumentCount: 2},
		{ID: 5, Name: "ADM do Brasil Ltda", DocumentCount: 11},
	}
	got, ok := canonicalEntry(entries, "ADM do Brasil Ltda.")
	require.True(t, ok)
	assert.Equal(t, "ADM do Brasil Ltda", got.Name, "a suggestion always lands on the same one of two duplicates")
}

func TestPreferredEntryIsDeterministic(t *testing.T) {
	a := []NamedEntry{{ID: 7, Name: "x", DocumentCount: 3}, {ID: 4, Name: "X", DocumentCount: 3}, {ID: 9, Name: "X.", DocumentCount: 1}}
	b := []NamedEntry{a[2], a[1], a[0]}
	assert.Equal(t, 4, preferredEntry(a).ID)
	assert.Equal(t, 4, preferredEntry(b).ID)
}

func TestDedupeNamesByKey(t *testing.T) {
	names := dedupeNamesByKey([]NamedEntry{
		{ID: 9, Name: "ADM do Brasil Ltda.", DocumentCount: 2},
		{ID: 5, Name: "ADM do Brasil Ltda", DocumentCount: 11},
		{ID: 1, Name: "Zeta", DocumentCount: 0},
		{ID: 2, Name: "---", DocumentCount: 0},
	})
	assert.Equal(t, []string{"---", "ADM do Brasil Ltda", "Zeta"}, names)
}

func TestCleanEntityName(t *testing.T) {
	usable := map[string]string{
		"ADM do Brasil Ltda.":         "ADM do Brasil Ltda.",
		" \"Receita Federal\" ":       "Receita Federal",
		"**Banco do Brasil S.A.**":    "Banco do Brasil S.A.",
		"Nota Fiscal de Serviço.":     "Nota Fiscal de Serviço",
		"Fatura de energia elétrica.": "Fatura de energia elétrica",
		"Cia.":                        "Cia.",
		"Tribunal Regional do Trabalho da 2ª Região - São Paulo": "Tribunal Regional do Trabalho da 2ª Região - São Paulo",
		"Unknown GmbH":            "Unknown GmbH",
		"Yahoo!":                  "Yahoo!",
		"Não Me Toque Prefeitura": "Não Me Toque Prefeitura",
	}
	for raw, want := range usable {
		name, verdict, reason := cleanEntityName(raw)
		assert.Equal(t, answerUsable, verdict, "%q: %s", raw, reason)
		assert.Equal(t, want, name, raw)
	}

	noMatch := []string{
		"", "  ", "-", "—", "?", "\"\"", "Unknown", "unknown.", "UNKNOWN", "None", "N/A", "n.a.", "null",
		"Desconhecido", "desconhecida", "Não identificado", "Nao identificado", "NÃO INFORMADO",
		"Não informado.", "Sem remetente", "Sem correspondente", "Não se aplica", "Nenhum", "N/D",
		"Unbekannt", "No correspondent", "Not specified", "Indefinido",
		"I cannot determine the correspondent",
		"I'm sorry, but I can't identify the sender of this document.",
		"Não foi possível identificar o remetente",
		"Não foi possível identificar o remetente deste documento.",
		"Não é possível determinar o tipo de documento",
		"Desculpe, não consigo identificar o correspondente.",
		"O documento não menciona o remetente",
		"There is no correspondent in this document",
		"Based on the content, the correspondent is ACME",
		"O remetente é a Receita Federal",
		"Unknown\n\nThe document does not name a sender.",
	}
	for _, raw := range noMatch {
		name, verdict, _ := cleanEntityName(raw)
		assert.Equal(t, answerNoMatch, verdict, "%q", raw)
		assert.Empty(t, name, raw)
	}

	invalid := []string{
		"Invoice\n\nI chose Invoice because the document lists amounts due.",
		"ACME\nGlobex",
		"Remetente:",
		"Qual é o remetente?",
		"Um dois três quatro cinco seis sete oito nove dez onze doze treze catorze quinze",
		string(make([]rune, 0)) + repeatString("abcdefghij ", 12) + "x",
	}
	for _, raw := range invalid {
		name, verdict, reason := cleanEntityName(raw)
		assert.Equal(t, answerInvalid, verdict, "%q", raw)
		assert.Empty(t, name, raw)
		assert.NotEmpty(t, reason)
		assert.NotContains(t, reason, "ACME", "the reason never quotes the answer")
	}
}

func repeatString(s string, n int) string {
	out := ""
	for i := 0; i < n; i++ {
		out += s
	}
	return out
}

func TestCleanSuggestedTitle(t *testing.T) {
	usable := map[string]string{
		"\"Fatura de energia - março 2026\"":                     "Fatura de energia - março 2026",
		"Não foi possível entregar a encomenda - Aviso Correios": "Não foi possível entregar a encomenda - Aviso Correios",
		"Contrato de locação":                                    "Contrato de locação",
		"Unknown Pleasures - recibo":                             "Unknown Pleasures - recibo",
	}
	for raw, want := range usable {
		title, verdict, reason := cleanSuggestedTitle(raw)
		assert.Equal(t, answerUsable, verdict, "%q: %s", raw, reason)
		assert.Equal(t, want, title)
	}

	for _, raw := range []string{"", "  ", "\"\"", "Unknown", "N/A", "Desconhecido"} {
		title, verdict, _ := cleanSuggestedTitle(raw)
		assert.Equal(t, answerNoMatch, verdict, "%q", raw)
		assert.Empty(t, title)
	}

	invalid := []string{
		"I cannot determine a title for this document.",
		"I'm sorry, but I can't help with that.",
		"Desculpe, mas não posso ajudar com isso.",
		"Não foi possível determinar um título para este documento.",
		"Não consigo gerar um título porque o conteúdo está vazio",
		"Here is a suitable title: Fatura",
		"The title is: Fatura de energia",
		"Fatura de energia\n\nEscolhi este título porque o documento é uma fatura.",
		repeatString("palavra ", 30),
	}
	for _, raw := range invalid {
		title, verdict, reason := cleanSuggestedTitle(raw)
		assert.Equal(t, answerInvalid, verdict, "%q", raw)
		assert.Empty(t, title)
		assert.NotEmpty(t, reason)
	}
}
