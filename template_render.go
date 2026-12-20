package main

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"text/template"
	"text/template/parse"
	"time"
	"unicode/utf8"
)

// Prompt templates are edited in the web UI and sent with ad-hoc requests,
// so rendering one must not be able to take the process down. Everything
// below bounds a render: the size of the output, the memory template
// functions may produce, and the number of steps and the time it may take.
const (
	// maxRenderedPromptBytes caps a rendered prompt. It is far beyond what
	// any model accepts, so a real prompt never reaches it.
	maxRenderedPromptBytes = 4 << 20
	// maxPromptFuncBytes caps what the functions of one render may produce
	// in total, intermediate values included.
	maxPromptFuncBytes = 32 << 20
	// maxPromptRenderSteps caps loop iterations and function calls.
	maxPromptRenderSteps = 2_000_000
	// maxPromptRenderTime caps the wall-clock time of one render.
	maxPromptRenderTime = 10 * time.Second
	// maxPromptSequenceLength caps the lists made by until, untilStep, seq.
	maxPromptSequenceLength = 100_000
	// maxPromptFormatWidth caps a width or precision in a printf format.
	maxPromptFormatWidth = 4096

	// maxPromptTemplateDepth caps how deep templates may call each other.
	maxPromptTemplateDepth = 64

	promptGuardFuncName = "__promptGuard"
	promptEnterFuncName = "__promptEnter"
	promptLeaveFuncName = "__promptLeave"
)

// errPromptRenderLimit is returned (wrapped) when a template was stopped
// because it exceeded one of the limits above.
var errPromptRenderLimit = errors.New("prompt template exceeds a rendering limit")

func promptLimitError(format string, args ...interface{}) error {
	return fmt.Errorf("%w: %s", errPromptRenderLimit, fmt.Sprintf(format, args...))
}

// removedPromptFuncs are template functions a prompt has no use for and that
// spend seconds of CPU per call (key generation, password hashing).
var removedPromptFuncs = []string{
	"genPrivateKey", "derivePassword", "bcrypt", "htpasswd", "buildCustomCert", "genCA", "genCAWithKey",
	"genSelfSignedCert", "genSelfSignedCertWithKey", "genSignedCert", "genSignedCertWithKey",
	"encryptAES", "decryptAES", "randBytes",
}

// promptRenderState is the budget of one render. A nil state checks the
// limits of a single call only; that is what templates executed outside
// renderPrompt get.
type promptRenderState struct {
	steps    int
	depth    int
	produced int64
	deadline time.Time
}

func (s *promptRenderState) tick() error {
	if s == nil {
		return nil
	}
	s.steps++
	if s.steps > maxPromptRenderSteps {
		return promptLimitError("more than %d steps", maxPromptRenderSteps)
	}
	if s.steps%512 == 0 && time.Now().After(s.deadline) {
		return promptLimitError("rendering took longer than %s", maxPromptRenderTime)
	}
	return nil
}

// enter and leave bracket the body of every template, so the depth of
// templates calling templates is known and bounded.
func (s *promptRenderState) enter() error {
	s.depth++
	if s.depth > maxPromptTemplateDepth {
		return promptLimitError("templates nested deeper than %d", maxPromptTemplateDepth)
	}
	return s.tick()
}

func (s *promptRenderState) leave() { s.depth-- }

func (s *promptRenderState) charge(n int64) error {
	if n > maxRenderedPromptBytes {
		return promptLimitError("a template function produced more than %d bytes", maxRenderedPromptBytes)
	}
	if s == nil {
		return nil
	}
	s.produced += n
	if s.produced > maxPromptFuncBytes {
		return promptLimitError("template functions produced more than %d bytes in total", maxPromptFuncBytes)
	}
	return nil
}

// valueSize estimates the memory behind v, counting a value once for every
// reference to it. That is the size it takes when it is joined or printed,
// which is what the limits are about. Counting stops once remaining is used
// up, so cyclic or huge values cost no more than the limit to measure.
func valueSize(v reflect.Value, remaining *int64) {
	if *remaining < 0 {
		return
	}
	*remaining -= 16
	if !v.IsValid() {
		return
	}
	switch v.Kind() {
	case reflect.String:
		*remaining -= int64(v.Len())
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			*remaining -= int64(v.Len())
			return
		}
		for i := 0; i < v.Len() && *remaining >= 0; i++ {
			valueSize(v.Index(i), remaining)
		}
	case reflect.Map:
		iter := v.MapRange()
		for iter.Next() && *remaining >= 0 {
			valueSize(iter.Key(), remaining)
			valueSize(iter.Value(), remaining)
		}
	case reflect.Interface, reflect.Pointer:
		if !v.IsNil() {
			valueSize(v.Elem(), remaining)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField() && *remaining >= 0; i++ {
			valueSize(v.Field(i), remaining)
		}
	}
}

