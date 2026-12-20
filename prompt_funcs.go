package main

import (
	"text/template"

	"github.com/Masterminds/sprig/v3"
)

// promptFuncMap returns the functions a prompt template may call: sprig's
// hermetic set, which leaves out everything that reads the environment or
// the network (env, expandenv, getHostByName) and the functions whose result
// changes from call to call.
//
// Prompt templates are data, not code: they are edited in the web UI, saved
// per workflow and sent with ad-hoc analysis and OCR runs, and their output
// goes to the LLM provider. With the full set, a template could read
// PAPERLESS_API_TOKEN or a provider key from the environment.
func promptFuncMap() template.FuncMap {
	return sprig.HermeticTxtFuncMap()
}
