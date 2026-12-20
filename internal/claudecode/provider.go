// Package claudecode implements an llms.Model that drives the Claude Code CLI
// (`claude -p`). Unlike the metered Messages API, the CLI can be authenticated
// with a Claude Pro/Max subscription, so calls draw on the subscription quota
// instead of being billed per token.
//
// Trade-off: every call spawns a full Claude Code agent turn (system prompt +
// tools), so it carries large per-call overhead — measured at roughly 5x the
// tokens and latency of a direct Messages API call. It is intended for users who
// prefer to spend their subscription quota on low/steady document volume.
//
// Authentication inside a container: set CLAUDE_CODE_OAUTH_TOKEN (from
// `claude setup-token` on a machine with a browser) or run `claude auth login`
// once with CLAUDE_CONFIG_DIR pointing at a persistent volume.
package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/tmc/langchaingo/llms"
)

const (
	defaultBinary   = "claude"
	defaultTimeout  = 180 * time.Second
	defaultMaxTurns = 8
	// defaultModel is used when the caller passes an empty model, so the provider
	// picks a sensible model (Sonnet) instead of the Claude Code config default,
	// which may be a heavier model that drains the subscription quota quickly.
	defaultModel = "sonnet"
)

// backendSystemPrompt is appended to Claude Code's own system prompt on every
// call. The CLI is tuned for interactive coding sessions; this steers it back
// into a headless backend role so replies contain only the requested output.
const backendSystemPrompt = "You are running as a non-interactive document-processing backend " +
	"(paperless-gpt). No human is watching this session. Reply with ONLY the output the " +
	"prompt asks for: no preamble, no summary of what you did, no markdown code fences " +
	"unless the prompt explicitly asks for them. When the prompt names an image file to " +
	"read, use the Read tool on that exact path and base your answer on its contents."

// Provider implements llms.Model by shelling out to the Claude Code CLI.
type Provider struct {
	binary    string
	model     string        // optional; passed as --model when non-empty
	timeout   time.Duration // per-call timeout
	extraArgs []string      // optional extra CLI flags (CLAUDE_CODE_EXTRA_ARGS)
	effort    string        // optional --effort level (CLAUDE_CODE_EFFORT)
	maxTurns  int           // --max-turns bound (CLAUDE_CODE_MAX_TURNS)
}

// NewFromEnv builds a Provider for the given model. model is a Claude Code alias
// ("sonnet", "opus", "haiku", "fable") or a full model ID; an empty value falls
// back to defaultModel. The model is supplied by the caller — paperless-gpt passes
// VISION_LLM_MODEL on the OCR path and LLM_MODEL on the classification path, so the
// two can run on different models. The remaining knobs come from the environment:
//
//	CLAUDE_CODE_BINARY     path to the claude CLI (default "claude")
//	CLAUDE_CODE_TIMEOUT    per-call timeout as a Go duration (default "180s")
//	CLAUDE_CODE_EFFORT     --effort level (low, medium, high, xhigh, max); unset = CLI default
//	CLAUDE_CODE_MAX_TURNS  agent turn bound per call (default 8)
//	CLAUDE_CODE_EXTRA_ARGS extra space-separated CLI flags
func NewFromEnv(model string) *Provider {
	if strings.TrimSpace(model) == "" {
		model = defaultModel
	}
	timeout := defaultTimeout
	if raw := os.Getenv("CLAUDE_CODE_TIMEOUT"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			timeout = d
		}
	}
	maxTurns := defaultMaxTurns
	if raw := os.Getenv("CLAUDE_CODE_MAX_TURNS"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			maxTurns = n
		}
	}
	var extra []string
	if raw := strings.TrimSpace(os.Getenv("CLAUDE_CODE_EXTRA_ARGS")); raw != "" {
		extra = strings.Fields(raw)
	}
	return &Provider{
		binary:    binaryFromEnv(),
		model:     model,
		timeout:   timeout,
		extraArgs: extra,
		effort:    strings.TrimSpace(os.Getenv("CLAUDE_CODE_EFFORT")),
		maxTurns:  maxTurns,
	}
}

// Model returns the model alias/ID this provider passes to the CLI.
func (p *Provider) Model() string { return p.model }

// binaryFromEnv returns the CLI path from CLAUDE_CODE_BINARY or the default name.
func binaryFromEnv() string {
	if b := strings.TrimSpace(os.Getenv("CLAUDE_CODE_BINARY")); b != "" {
		return b
	}
	return defaultBinary
}