// sizeWithin returns the estimated size of values, or limit+1 when it is
// larger than limit.
func sizeWithin(values []reflect.Value, limit int64) int64 {
	remaining := limit
	for _, v := range values {
		valueSize(v, &remaining)
		if remaining < 0 {
			return limit + 1
		}
	}
	return limit - remaining
}

// guardPromptFunc wraps a template function so that it refuses arguments
// larger than a prompt may be and accounts for what it returns.
func guardPromptFunc(name string, fn interface{}, state *promptRenderState) interface{} {
	original := reflect.ValueOf(fn)
	if original.Kind() != reflect.Func {
		return fn
	}
	fnType := original.Type()
	return reflect.MakeFunc(fnType, func(args []reflect.Value) []reflect.Value {
		if err := state.tick(); err != nil {
			panic(err)
		}
		if sizeWithin(args, maxRenderedPromptBytes) > maxRenderedPromptBytes {
			panic(promptLimitError("the arguments of %s are larger than %d bytes", name, maxRenderedPromptBytes))
		}
		var results []reflect.Value
		if fnType.IsVariadic() {
			results = original.CallSlice(args)
		} else {
			results = original.Call(args)
		}
		if len(results) > 0 {
			if err := state.charge(sizeWithin(results[:1], maxRenderedPromptBytes)); err != nil {
				panic(err)
			}
		}
		return results
	}).Interface()
}

func toInt64(v interface{}) int64 {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return int64(rv.Uint()) // #nosec G115 -- only compared against small limits
	case reflect.Float32, reflect.Float64:
		return int64(rv.Float())
	}
	return 0
}

func abs64(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

// checkProduct refuses a result of about count*size+extra bytes when that
// is more than a prompt may be, without overflowing.
func checkProduct(name string, count, size, extra int64) error {
	if count < 0 || size < 0 {
		return promptLimitError("%s was called with a negative size", name)
	}
	if size > 0 && count > (maxRenderedPromptBytes-min(extra, maxRenderedPromptBytes))/size {
		return promptLimitError("%s would produce more than %d bytes", name, maxRenderedPromptBytes)
	}
	return nil
}

// checkPrintfFormat refuses a format whose width or precision would pad the
// output to an arbitrary size ("%999999999d", "%*d").
func checkPrintfFormat(format string) error {
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			continue
		}
		number := 0
		for i++; i < len(format); i++ {
			c := format[i]
			if c >= '0' && c <= '9' {
				number = number*10 + int(c-'0')
				if number > maxPromptFormatWidth {
					return promptLimitError("printf width or precision above %d", maxPromptFormatWidth)
				}
				continue
			}
			if c == '*' {
				return promptLimitError("printf width taken from an argument")
			}
			number = 0
			if !strings.ContainsRune("+-# .[]", rune(c)) {
				break // the verb
			}
		}
	}
	return nil
}

