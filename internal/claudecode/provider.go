// Package claudecode implements an llms.Model that drives the Claude Code CLI
// (`claude -p`). Unlike the metered Messages API, the CLI can be authenticated
// with a Claude Pro/Max subscription, so calls draw on the subscription quota
// instead of being billed per token.
//
// Trade-off: every call spawns a full Claude Code agent turn (system prompt +
// tools), so it carries large per-call overhead — measured at roughly 5x the
// tokens and latency of a direct Messages API call. It is intended for users who
// prefer to spend their subscription quota on low/steady document volume.
package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/tmc/langchaingo/llms"
)

const (
	defaultBinary  = "claude"
	defaultTimeout = 180 * time.Second
	// defaultModel is used when the caller passes an empty model, so the provider
	// picks a sensible model (Sonnet) instead of the Claude Code config default,
	// which may be a heavier model that drains the subscription quota quickly.
	defaultModel = "sonnet"
)

// Provider implements llms.Model by shelling out to the Claude Code CLI.
type Provider struct {
	binary    string
	model     string        // optional; passed as --model when non-empty
	timeout   time.Duration // per-call timeout
	extraArgs []string      // optional extra CLI flags (CLAUDE_CODE_EXTRA_ARGS)
}

// NewFromEnv builds a Provider for the given model. model is a Claude Code alias
// ("sonnet", "opus", "haiku", "fable") or a full model ID; an empty value falls
// back to defaultModel. The model is supplied by the caller — paperless-gpt passes
// VISION_LLM_MODEL on the OCR path and LLM_MODEL on the classification path, so the
// two can run on different models. The remaining knobs come from the environment:
//
//	CLAUDE_CODE_BINARY     path to the claude CLI (default "claude")
//	CLAUDE_CODE_TIMEOUT    per-call timeout as a Go duration (default "180s")
//	CLAUDE_CODE_EXTRA_ARGS extra space-separated CLI flags (e.g. a permission mode)
func NewFromEnv(model string) *Provider {
	binary := os.Getenv("CLAUDE_CODE_BINARY")
	if binary == "" {
		binary = defaultBinary
	}
	if strings.TrimSpace(model) == "" {
		model = defaultModel
	}
	timeout := defaultTimeout
	if raw := os.Getenv("CLAUDE_CODE_TIMEOUT"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			timeout = d
		}
	}
	var extra []string
	if raw := strings.TrimSpace(os.Getenv("CLAUDE_CODE_EXTRA_ARGS")); raw != "" {
		extra = strings.Fields(raw)
	}
	return &Provider{
		binary:    binary,
		model:     model,
		timeout:   timeout,
		extraArgs: extra,
	}
}

// envScrubKeys are removed from the environment before invoking the CLI, so it
// authenticates via the Claude subscription credentials (~/.claude) instead of a
// stray ANTHROPIC_API_KEY or base-URL override that may also be set in
// paperless-gpt's environment — which would otherwise route calls back to the
// metered API and defeat the point of this provider.
var envScrubKeys = map[string]bool{
	"ANTHROPIC_API_KEY":                     true,
	"ANTHROPIC_AUTH_TOKEN":                  true,
	"ANTHROPIC_BASE_URL":                    true,
	"ANTHROPIC_MODEL":                       true,
	"CLAUDECODE":                            true,
	"CLAUDE_CODE_SESSION_ID":                true,
	"CLAUDE_CODE_SDK_HAS_HOST_AUTH_REFRESH": true,
	"CLAUDE_AGENT_SDK_VERSION":              true,
}

// cleanEnv returns the current environment with the auth-override and
// session-marker variables in envScrubKeys removed. HOME and PATH are preserved
// so the CLI can locate its subscription credentials and dependencies.
func cleanEnv() []string {
	src := os.Environ()
	out := make([]string, 0, len(src))
	for _, kv := range src {
		key, _, _ := strings.Cut(kv, "=")
		if envScrubKeys[key] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// claudeJSONResult is the subset of `claude -p --output-format json` we consume.
type claudeJSONResult struct {
	Result  string `json:"result"`
	IsError bool   `json:"is_error"`
	Usage   struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	} `json:"usage"`
}

// GenerateContent implements llms.Model. Text parts are concatenated into the
// prompt; binary image parts are written to temp files and referenced by path so
// the agent reads them with its Read tool. CallOptions (max_tokens, temperature)
// are ignored — the Claude Code agent manages those itself.
func (p *Provider) GenerateContent(ctx context.Context, messages []llms.MessageContent, _ ...llms.CallOption) (*llms.ContentResponse, error) {
	prompt, cleanup, err := buildPrompt(messages)
	defer cleanup()
	if err != nil {
		return nil, err
	}

	res, err := p.run(ctx, prompt)
	if err != nil {
		return nil, err
	}

	total := res.Usage.InputTokens + res.Usage.OutputTokens +
		res.Usage.CacheCreationInputTokens + res.Usage.CacheReadInputTokens
	return &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{
			Content:    res.Result,
			StopReason: "end_turn",
			GenerationInfo: map[string]any{
				"TotalTokens":  total,
				"OutputTokens": res.Usage.OutputTokens,
			},
		}},
	}, nil
}

