package main

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// NormalizeNameKey returns the key under which two correspondent or document
// type names are the same name. Names with the same key differ only in
// capitals, accents, punctuation or spacing:
//
//	"ADM do Brasil Ltda." == "ADM do Brasil Ltda" == "adm  do brasil ltda"
//	"São Paulo" == "Sao Paulo", "S.A." == "S/A" == "SA"
//
// Nothing else is removed. Company suffixes are words like any other, so
// "ADM do Brasil Ltda" and "ADM do Brasil S.A." have different keys, and so
// do "ADM do Brasil" and "ADM do Brasil Ltda". "&" and "+" stand for a word
// and are kept as one ("C&A" is not "CA").
//
// The function is pure and has no configuration, so a clean-up of names that
// already exist in paperless-ngx can use the same rule.
func NormalizeNameKey(name string) string {
	folded := cases.Fold().String(norm.NFKD.String(name))

	var b strings.Builder
	pendingSpace := false
	write := func(r rune) {
		if pendingSpace && b.Len() > 0 {
			b.WriteByte(' ')
		}
		pendingSpace = false
		b.WriteRune(r)
	}
	for _, r := range folded {
		switch {
		case unicode.Is(unicode.Mn, r):
			// A combining accent left over from the decomposition.
		case unicode.IsLetter(r) || unicode.IsNumber(r):
			write(r)
		case unicode.IsSpace(r):
			pendingSpace = true
		case r == '&' || r == '+':
			pendingSpace = true
			write(r)
			pendingSpace = true
		default:
			// Punctuation and symbols are dropped without leaving a space,
			// which is what makes "S.A." and "SA" the same.
		}
	}
	return b.String()
}

// NamedEntry is a correspondent or document type as paperless-ngx lists it.
// DocumentCount is -1 when the count is not known.
type NamedEntry struct {
	ID            int
	Name          string
	DocumentCount int
}

// namedEntriesFromMap turns a name→id map into entries without counts.
func namedEntriesFromMap(byName map[string]int) []NamedEntry {
	entries := make([]NamedEntry, 0, len(byName))
	for name, id := range byName {
		entries = append(entries, NamedEntry{ID: id, Name: name, DocumentCount: -1})
	}
	sortNamedEntries(entries)
	return entries
}

func sortNamedEntries(entries []NamedEntry) {
	slices.SortFunc(entries, func(a, b NamedEntry) int { return a.ID - b.ID })
}

// preferredEntry picks one of several entries that share a normalized key:
// the one with the most documents, and among equals (or when the counts are
// not known) the lowest id, which is the one created first.
func preferredEntry(candidates []NamedEntry) NamedEntry {
	best := candidates[0]
	for _, candidate := range candidates[1:] {
		switch {
		case candidate.DocumentCount > best.DocumentCount:
			best = candidate
		case candidate.DocumentCount == best.DocumentCount && candidate.ID < best.ID:
			best = candidate
		}
	}
	return best
}

// matchingEntries returns the entries whose normalized key equals that of
// name. A name without any letter or digit matches nothing.
func matchingEntries(entries []NamedEntry, name string) []NamedEntry {
	key := NormalizeNameKey(name)
	if key == "" {
		return nil
	}
	var matches []NamedEntry
	for _, entry := range entries {
		if NormalizeNameKey(entry.Name) == key {
			matches = append(matches, entry)
		}
	}
	return matches
}

// canonicalEntry returns the existing entry a suggested name stands for: the
// preferred one among all entries with the same normalized key. It is used
// when a suggestion is generated, so that the model's choice between
// "ADM do Brasil Ltda" and "ADM do Brasil Ltda." never decides which one a
// document ends up with.
func canonicalEntry(entries []NamedEntry, name string) (NamedEntry, bool) {
	matches := matchingEntries(entries, name)
	if len(matches) == 0 {
		return NamedEntry{}, false
	}
	return preferredEntry(matches), true
}

