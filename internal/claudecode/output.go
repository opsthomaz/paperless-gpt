package claudecode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"paperless-gpt/internal/llmerrors"
)

// maxOutputBytes bounds how much of the CLI's output is kept in memory. A
// page transcription is a few kilobytes; this is a guard against a runaway
// process, not a limit a real answer comes near.
const maxOutputBytes = 64 << 20

// cliUsage is the token usage the CLI reports on its result message.
type cliUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

// cliEvent is the subset of one line of `--output-format stream-json` output
// that the provider reads. The fields belong to different message types; a
// type that lacks one leaves it empty.
type cliEvent struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`

	// system/init
	Tools      []json.RawMessage `json:"tools"`
	MCPServers []json.RawMessage `json:"mcp_servers"`
	Model      string            `json:"model"`

	// assistant and user
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	// Error is the failure category on an assistant message that stands for
	// an API error ("authentication_failed", "model_not_found", ...).
	Error       string `json:"error"`
	IsSynthetic bool   `json:"isSynthetic"`

	// result
	IsError           bool              `json:"is_error"`
	Result            string            `json:"result"`
	StopReason        string            `json:"stop_reason"`
	NumTurns          int               `json:"num_turns"`
	APIErrorStatus    int               `json:"api_error_status"`
	APIError          string            `json:"api_error"`
	TerminalReason    string            `json:"terminal_reason"`
	Errors            []string          `json:"errors"`
	PermissionDenials []json.RawMessage `json:"permission_denials"`
	Usage             cliUsage          `json:"usage"`
}

// cliOutput collects what one CLI run printed.
type cliOutput struct {
	// sawInit is true once the session's init message arrived.
	sawInit bool
	// tools and mcpServers are what the init message lists. Both must be
	// empty: the provider gives the model no tool.
	tools, mcpServers int
	// model is the model the CLI resolved the alias to.
	model string
	// errorCategory is the failure category of the last assistant message
	// that carried one.
	errorCategory string
	// continuations counts the user messages the CLI wrote itself. In a run
	// without tools the only one it writes asks the model to go on after its
	// answer hit the output token limit.
	continuations int
	// toolUses counts tool calls the model attempted.
	toolUses int
	// result is the last result message, nil when none arrived.
	result *cliEvent
}

// outputParser is the io.Writer the CLI's stdout is copied into. It reads the
// output line by line as it arrives, so a run that breaks containment can be
// stopped before the model is asked anything.
type outputParser struct {
	out     cliOutput
	pending bytes.Buffer
	total   int
	// tooLarge is set when the output passed maxOutputBytes.
	tooLarge bool
	// onViolation is called once when the init message lists a tool or an
	// MCP server.
	onViolation func()
	// unparsed keeps the start of output that was not JSON, for error
	// messages.
	unparsed bytes.Buffer
}

func (p *outputParser) Write(data []byte) (int, error) {
	p.total += len(data)
	if p.total > maxOutputBytes {
		p.tooLarge = true
		return len(data), nil
	}
	p.pending.Write(data)
	for {
		line, err := p.pending.ReadBytes('\n')
		if err != nil {
			// No complete line yet: put the partial line back.
			p.pending.Reset()
			p.pending.Write(line)
			break
		}
		p.line(line)
	}
	return len(data), nil
}

// finish handles a last line that did not end in a newline.
func (p *outputParser) finish() {
	if p.pending.Len() > 0 {
		p.line(p.pending.Bytes())
		p.pending.Reset()
	}
}

func (p *outputParser) line(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	var event cliEvent
	if err := json.Unmarshal(line, &event); err != nil || event.Type == "" {
		if p.unparsed.Len() < 600 {
			p.unparsed.Write(line)
			p.unparsed.WriteByte('\n')
		}
		return
	}
	switch event.Type {
	case "system":
		if event.Subtype != "init" {
			return
		}
		p.out.sawInit = true
		p.out.tools, p.out.mcpServers = len(event.Tools), len(event.MCPServers)
		p.out.model = event.Model
		if (p.out.tools > 0 || p.out.mcpServers > 0) && p.onViolation != nil {
			p.onViolation()
			p.onViolation = nil
		}
	case "assistant":
		if event.Error != "" {
			p.out.errorCategory = event.Error
		}
		p.out.toolUses += countBlocks(event.Message.Content, "tool_use")
	case "user":
		if event.IsSynthetic {
			p.out.continuations++
		}
	case "result":
		p.out.result = &event
	}
}

// countBlocks counts the content blocks of the given type in a message's
// content, which is either a string or a list of blocks.
func countBlocks(content json.RawMessage, blockType string) int {
	var blocks []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return 0
	}
	n := 0
	for _, block := range blocks {
		if block.Type == blockType {
			n++
		}
	}
	return n
}

// containmentError reports a run in which the model had, or used, something
// other than the prompt it was given. Such a run's answer is not returned.
func (o *cliOutput) containmentError() error {
	switch {
	case o.tools > 0 || o.mcpServers > 0:
		return fmt.Errorf("claude-code: the CLI started with %d tool(s) and %d MCP server(s) although none may be available; "+
			"the call was stopped (check CLAUDE_CODE_EXTRA_ARGS and the CLI version)", o.tools, o.mcpServers)
	case o.toolUses > 0:
		return fmt.Errorf("claude-code: the model attempted %d tool call(s) although no tool is available; the answer was discarded", o.toolUses)
	case o.result != nil && len(o.result.PermissionDenials) > 0:
		return fmt.Errorf("claude-code: the CLI reported %d denied permission request(s) although no tool is available; the answer was discarded",
			len(o.result.PermissionDenials))
	}
	return nil
}

// resultError turns the CLI's result message into an error when it is not a
// complete answer, wrapped with the class of package llmerrors it belongs to.
// It returns nil for a usable answer.
//
// What the CLI prints, as observed with its stream-json output:
//   - A failed API request ends the run with is_error=true while subtype stays
//     "success". The reason is in api_error_status (the HTTP status, when
//     there was one), in api_error ("no_credential", "max_output_tokens") and
//     in the error category of the last assistant message; result holds the
//     message for a person.
//   - When an answer reaches the output token limit, the CLI asks the model to
//     continue in a new turn, up to three times. If that succeeds, result
//     holds only the text of the last turn. The run then has more than one
//     turn, which never happens otherwise because the model has no tool.
func (o *cliOutput) resultError() error {
	res := o.result
	if res.IsError {
		message := strings.TrimSpace(res.Result)
		if message == "" {
			message = strings.Join(res.Errors, "; ")
		}
		if message == "" {
			message = res.Subtype
		}
		class := classifyFailure(o.errorCategory, res.APIError, res.APIErrorStatus, message)
		if class == nil {
			return &CLIError{Message: message}
		}
		return fmt.Errorf("%w: %w", class, &CLIError{Message: message})
	}
	if res.Subtype != "" && res.Subtype != "success" {
		detail := strings.Join(res.Errors, "; ")
		if detail == "" {
			detail = "no detail given"
		}
		return &CLIError{Message: fmt.Sprintf("run ended with %s (%s)", res.Subtype, detail)}
	}
	switch res.StopReason {
	case "max_tokens", "model_context_window_exceeded":
		return fmt.Errorf("%w: claude-code stopped with stop reason %q after %d output tokens",
			llmerrors.ErrTruncated, res.StopReason, res.Usage.OutputTokens)
	case "refusal":
		return fmt.Errorf("%w: claude-code stopped with stop reason \"refusal\"", llmerrors.ErrRefused)
	}
	if o.continuations > 0 || res.NumTurns > 1 {
		return fmt.Errorf("%w: claude-code needed %d turns because the answer reached the output token limit "+
			"(raise CLAUDE_CODE_MAX_OUTPUT_TOKENS); its result holds only the last part and was discarded",
			llmerrors.ErrTruncated, max(res.NumTurns, o.continuations+1))
	}
	if strings.TrimSpace(res.Result) == "" {
		return fmt.Errorf("%w: claude-code finished with stop reason %q and %d output tokens but an empty result",
			llmerrors.ErrNoText, res.StopReason, res.Usage.OutputTokens)
	}
	return nil
}

// classifyFailure picks the error class of a failed CLI run, or nil when none
// applies. The structured fields decide first; the message text is the
// fallback for CLI versions that do not print them.
func classifyFailure(category, apiError string, status int, message string) error {
	text := strings.ToLower(message)
	usageLimit := isUsageLimitMessage(text)

	switch category {
	case "authentication_failed", "oauth_org_not_allowed", "account_on_hold", "billing_error",
		"model_not_found", "cloud_credential_error":
		return llmerrors.ErrAccount
	case "max_output_tokens":
		return llmerrors.ErrTruncated
	case "overloaded", "server_error":
		return llmerrors.ErrTransient
	case "rate_limit":
		// The CLI has already waited out short rate limits itself. What
		// ends a run with this category on a subscription is the plan's
		// usage limit, which clears in hours; say so when the message does.
		if usageLimit {
			return llmerrors.ErrAccount
		}
		return llmerrors.ErrTransient
	}

	switch apiError {
	case "no_credential":
		return llmerrors.ErrAccount
	case "max_output_tokens":
		return llmerrors.ErrTruncated
	}

	switch {
	case status == 401, status == 402, status == 403, status == 404:
		return llmerrors.ErrAccount
	case status == 429:
		if usageLimit {
			return llmerrors.ErrAccount
		}
		return llmerrors.ErrTransient
	case status == 408, status >= 500:
		return llmerrors.ErrTransient
	}

	switch {
	case usageLimit, isLoginMessage(text), isAccountMessage(text):
		return llmerrors.ErrAccount
	case strings.Contains(text, "output token maximum"):
		return llmerrors.ErrTruncated
	case isTransientMessage(text):
		return llmerrors.ErrTransient
	}
	return nil
}

// The message lists below hold wording the CLI uses for its own errors. They
// are matched in lower case.

// isUsageLimitMessage recognises a subscription or spend limit: "You've hit
// your session limit · resets 3pm", "You've hit your usage limit", "You've
// hit your monthly spend limit", "You're out of extra usage", "Your org is
// out of usage", "Credit balance is too low".
func isUsageLimitMessage(text string) bool {
	if strings.Contains(text, "hit your") && strings.Contains(text, "limit") {
		return true
	}
	for _, phrase := range []string{
		"usage limit", "spend limit", "out of usage", "out of extra usage",
		"credit balance is too low", "requires usage credits",
	} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

// isLoginMessage recognises a missing, expired or rejected login: "Not logged
// in · Please run /login", "Failed to authenticate. API Error: 401 OAuth
// access token is invalid.", "OAuth token revoked", "Login expired".
func isLoginMessage(text string) bool {
	for _, phrase := range []string{
		"not logged in", "please run /login", "failed to authenticate", "oauth token",
		"oauth access token", "invalid bearer token", "login expired", "session expired",
		"invalid api key",
	} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

// isAccountMessage recognises the other failures tied to the account: "Your
// account is on hold", "This organization has been disabled", and "There's
// an issue with the selected model (...). It may not exist or you may not
// have access to it."
func isAccountMessage(text string) bool {
	for _, phrase := range []string{
		"account is on hold", "organization has been disabled", "issue with the selected model",
	} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

// isTransientMessage recognises a service or network failure: "API Error:
// 529 ...", "Repeated 529 Overloaded errors", "Request timed out", "Connection
// error."
func isTransientMessage(text string) bool {
	for _, phrase := range []string{
		"overloaded", "api error: 5", "internal server error", "request timed out",
		"connection error", "econnreset", "etimedout", "socket hang up", "fetch failed",
	} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}
