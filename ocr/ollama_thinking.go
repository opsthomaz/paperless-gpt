package ocr

import "github.com/tmc/langchaingo/llms"

// ollamaThinkingCallOptions translates the optional "think" flag into
// langchaingo call options for Ollama. A nil think adds no option (leaving the
// model default untouched); true enables automatic thinking and false disables
// it.
func ollamaThinkingCallOptions(think *bool) []llms.CallOption {
	if think == nil {
		return nil
	}

	mode := llms.ThinkingModeNone
	if *think {
		mode = llms.ThinkingModeAuto
	}

	return []llms.CallOption{llms.WithThinkingMode(mode)}
}