// lookupEntity resolves a correspondent or document type name when an update
// is written. A name that exists exactly as given is used as given: that is
// either a canonical name from suggestion generation or an explicit choice
// made in the review screen. Otherwise the preferred entry with the same
// normalized key is used, so no second entry is created that differs from an
// existing one only by punctuation, accents, capitals or spacing.
func lookupEntity(kind string, entries []NamedEntry, name string) (NamedEntry, bool) {
	name = strings.TrimSpace(name)
	for _, entry := range entries {
		if entry.Name == name {
			return entry, true
		}
	}
	matches := matchingEntries(entries, name)
	if len(matches) == 0 {
		return NamedEntry{}, false
	}
	chosen := preferredEntry(matches)
	if len(matches) > 1 {
		log.Warnf("%s %q matches %d entries in paperless-ngx that differ only by capitals, accents or punctuation; using %q (id %d). Merge the duplicates to make this unambiguous.",
			kind, name, len(matches), chosen.Name, chosen.ID)
	}
	return chosen, true
}

// dedupeNamesByKey reduces a list of existing names to one name per
// normalized key (the preferred entry), sorted by name. It keeps duplicates
// that already exist in paperless-ngx out of the prompt.
func dedupeNamesByKey(entries []NamedEntry) []string {
	groups := make(map[string][]NamedEntry)
	var order []string
	for _, entry := range entries {
		key := NormalizeNameKey(entry.Name)
		if key == "" {
			key = "\x00" + entry.Name
		}
		if _, seen := groups[key]; !seen {
			order = append(order, key)
		}
		groups[key] = append(groups[key], entry)
	}
	names := make([]string, 0, len(order))
	for _, key := range order {
		names = append(names, preferredEntry(groups[key]).Name)
	}
	slices.Sort(names)
	return names
}

// answerVerdict says what an LLM answer for a single-value field is.
type answerVerdict int

const (
	// answerUsable: the cleaned value can be used.
	answerUsable answerVerdict = iota
	// answerNoMatch: the model said, in a word or a sentence, that it found
	// nothing. The field gets no suggestion; this is not a failure.
	answerNoMatch
	// answerInvalid: the text is not a value for this field (several lines,
	// a paragraph, a question). The field gets no suggestion and the document
	// is reported as needing review.
	answerInvalid
)

const (
	// maxEntityNameLength is the longest correspondent or document type name
	// paperless-ngx accepts, in characters.
	maxEntityNameLength = 128
	// maxEntityNameWords bounds a name; longer text is a sentence.
	maxEntityNameWords = 14
	// maxSuggestedTitleLength is how long an answer may be and still be read
	// as a title. Titles are cut to maxTitleLength when written; text far
	// beyond that is an explanation, not a title.
	maxSuggestedTitleLength = 200
)

// noMatchKeys are the normalized forms of answers that mean "I found none".
// They must never become a correspondent or document type.
var noMatchKeys = map[string]bool{}

func init() {
	for _, word := range []string{
		// English
		"unknown", "unkown", "none", "n/a", "n.a.", "na", "null", "nil", "undefined", "empty", "blank",
		"not available", "not applicable", "not found", "not specified", "not identified", "not provided",
		"not known", "not stated", "unspecified", "unidentified", "undetermined", "no correspondent",
		"no sender", "no document type", "no type", "no match", "no date", "tbd", "empty string",
		"unknown correspondent", "unknown sender", "unknown document type", "unknown type",
		// Portuguese
		"desconhecido", "desconhecida", "não identificado", "não identificada", "não informado",
		"não informada", "não especificado", "não especificada", "não disponível", "não encontrado",
		"não encontrada", "não aplicável", "não se aplica", "não consta", "não determinado",
		"não definido", "não há", "sem remetente", "sem correspondente", "sem informação",
		"sem identificação", "sem tipo", "sem tipo de documento", "sem data", "nenhum", "nenhuma",
		"indefinido", "indefinida", "indeterminado", "indeterminada", "ignorado", "n/d", "n/i", "s/i",
		"remetente desconhecido", "correspondente desconhecido", "tipo desconhecido", "vazio",
		// German, Spanish, French
		"unbekannt", "keine", "keiner", "kein korrespondent", "nicht bekannt", "desconocido",
		"desconocida", "ninguno", "ninguna", "inconnu", "inconnue", "aucun", "aucune",
	} {
		noMatchKeys[NormalizeNameKey(word)] = true
	}
}

// normalizedPhrases prepares phrases for matching on word boundaries against
// " " + NormalizeNameKey(text) + " ".
func normalizedPhrases(phrases ...string) []string {
	keys := make([]string, 0, len(phrases))
	for _, phrase := range phrases {
		keys = append(keys, " "+NormalizeNameKey(phrase)+" ")
	}
	return keys
}