// boundPromptFuncs returns base with the functions that can multiply their
// input replaced by versions that check the size of the result first, the
// functions in removedPromptFuncs taken out, and every function wrapped by
// guardPromptFunc.
func boundPromptFuncs(base template.FuncMap, state *promptRenderState) template.FuncMap {
	funcs := make(template.FuncMap, len(base)+8)
	for name, fn := range base {
		funcs[name] = fn
	}
	for _, name := range removedPromptFuncs {
		delete(funcs, name)
	}

	// Builtins of text/template that build strings.
	funcs["print"] = fmt.Sprint
	funcs["println"] = fmt.Sprintln
	funcs["printf"] = func(format string, args ...interface{}) (string, error) {
		if err := checkPrintfFormat(format); err != nil {
			return "", err
		}
		return fmt.Sprintf(format, args...), nil
	}
	funcs["html"] = template.HTMLEscaper
	funcs["js"] = template.JSEscaper
	funcs["urlquery"] = template.URLQueryEscaper

	funcs["repeat"] = func(count int, str string) (string, error) {
		if err := checkProduct("repeat", int64(count), int64(len(str)), 0); err != nil {
			return "", err
		}
		return strings.Repeat(str, count), nil
	}
	indent := func(spaces int, v string) (string, error) {
		lines := int64(strings.Count(v, "\n") + 1)
		if err := checkProduct("indent", lines, int64(spaces), int64(len(v))); err != nil {
			return "", err
		}
		pad := strings.Repeat(" ", spaces)
		return pad + strings.ReplaceAll(v, "\n", "\n"+pad), nil
	}
	funcs["indent"] = indent
	funcs["nindent"] = func(spaces int, v string) (string, error) {
		out, err := indent(spaces, v)
		return "\n" + out, err
	}
	funcs["replace"] = func(old, replacement, src string) (string, error) {
		occurrences := int64(utf8.RuneCountInString(src) + 1)
		if old != "" {
			occurrences = int64(len(src) / len(old))
		}
		if err := checkProduct("replace", occurrences, int64(len(replacement)), int64(len(src))); err != nil {
			return "", err
		}
		return strings.ReplaceAll(src, old, replacement), nil
	}
	for _, name := range []string{"regexReplaceAll", "mustRegexReplaceAll", "regexReplaceAllLiteral", "mustRegexReplaceAllLiteral"} {
		inner, ok := funcs[name]
		if !ok {
			continue
		}
		literal := strings.HasSuffix(name, "Literal")
		innerValue := reflect.ValueOf(inner)
		funcs[name] = reflect.MakeFunc(innerValue.Type(), func(args []reflect.Value) []reflect.Value {
			// (regex, s, repl): every match can insert repl, and each "$"
			// in repl can insert a copy of what was matched.
			s, repl := args[1].String(), args[2].String()
			size := int64(len(repl))
			extra := int64(len(s))
			if !literal {
				extra += int64(strings.Count(repl, "$")) * int64(len(s))
			}
			if err := checkProduct(name, int64(len(s)+1), size, extra); err != nil {
				panic(err)
			}
			return innerValue.Call(args)
		}).Interface()
	}
	if inner, ok := funcs["wrapWith"].(func(int, string, string) string); ok {
		funcs["wrapWith"] = func(width int, sep, str string) (string, error) {
			if err := checkProduct("wrapWith", int64(len(str)/max(width, 1)+1), int64(len(sep)), int64(len(str))); err != nil {
				return "", err
			}
			return inner(width, sep, str), nil
		}
	}
	if inner, ok := funcs["until"].(func(int) []int); ok {
		funcs["until"] = func(count int) ([]int, error) {
			if abs64(int64(count)) > maxPromptSequenceLength {
				return nil, promptLimitError("until above %d", maxPromptSequenceLength)
			}
			return inner(count), nil
		}
	}
	if inner, ok := funcs["untilStep"].(func(int, int, int) []int); ok {
		funcs["untilStep"] = func(start, stop, step int) ([]int, error) {
			if step == 0 || abs64(int64(stop)-int64(start))/abs64(int64(step)) > maxPromptSequenceLength {
				return nil, promptLimitError("untilStep above %d elements", maxPromptSequenceLength)
			}
			return inner(start, stop, step), nil
		}
	}
	if inner, ok := funcs["seq"].(func(...int) string); ok {
		funcs["seq"] = func(params ...int) (string, error) {
			var span int64
			switch len(params) {
			case 1:
				span = abs64(int64(params[0]))
			case 2:
				span = abs64(int64(params[1]) - int64(params[0]))
			case 3:
				span = abs64(int64(params[2])-int64(params[0])) / max(abs64(int64(params[1])), 1)
			}
			if span > maxPromptSequenceLength {
				return "", promptLimitError("seq above %d elements", maxPromptSequenceLength)
			}
			return inner(params...), nil
		}
	}

	for name, fn := range funcs {
		funcs[name] = guardPromptFunc(name, fn, state)
	}
	return funcs
}

// limitedPromptWriter collects rendered output and fails the render once it
// is larger than a prompt may be.
type limitedPromptWriter struct {
	buf bytes.Buffer
}

func (w *limitedPromptWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > maxRenderedPromptBytes {
		return 0, promptLimitError("the rendered prompt is larger than %d bytes", maxRenderedPromptBytes)
	}
	return w.buf.Write(p)
}

// promptCallNode returns the parsed action {{name}}.
func promptCallNode(name string) parse.Node {
	tmpl := template.Must(template.New("guard").Funcs(template.FuncMap{
		name: func() string { return "" },
	}).Parse("{{" + name + "}}"))
	return tmpl.Tree.Root.Nodes[0]
}

var (
	promptGuardNode = promptCallNode(promptGuardFuncName)
	promptEnterNode = promptCallNode(promptEnterFuncName)
	promptLeaveNode = promptCallNode(promptLeaveFuncName)
)