// LookPath resolves the Claude Code CLI binary (CLAUDE_CODE_BINARY, or "claude"
// on PATH) and returns its absolute path, or an error when it is not installed.
func LookPath() (string, error) {
	return exec.LookPath(binaryFromEnv())
}

// envScrubKeys are removed from the environment before invoking the CLI, so it
// authenticates via the Claude subscription credentials (CLAUDE_CODE_OAUTH_TOKEN
// or the CLAUDE_CONFIG_DIR credential store) instead of a stray ANTHROPIC_API_KEY
// or base-URL override that may also be set in paperless-gpt's environment —
// which would otherwise route calls back to the metered API and defeat the point
// of this provider.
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
// session-marker variables in envScrubKeys removed. HOME, PATH,
// CLAUDE_CONFIG_DIR and CLAUDE_CODE_OAUTH_TOKEN are preserved so the CLI can
// locate its subscription credentials and dependencies.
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
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Result  string `json:"result"`
	IsError bool   `json:"is_error"`
	Usage   struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	} `json:"usage"`
}

// CLIError is returned when the CLI itself reports a failure (auth, usage limit,
// unknown model, crash). Its message carries the CLI's own text so the caller's
// retry classifier can tell terminal failures (not logged in) from transient ones.
type CLIError struct {
	Message string
}

// Error implements the error interface.
func (e *CLIError) Error() string { return "claude-code: " + e.Message }

// GenerateContent implements llms.Model. System-role text becomes an appended
// system prompt; other text parts are concatenated into the user prompt; binary
// image parts are written to temp files and referenced by path so the agent reads
// them with its Read tool. CallOptions (max_tokens, temperature) are ignored — the
// Claude Code agent manages those itself.
func (p *Provider) GenerateContent(ctx context.Context, messages []llms.MessageContent, _ ...llms.CallOption) (*llms.ContentResponse, error) {
	req, cleanup, err := buildRequest(messages)
	defer cleanup()
	if err != nil {
		return nil, err
	}

	res, err := p.run(ctx, req.prompt, req.system)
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

// buildArgs assembles the CLI argument list for one headless call.
//
// Session persistence is disabled (nothing to resume, and it would otherwise
// write a transcript per document page), the agent is bounded by --max-turns,
// and the tool set is restricted to Read (pre-approved, so no permission prompt
// is ever pending in -p mode). Variadic flags (--add-dir, --tools,
// --allowed-tools) are placed last, each followed by another flag, so no value
// can be swallowed as an extra tool name.
func (p *Provider) buildArgs(systemPrompt string) []string {
	args := []string{
		"-p",
		"--output-format", "json",
		"--no-session-persistence",
		"--max-turns", strconv.Itoa(p.maxTurns),
	}
	if p.model != "" {
		args = append(args, "--model", p.model)
	}
	if p.effort != "" {
		args = append(args, "--effort", p.effort)
	}
	sys := backendSystemPrompt
	if strings.TrimSpace(systemPrompt) != "" {
		sys += "\n\n" + systemPrompt
	}
	args = append(args, "--append-system-prompt", sys)
	args = append(args, p.extraArgs...)
	args = append(args,
		"--add-dir", os.TempDir(),
		"--tools", "Read",
		"--allowed-tools", "Read",
	)
	return args
}

// run invokes the CLI with the prompt on stdin (avoiding argv length limits) and
// parses the JSON result. The CLI reports most failures (not logged in, usage
// limit reached, unknown model, max turns) as a JSON result with is_error=true,
// often together with a non-zero exit status; that structured message is
// preferred over the raw exit error whenever it is present.
func (p *Provider) run(ctx context.Context, prompt, systemPrompt string) (*claudeJSONResult, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	// #nosec G204 -- the binary and its flags come from the operator's configuration; the prompt goes to stdin.
	cmd := exec.CommandContext(ctx, p.binary, p.buildArgs(systemPrompt)...)
	cmd.Stdin = strings.NewReader(prompt)
	cmd.Env = cleanEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()

	var res claudeJSONResult
	if jerr := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res); jerr == nil && res.Type != "" {
		if res.IsError {
			msg := strings.TrimSpace(res.Result)
			if msg == "" {
				msg = res.Subtype
			}
			if s := strings.TrimSpace(stderr.String()); s != "" {
				msg += " (stderr: " + s + ")"
			}
			return nil, &CLIError{Message: msg}
		}
		if runErr == nil {
			return &res, nil
		}
	}

	if runErr != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("claude-code: call timed out after %s (CLAUDE_CODE_TIMEOUT)", p.timeout)
		}
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) || errors.Is(runErr, exec.ErrNotFound) {
			return nil, &CLIError{Message: fmt.Sprintf("invocation failed: %v (stderr: %s; stdout: %s)",
				runErr, strings.TrimSpace(stderr.String()), head(stdout.String(), 300))}
		}
		return nil, fmt.Errorf("claude-code invocation failed: %w (stderr: %s)", runErr, strings.TrimSpace(stderr.String()))
	}
	return nil, fmt.Errorf("claude-code: could not parse JSON output: %s", head(stdout.String(), 300))
}