// refusalPhrases are fragments of sentences in which a model says it cannot
// answer. No name of a correspondent or document type contains them.
var refusalPhrases = normalizedPhrases(
	// English
	"i cannot", "i can't", "i can not", "i could not", "i couldn't", "i am unable", "i'm unable",
	"i am not able", "i'm not able", "i am sorry", "i'm sorry", "i apologize", "i apologise", "sorry",
	"i don't", "i do not", "i won't", "i will not", "unable to", "cannot determine", "can't determine",
	"could not determine", "cannot be determined", "could not be determined", "cannot identify",
	"could not identify", "cannot be identified", "not possible to", "impossible to",
	"does not contain", "doesn't contain", "does not mention", "does not specify", "no clear",
	"not enough information", "insufficient information", "no information", "as an ai",
	// Portuguese
	"não foi possível", "não é possível", "não consigo", "não consegui", "não posso", "não pude",
	"não tenho como", "impossível determinar", "impossível identificar", "não há informação",
	"não há informações", "não há nenhum", "não há nenhuma", "não contém", "não menciona",
	"não especifica", "não identifiquei", "não encontrei", "desculpe", "lamento", "sinto muito",
	"peço desculpa", "informação insuficiente", "informações insuficientes",
	"sem informações suficientes",
	// German, Spanish, French
	"ich kann", "es ist nicht möglich", "tut mir leid", "no es posible", "no puedo", "lo siento",
	"je ne peux", "il n'est pas possible", "désolé",
)

// preamblePhrases open an explanation where a bare value was asked for.
// They only count at the start of the answer.
var preamblePhrases = normalizedPhrases(
	"based on", "here is", "here's", "the correspondent is", "the sender is", "the document type is",
	"the title is", "the date is", "there is no", "there are no", "the document does not",
	"the document doesn't", "this document", "the document is", "okay", "sure",
	"com base", "aqui está", "segue o", "segue a", "o remetente é", "o correspondente é",
	"o tipo de documento é", "o título é", "a data é", "o documento não", "o texto não", "não há",
	"este documento", "o documento é", "claro",
)

// apologyPhrases open a refusal whatever follows.
var apologyPhrases = normalizedPhrases(
	"i am sorry", "i'm sorry", "sorry", "i apologize", "i apologise", "as an ai",
	"desculpe", "lamento", "sinto muito", "peço desculpa", "tut mir leid", "lo siento", "désolé",
)

// titleRefusalSubjects are what a refusal to write a title talks about. A
// real title can start with "Não foi possível" (a failed-delivery notice),
// so for titles a refusal phrase only counts together with one of these.
var titleRefusalSubjects = normalizedPhrases(
	"title", "document", "content", "text", "determine", "identify", "generate", "provide",
	"suggest", "help", "assist", "information",
	"título", "documento", "conteúdo", "texto", "determinar", "identificar", "gerar", "fornecer",
	"sugerir", "ajudar", "informação", "informações",
)

func containsPhrase(key string, phrases []string) bool {
	for _, phrase := range phrases {
		if strings.Contains(key, phrase) {
			return true
		}
	}
	return false
}

func startsWithPhrase(key string, phrases []string) bool {
	for _, phrase := range phrases {
		if strings.HasPrefix(key, phrase) {
			return true
		}
	}
	return false
}

// looksLikeRefusal reports whether text, given where a name was asked for,
// reads as a model declining or explaining instead of answering.
func looksLikeRefusal(text string) bool {
	key := " " + NormalizeNameKey(text) + " "
	return containsPhrase(key, refusalPhrases) || startsWithPhrase(key, preamblePhrases)
}

// looksLikeTitleRefusal is the narrower check for titles, which are free
// text: an apology or an explanation at the start, or a refusal phrase at
// the start that talks about the title or the document.
func looksLikeTitleRefusal(text string) bool {
	key := " " + NormalizeNameKey(text) + " "
	if startsWithPhrase(key, apologyPhrases) {
		return true
	}
	for _, phrase := range []string{"the title is", "o título é", "here is", "here's", "aqui está", "based on", "com base"} {
		if strings.HasPrefix(key, " "+NormalizeNameKey(phrase)+" ") {
			return true
		}
	}
	return startsWithPhrase(key, refusalPhrases) && containsPhrase(key, titleRefusalSubjects)
}