// instrumentPromptTree puts a call to the render guard at the start of
// every loop body, so a loop that calls no function still counts steps.
func instrumentPromptTree(list *parse.ListNode) {
	if list == nil {
		return
	}
	for _, node := range list.Nodes {
		switch n := node.(type) {
		case *parse.RangeNode:
			instrumentPromptTree(n.List)
			instrumentPromptTree(n.ElseList)
			if n.List != nil {
				n.List.Nodes = append([]parse.Node{promptGuardNode.Copy()}, n.List.Nodes...)
			}
		case *parse.IfNode:
			instrumentPromptTree(n.List)
			instrumentPromptTree(n.ElseList)
		case *parse.WithNode:
			instrumentPromptTree(n.List)
			instrumentPromptTree(n.ElseList)
		}
	}
}

// renderPrompt executes a prompt template within the rendering limits. The
// template itself is left untouched: a guarded copy is executed.
func renderPrompt(tmpl *template.Template, data interface{}) (string, error) {
	if tmpl == nil {
		return "", errors.New("prompt template is not loaded")
	}
	state := &promptRenderState{deadline: time.Now().Add(maxPromptRenderTime)}
	funcs := boundPromptFuncs(sprigPromptFuncs(), state)
	funcs[promptGuardFuncName] = func() (string, error) { return "", state.tick() }
	funcs[promptEnterFuncName] = func() (string, error) { return "", state.enter() }
	funcs[promptLeaveFuncName] = func() string { state.leave(); return "" }

	guarded := template.New(tmpl.Name()).Funcs(funcs)
	for _, associated := range tmpl.Templates() {
		if associated.Tree == nil || associated.Root == nil {
			continue
		}
		tree := associated.Tree.Copy()
		instrumentPromptTree(tree.Root)
		// Every template body is bracketed, which bounds templates that
		// call themselves.
		nodes := append([]parse.Node{promptEnterNode.Copy()}, tree.Root.Nodes...)
		tree.Root.Nodes = append(nodes, promptLeaveNode.Copy())
		if _, err := guarded.AddParseTree(associated.Name(), tree); err != nil {
			return "", fmt.Errorf("error preparing prompt template: %w", err)
		}
	}
	target := guarded.Lookup(tmpl.Name())
	if target == nil {
		return "", errors.New("prompt template is empty")
	}

	var out limitedPromptWriter
	if err := target.Execute(&out, data); err != nil {
		return "", err
	}
	return out.buf.String(), nil
}

// validatePromptTemplate parses a prompt and renders it once with sample
// data, so a template that cannot be rendered within the limits is refused
// when it is saved instead of failing every document later.
func validatePromptTemplate(name, content string, sampleData map[string]interface{}) error {
	tmpl, err := template.New(name).Funcs(promptFuncMap()).Parse(content)
	if err != nil {
		return err
	}
	if _, err := renderPrompt(tmpl, sampleData); err != nil {
		if errors.Is(err, errPromptRenderLimit) {
			return err
		}
		// Sample data cannot cover every field a custom template reads, so
		// other execution errors are left to the real render.
		return nil
	}
	return nil
}

// samplePromptData is what a saved prompt is test-rendered with: every
// variable the prompts receive, at the sizes of a large document.
func samplePromptData() map[string]interface{} {
	content := strings.Repeat("Lorem ipsum dolor sit amet, consectetur adipiscing elit. ", 2000)
	names := make([]string, 200)
	for i := range names {
		names[i] = fmt.Sprintf("Name %d", i)
	}
	document := Document{ID: 1, Title: "Sample title", Content: content, Tags: names[:5], Correspondent: "Sample"}
	return map[string]interface{}{
		"Language":                "English",
		"Content":                 content,
		"ContentTruncated":        false,
		"Title":                   "Sample title",
		"Today":                   "2026-01-01",
		"OriginalFileName":        "sample.pdf",
		"CreatedDate":             "2026-01-01",
		"DocumentType":            "Sample",
		"AvailableTags":           names,
		"OriginalTags":            names[:5],
		"AvailableCorrespondents": names,
		"AvailableDocumentTypes":  names,
		"BlackList":               []string{},
		"SimilarDocumentTitles":   names[:5],
		"CreateNewTags":           true,
		"CustomFieldsXML":         "<custom_fields></custom_fields>",
		"Documents":               []Document{document, document},
		"Prompt":                  "Sample question",
	}
}