// Call implements llms.Model for plain-text prompts.
func (p *Provider) Call(ctx context.Context, prompt string, opts ...llms.CallOption) (string, error) {
	resp, err := p.GenerateContent(ctx, []llms.MessageContent{
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: prompt}}},
	}, opts...)
	if err != nil {
		return "", err
	}
	if len(resp.Choices) == 0 {
		return "", fmt.Errorf("claude-code returned no choices")
	}
	return resp.Choices[0].Content, nil
}

// ProviderName returns the provider name.
func (p *Provider) ProviderName() string { return "claudecode" }

// run invokes the CLI with the prompt on stdin (avoiding argv length limits) and
// parses the JSON result.
func (p *Provider) run(ctx context.Context, prompt string) (*claudeJSONResult, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{"-p", "--output-format", "json", "--allowed-tools", "Read"}
	if p.model != "" {
		args = append(args, "--model", p.model)
	}
	args = append(args, p.extraArgs...)

	cmd := exec.CommandContext(ctx, p.binary, args...)
	cmd.Stdin = strings.NewReader(prompt)
	cmd.Env = cleanEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("claude-code invocation failed: %w (stderr: %s)", err, strings.TrimSpace(stderr.String()))
	}

	var res claudeJSONResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		return nil, fmt.Errorf("claude-code: could not parse JSON output: %w", err)
	}
	if res.IsError {
		return nil, fmt.Errorf("claude-code returned an error: %s", res.Result)
	}
	return &res, nil
}

// buildPrompt flattens langchaingo message parts into a single prompt string.
// Image parts are written to temp files (with a type-appropriate extension so the
// Read tool recognizes them) and referenced by path. The returned cleanup func
// removes any temp files and must always be called.
func buildPrompt(messages []llms.MessageContent) (prompt string, cleanup func(), err error) {
	var tempFiles []string
	cleanup = func() {
		for _, f := range tempFiles {
			_ = os.Remove(f)
		}
	}

	var imageRefs, textParts []string
	for _, m := range messages {
		for _, part := range m.Parts {
			switch v := part.(type) {
			case llms.TextContent:
				textParts = append(textParts, v.Text)
			case llms.BinaryContent:
				path, werr := writeTempImage(v.Data, v.MIMEType)
				if werr != nil {
					return "", cleanup, werr
				}
				tempFiles = append(tempFiles, path)
				imageRefs = append(imageRefs, path)
			default:
				return "", cleanup, fmt.Errorf("claude-code: unsupported content part %T", part)
			}
		}
	}

	var sb strings.Builder
	for _, ref := range imageRefs {
		fmt.Fprintf(&sb, "Read the image file at %s and use its contents to answer.\n", ref)
	}
	sb.WriteString(strings.Join(textParts, "\n"))
	return sb.String(), cleanup, nil
}

// writeTempImage writes image bytes to a temp file with an extension derived from
// the MIME type so Claude Code's Read tool treats it as an image.
func writeTempImage(data []byte, mimeType string) (string, error) {
	ext := ".jpg"
	switch mimeType {
	case "image/png":
		ext = ".png"
	case "image/webp":
		ext = ".webp"
	case "image/gif":
		ext = ".gif"
	case "application/pdf":
		ext = ".pdf"
	}
	f, err := os.CreateTemp("", "paperless-gpt-cc-*"+ext)
	if err != nil {
		return "", fmt.Errorf("claude-code: creating temp image: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("claude-code: writing temp image: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("claude-code: closing temp image: %w", err)
	}
	return f.Name(), nil
}