// head returns at most n bytes of s, trimmed, for error messages.
func head(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// request is the flattened form of a langchaingo message list.
type request struct {
	system string // system-role text, appended to the CLI system prompt
	prompt string // everything else, sent on stdin
}

// buildRequest flattens langchaingo message parts. System-role text is kept apart
// so it can be passed via --append-system-prompt; image parts are written to temp
// files (with a type-appropriate extension so the Read tool recognizes them) and
// referenced by path. The returned cleanup func removes any temp files and must
// always be called.
func buildRequest(messages []llms.MessageContent) (req request, cleanup func(), err error) {
	var tempFiles []string
	cleanup = func() {
		for _, f := range tempFiles {
			_ = os.Remove(f)
		}
	}

	var imageRefs, textParts, systemParts []string
	for _, m := range messages {
		for _, part := range m.Parts {
			switch v := part.(type) {
			case llms.TextContent:
				if m.Role == llms.ChatMessageTypeSystem {
					systemParts = append(systemParts, v.Text)
				} else {
					textParts = append(textParts, v.Text)
				}
			case llms.BinaryContent:
				path, werr := writeTempImage(v.Data, v.MIMEType)
				if werr != nil {
					return request{}, cleanup, werr
				}
				tempFiles = append(tempFiles, path)
				imageRefs = append(imageRefs, path)
			default:
				return request{}, cleanup, fmt.Errorf("claude-code: unsupported content part %T", part)
			}
		}
	}

	var sb strings.Builder
	for _, ref := range imageRefs {
		fmt.Fprintf(&sb, "Read the image file at %s and use its contents to answer.\n", ref)
	}
	sb.WriteString(strings.Join(textParts, "\n"))
	return request{system: strings.Join(systemParts, "\n"), prompt: sb.String()}, cleanup, nil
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
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("claude-code: writing temp image: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("claude-code: closing temp image: %w", err)
	}
	return f.Name(), nil
}

// AuthStatus is the subset of `claude auth status` output paperless-gpt shows in
// its settings UI.
type AuthStatus struct {
	LoggedIn   bool   `json:"loggedIn"`
	AuthMethod string `json:"authMethod"`
	Email      string `json:"email"`
	OrgName    string `json:"orgName"`
	ConfigDir  string `json:"configDirectory"`
}

// Version runs `claude --version` and returns the first line (e.g.
// "2.1.282 (Claude Code)").
func Version(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// #nosec G204 -- the binary path comes from the operator's configuration.
	cmd := exec.CommandContext(ctx, binaryFromEnv(), "--version")
	cmd.Env = cleanEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("claude-code: --version failed: %w", err)
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return line, nil
}

// CheckAuth runs `claude auth status` (with the same scrubbed environment the
// calls use) and reports whether the CLI has usable subscription credentials.
// The CLI prints JSON; a non-zero exit is tolerated as long as the JSON parses,
// because "not logged in" is a status, not a failure of the check.
func CheckAuth(ctx context.Context) (AuthStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// #nosec G204 -- the binary path comes from the operator's configuration.
	cmd := exec.CommandContext(ctx, binaryFromEnv(), "auth", "status")
	cmd.Env = cleanEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	var st AuthStatus
	raw := bytes.TrimSpace(stdout.Bytes())
	if i := bytes.IndexByte(raw, '{'); i >= 0 {
		if err := json.Unmarshal(raw[i:], &st); err == nil {
			return st, nil
		}
	}
	// Plain-text fallback for CLI builds that don't print JSON.
	text := strings.ToLower(stdout.String() + stderr.String())
	if strings.Contains(text, "logged in") && !strings.Contains(text, "not logged in") {
		st.LoggedIn = true
		return st, nil
	}
	if runErr != nil {
		return st, fmt.Errorf("claude-code: auth status failed: %v (%s)", runErr, head(stderr.String(), 200))
	}
	return st, nil
}
