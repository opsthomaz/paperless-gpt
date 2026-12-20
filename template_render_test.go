package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func parsePromptForTest(t *testing.T, text string) *template.Template {
	t.Helper()
	tmpl, err := template.New("test").Funcs(promptFuncMap()).Parse(text)
	require.NoError(t, err)
	return tmpl
}

// allocatedDuring reports how many bytes fn allocated.
func allocatedDuring(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// Templates that try to build gigabytes, spin forever or recurse without end
// are stopped with errPromptRenderLimit, quickly and without the allocation.
func TestRenderPrompt_StopsTemplateBombs(t *testing.T) {
	bombs := map[string]string{
		"repeat":                `{{ repeat 2000000000 "A" }}`,
		"repeat via pipeline":   `{{ "AAAAAAAAAAAAAAAA" | repeat 500000000 }}`,
		"doubling with print":   `{{ $x := "aaaaaaaaaaaaaaaa" }}{{ range until 60 }}{{ $x = print $x $x }}{{ end }}{{ $x }}`,
		"doubling with cat":     `{{ $x := "aaaaaaaaaaaaaaaa" }}{{ range until 60 }}{{ $x = cat $x $x }}{{ end }}`,
		"doubling a list":       `{{ $l := list "a" "b" }}{{ range until 60 }}{{ $l = concat $l $l }}{{ end }}`,
		"join of shared string": `{{ $s := repeat 1000000 "a" }}{{ $l := list $s $s $s $s $s $s $s $s }}{{ range until 3 }}{{ $l = concat $l $l $l $l }}{{ end }}{{ join "," $l }}`,
		"empty nested loops":    `{{ $l := until 1000 }}{{ range $l }}{{ range $l }}{{ range $l }}{{ end }}{{ end }}{{ end }}`,
		"recursion":             `{{ define "a" }}{{ template "a" }}{{ template "a" }}{{ end }}{{ template "a" }}`,
		"deep recursion":        `{{ define "a" }}x{{ template "a" }}{{ end }}{{ template "a" }}`,
		"output":                `{{ range until 100000 }}{{ $.Content }}{{ end }}`,
		"printf width":          `{{ printf "%999999999d" 1 }}`,
		"printf star width":     `{{ printf "%*d" 999999999 1 }}`,
		"until":                 `{{ until 2000000000 }}`,
		"untilStep":             `{{ untilStep 0 2000000000 1 }}`,
		"seq":                   `{{ seq 1 2000000000 }}`,
		"indent":                `{{ indent 2000000000 "a" }}`,
		"nindent":               `{{ nindent 2000000000 "a" }}`,
		"replace":               `{{ $s := repeat 1000000 "a" }}{{ replace "a" $s $s }}`,
		"replace empty":         `{{ $s := repeat 1000000 "a" }}{{ replace "" $s $s }}`,
		"regexReplaceAll":       `{{ $s := repeat 1000000 "a" }}{{ regexReplaceAll "a" $s $s }}`,
		"regexReplaceAll group": `{{ $s := repeat 100000 "a" }}{{ regexReplaceAll "(a+)" $s "$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1$1" }}`,
		"wrapWith":              `{{ wrapWith 1 (repeat 100000 "s") (repeat 100000 "a ") }}`,
	}
	data := map[string]interface{}{"Content": strings.Repeat("x", 1024)}
	for name, text := range bombs {
		t.Run(name, func(t *testing.T) {
			tmpl := parsePromptForTest(t, text)
			var err error
			start := time.Now()
			allocated := allocatedDuring(func() { _, err = renderPrompt(tmpl, data) })
			require.Error(t, err)
			assert.ErrorIs(t, err, errPromptRenderLimit)
			assert.Less(t, time.Since(start), maxPromptRenderTime+5*time.Second)
			assert.Less(t, allocated, uint64(400<<20), "the bomb must not get to allocate what it asked for")
		})
	}
}

// The functions are bounded in the function map itself, so a template that
// is executed without renderPrompt cannot build gigabytes either.
func TestPromptFuncMap_BoundsFunctionsWithoutRenderPrompt(t *testing.T) {
	for _, text := range []string{
		`{{ repeat 2000000000 "A" }}`,
		`{{ until 2000000000 }}`,
		`{{ seq 1 2000000000 }}`,
		`{{ printf "%999999999d" 1 }}`,
		`{{ indent 2000000000 "a" }}`,
	} {
		tmpl := parsePromptForTest(t, text)
		var buf bytes.Buffer
		err := tmpl.Execute(&buf, nil)
		require.Error(t, err, text)
		assert.ErrorIs(t, err, errPromptRenderLimit, text)
	}
}

func TestPromptFuncMap_LeavesOutKeyGenerationAndHashing(t *testing.T) {
	funcs := promptFuncMap()
	for _, name := range removedPromptFuncs {
		assert.NotContains(t, funcs, name)
	}
	_, err := template.New("t").Funcs(funcs).Parse(`{{ genPrivateKey "rsa" }}`)
	assert.Error(t, err)
	for _, name := range []string{"env", "expandenv", "getHostByName"} {
		assert.NotContains(t, funcs, name)
	}
}

// Ordinary template functions still work, and return what they did before.
func TestRenderPrompt_OrdinaryFunctions(t *testing.T) {
	cases := map[string]string{
		`{{ .Tags | join ", " }}`:                                       "a, b, c",
		`{{ repeat 3 "ab" }}`:                                           "ababab",
		`{{ printf "%05d|%-6s|%.2f" 42 "x" 3.14159 }}`:                  "00042|x     |3.14",
		`{{ print "a" 1 "b" }}`:                                         "a1b",
		`{{ indent 2 "a\nb" }}`:                                         "  a\n  b",
		`{{ nindent 2 "a" }}`:                                           "\n  a",
		`{{ replace "a" "bb" "banana" }}`:                               "bbbnbbnbb",
		`{{ regexReplaceAll "a(n)" "banana" "${1}" }}`:                  "bnna",
		`{{ range until 3 }}{{ . }}{{ end }}`:                           "012",
		`{{ seq 1 4 }}`:                                                 "1 2 3 4",
		`{{ .Content | upper | trunc 5 }}`:                              "HELLO",
		`{{ if .Tags }}yes{{ else }}no{{ end }}`:                        "yes",
		`{{ range $i, $t := .Tags }}{{ $i }}{{ $t }}{{ end }}`:          "0a1b2c",
		`{{ define "x" }}[{{ . }}]{{ end }}{{ template "x" .Content }}`: "[hello world]",
		`{{ len .Tags }} {{ index .Tags 1 }} {{ html "<b>" }}`:          "3 b &lt;b&gt;",
		`{{ default "none" .Missing }}`:                                 "none",
	}
	data := map[string]interface{}{"Tags": []string{"a", "b", "c"}, "Content": "hello world"}
	for text, want := range cases {
		got, err := renderPrompt(parsePromptForTest(t, text), data)
		require.NoError(t, err, text)
		assert.Equal(t, want, got, text)
	}
}

// renderPrompt executes a guarded copy: the template it is given renders the
// same afterwards, also when it is executed directly, and concurrently.
func TestRenderPrompt_LeavesTheTemplateUntouched(t *testing.T) {
	tmpl := parsePromptForTest(t, `{{ range .Tags }}<{{ . }}>{{ end }}`)
	before := tmpl.Root.String()
	data := map[string]interface{}{"Tags": []string{"a", "b"}}

	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			out, err := renderPrompt(tmpl, data)
			assert.NoError(t, err)
			assert.Equal(t, "<a><b>", out)
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	assert.Equal(t, before, tmpl.Root.String())

	var buf bytes.Buffer
	require.NoError(t, tmpl.Execute(&buf, data))
	assert.Equal(t, "<a><b>", buf.String())
}

// Every default prompt renders through renderPrompt exactly as it does
// through a plain Execute.
func TestRenderPrompt_DefaultPromptsRenderUnchanged(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("default_prompts", "*.tmpl"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	data := samplePromptData()
	for _, file := range files {
		content, err := os.ReadFile(file)
		require.NoError(t, err)
		tmpl, err := template.New(filepath.Base(file)).Funcs(promptFuncMap()).Parse(string(content))
		require.NoError(t, err, file)

		var plain bytes.Buffer
		require.NoError(t, tmpl.Execute(&plain, data), file)
		guarded, err := renderPrompt(tmpl, data)
		require.NoError(t, err, file)
		assert.Equal(t, plain.String(), guarded, file)
	}
}

func TestValidatePromptTemplate(t *testing.T) {
	sample := samplePromptData()
	assert.NoError(t, validatePromptTemplate("ok.tmpl", `Title: {{ .Title }} {{ .AvailableTags | join ", " }}`, sample))
	// A field the sample data does not have is left to the real render.
	assert.NoError(t, validatePromptTemplate("custom.tmpl", `{{ .SomethingElse.Nested }}`, sample))

	err := validatePromptTemplate("syntax.tmpl", `{{ .Title `, sample)
	require.Error(t, err)
	assert.NotErrorIs(t, err, errPromptRenderLimit)

	err = validatePromptTemplate("bomb.tmpl", `{{ repeat 2000000000 "A" }}`, sample)
	assert.ErrorIs(t, err, errPromptRenderLimit)
	err = validatePromptTemplate("loop.tmpl", `{{ range until 100000 }}{{ $.Content }}{{ end }}`, sample)
	assert.ErrorIs(t, err, errPromptRenderLimit)
}