// isNoMatchAnswer reports whether text is one of the words for "none".
func isNoMatchAnswer(text string) bool {
	key := NormalizeNameKey(text)
	return key == "" || noMatchKeys[key]
}

// unwrapAnswer removes the decoration models put around a one-line answer:
// surrounding whitespace, quotes, backticks and markdown emphasis.
func unwrapAnswer(raw string) string {
	text := strings.TrimSpace(raw)
	for {
		trimmed := strings.TrimSpace(strings.Trim(text, "\"'`*_"))
		for _, pair := range [][2]string{{"“", "”"}, {"«", "»"}, {"‘", "’"}, {"„", "“"}} {
			if strings.HasPrefix(trimmed, pair[0]) && strings.HasSuffix(trimmed, pair[1]) && len(trimmed) >= len(pair[0])+len(pair[1]) {
				trimmed = strings.TrimSpace(trimmed[len(pair[0]) : len(trimmed)-len(pair[1])])
			}
		}
		if trimmed == text {
			return text
		}
		text = trimmed
	}
}

// isAbbreviationToken reports whether a name's last word, which ends in a
// dot, is an abbreviation ("Ltda.", "S.A.", "Cia.", "Jr.") and not the last
// word of a sentence.
func isAbbreviationToken(token string) bool {
	body := strings.TrimSuffix(token, ".")
	if strings.Contains(body, ".") {
		return true
	}
	letters := utf8.RuneCountInString(body)
	return letters > 0 && letters <= 5
}

// cleanEntityName validates an LLM answer that is meant to be the name of a
// correspondent or a document type. It returns the name to use and what the
// answer was. reason is a short description for the log and never contains
// the answer itself, which may be document text.
func cleanEntityName(raw string) (name string, verdict answerVerdict, reason string) {
	text := unwrapAnswer(raw)
	if text == "" {
		return "", answerNoMatch, "empty answer"
	}
	if strings.ContainsAny(text, "\n\r") {
		// "Unknown\n\nI could not find a sender ..." is still a no-match.
		firstLine := strings.TrimSpace(strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' })[0])
		if isNoMatchAnswer(unwrapAnswer(firstLine)) || looksLikeRefusal(text) {
			return "", answerNoMatch, "the model answered that it found none"
		}
		return "", answerInvalid, "answer has more than one line"
	}
	if isNoMatchAnswer(text) {
		return "", answerNoMatch, "the model answered that it found none"
	}
	if looksLikeRefusal(text) {
		return "", answerNoMatch, "the model answered with a sentence saying it found none"
	}
	if last, _ := utf8.DecodeLastRuneInString(text); strings.ContainsRune("?:;,", last) || strings.HasSuffix(text, "...") || strings.HasSuffix(text, "…") {
		return "", answerInvalid, "answer ends like a sentence, not a name"
	}
	if strings.HasSuffix(text, ".") {
		words := strings.Fields(text)
		if !isAbbreviationToken(words[len(words)-1]) {
			text = strings.TrimSpace(strings.TrimRight(text, "."))
		}
	}
	if words := len(strings.Fields(text)); words > maxEntityNameWords {
		return "", answerInvalid, "answer is a sentence, not a name"
	}
	if utf8.RuneCountInString(text) > maxEntityNameLength {
		return "", answerInvalid, "answer is longer than a name can be"
	}
	if isNoMatchAnswer(text) {
		return "", answerNoMatch, "the model answered that it found none"
	}
	return text, answerUsable, ""
}

// cleanSuggestedTitle validates an LLM answer that is meant to be a document
// title: one line, of a plausible length, and not a refusal. Text that is not
// a title is invalid: every document has a title to find, so that is a
// failure and not a "none".
func cleanSuggestedTitle(raw string) (title string, verdict answerVerdict, reason string) {
	text := unwrapAnswer(raw)
	if isNoMatchAnswer(text) {
		// An empty answer or a bare "Unknown" is the model having no title
		// to offer. The document keeps the title it has.
		return "", answerNoMatch, "the model offered no title"
	}
	if strings.ContainsAny(text, "\n\r") {
		return "", answerInvalid, "answer has more than one line"
	}
	if utf8.RuneCountInString(text) > maxSuggestedTitleLength {
		return "", answerInvalid, "answer is too long to be a title"
	}
	if looksLikeTitleRefusal(text) {
		return "", answerInvalid, "the model answered that it could not produce a title"
	}
	return text, answerUsable, ""
}
