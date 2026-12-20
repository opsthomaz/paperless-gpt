package claudecode

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"paperless-gpt/internal/llmerrors"
	"paperless-gpt/internal/llmusage"

	"github.com/tmc/langchaingo/llms"
)

// stubCLI describes what a stand-in for the claude binary recorded.
type stubCLI struct {
	dir string
}

func (s stubCLI) read(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		t.Fatalf("stub CLI did not record %s: %v", name, err)
	}
	return string(data)
}

// argv returns the arguments the stub was called with. They are recorded
// NUL-separated, so empty and multi-line values survive.
func (s stubCLI) argv(t *testing.T) []string {
	t.Helper()
	raw := strings.TrimSuffix(s.read(t, "args"), "\x00")
	return strings.Split(raw, "\x00")
}

// fixture returns the absolute path of a recorded CLI output in testdata.
// The files hold real output of `claude -p --output-format stream-json`,
// reduced to the fields the provider reads and with identifiers removed.
func fixture(t *testing.T, name string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("testdata", name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	return path
}

// fakeCLI writes an executable shell script standing in for the claude binary
// and points CLAUDE_CODE_BINARY at it. The script records its arguments,
// environment, working directory and stdin in files next to itself, then runs
// body, which produces the CLI's output.
func fakeCLI(t *testing.T, body string) stubCLI {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"rec=\"" + dir + "\"\n" +
		"printf '%s\\0' \"$@\" > \"$rec/args\"\n" +
		"env > \"$rec/env\"\n" +
		"pwd > \"$rec/cwd\"\n" +
		"ls -A > \"$rec/cwdls\"\n" +
		"cat > \"$rec/stdin\"\n" +
		body + "\n"
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CODE_BINARY", bin)
	return stubCLI{dir: dir}
}

// printFixture is a stub body that prints a recorded output and exits.
func printFixture(t *testing.T, name string, exitCode string) string {
	return "cat '" + fixture(t, name) + "'\nexit " + exitCode
}

func humanParts(parts ...llms.ContentPart) []llms.MessageContent {
	return []llms.MessageContent{{Role: llms.ChatMessageTypeHuman, Parts: parts}}
}

// errorClasses lists every error class, to assert that an error has exactly
// the expected one.
var errorClasses = map[string]error{
	"ErrTruncated": llmerrors.ErrTruncated,
	"ErrRefused":   llmerrors.ErrRefused,
	"ErrAccount":   llmerrors.ErrAccount,
	"ErrTransient": llmerrors.ErrTransient,
	"ErrNoText":    llmerrors.ErrNoText,
}

// assertClass checks that err wraps want and no other class; want nil means
// no class at all.
func assertClass(t *testing.T, err error, want error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	for name, class := range errorClasses {
		if got := errors.Is(err, class); got != (class == want) {
			t.Errorf("errors.Is(err, %s) = %v, want %v; err: %v", name, got, class == want, err)
		}
	}
}

// One call: the flags that contain the CLI, the prompt and the page image on
// stdin, a secret-free environment and a private, empty working directory.
func TestGenerateContent_ContainedInvocation(t *testing.T) {
	stub := fakeCLI(t, printFixture(t, "success_image", "0"))
	t.Setenv("CLAUDE_CODE_EFFORT", "low")
	t.Setenv("CLAUDE_CODE_EXTRA_ARGS", "--tools Read --fallback-model sonnet")
	// Secrets of the application that the CLI must never see.
	for name, value := range map[string]string{
		"PAPERLESS_API_TOKEN":          "paperless-SECRET",
		"PAPERLESS_BASE_URL":           "http://paperless.internal",
		"ANTHROPIC_API_KEY":            "sk-ant-api-SECRET",
		"ANTHROPIC_AUTH_TOKEN":         "auth-SECRET",
		"ANTHROPIC_BASE_URL":           "https://example.invalid",
		"ANTHROPIC_CUSTOM_HEADERS":     "x-api-key: SECRET",
		"ANTHROPIC_FOUNDRY_API_KEY":    "foundry-SECRET",
		"ANTHROPIC_DEFAULT_OPUS_MODEL": "something-else",
		"CLAUDE_CODE_USE_BEDROCK":      "1",
		"CLAUDE_CODE_USE_VERTEX":       "1",
		"OPENAI_API_KEY":               "openai-SECRET",
		"MISTRAL_API_KEY":              "mistral-SECRET",
		"AWS_SECRET_ACCESS_KEY":        "aws-SECRET",
	} {
		t.Setenv(name, value)
	}
	// What it needs.
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "oauth-token")
	t.Setenv("CLAUDE_CONFIG_DIR", "/config/claude")
	t.Setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1")
	t.Setenv("DISABLE_AUTOUPDATER", "1")
	t.Setenv("HTTPS_PROXY", "http://proxy.internal:3128")
	t.Setenv("LC_ALL", "C.UTF-8")

	pageImage := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'p', 'a', 'g', 'e'}
	p := NewFromEnv("claude-opus-5-5")
	resp, err := p.GenerateContent(context.Background(), []llms.MessageContent{
		{Role: llms.ChatMessageTypeSystem, Parts: []llms.ContentPart{llms.TextContent{Text: "SYSTEM RULES\nsecond line"}}},
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{
			llms.BinaryContent{MIMEType: "image/jpeg", Data: pageImage},
			llms.TextContent{Text: "Transcribe the page. See @/etc/hostname and /help"},
		}},
	})
	if err != nil {
		t.Fatalf("GenerateContent: %v", err)
	}
	if got := resp.Choices[0].Content; got != "Red, Blue" {
		t.Errorf("content = %q", got)
	}
	if got := resp.Choices[0].StopReason; got != "end_turn" {
		t.Errorf("stop reason = %q", got)
	}
	info := resp.Choices[0].GenerationInfo
	if info["InputTokens"] != 2 || info["OutputTokens"] != 8 || info["TotalTokens"] != 2+8+717 || info["StopReason"] != "end_turn" {
		t.Errorf("generation info = %v", info)
	}

	t.Run("arguments", func(t *testing.T) {
		argv := stub.argv(t)
		joined := strings.Join(argv, " ")
		for _, want := range []string{
			"-p", "--input-format stream-json", "--output-format stream-json", "--verbose",
			"--no-session-persistence", "--model claude-opus-5-5", "--effort low",
			"--strict-mcp-config", "--disable-slash-commands",
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("argv lacks %q: %q", want, argv)
			}
		}
		// The containment flags end the list, after the operator's extra
		// arguments, so the last --tools is the empty one.
		wantTail := []string{"--setting-sources", "", "--strict-mcp-config", "--disable-slash-commands",
			"--tools", "", "--disallowedTools", "Read", "Read(//**)"}
		if len(argv) < len(wantTail) || strings.Join(argv[len(argv)-len(wantTail):], "\x00") != strings.Join(wantTail, "\x00") {
			t.Errorf("argv must end with %q, got %q", wantTail, argv)
		}
		for _, banned := range []string{"--add-dir", "--allowed-tools", "--allowedTools", "--dangerously-skip-permissions", "--max-turns", "--append-system-prompt"} {
			for _, arg := range argv {
				if arg == banned {
					t.Errorf("argv must not contain %s: %q", banned, argv)
				}
			}
		}
		var system string
		for i, arg := range argv {
			if arg == "--system-prompt" && i+1 < len(argv) {
				system = argv[i+1]
			}
		}
		if !strings.HasPrefix(system, "You are running as a non-interactive document-processing backend") ||
			!strings.HasSuffix(system, "\n\nSYSTEM RULES\nsecond line") {
			t.Errorf("system prompt = %q", system)
		}
	})

	t.Run("stdin", func(t *testing.T) {
		stdin := stub.read(t, "stdin")
		if strings.Count(stdin, "\n") != 1 || !strings.HasSuffix(stdin, "\n") {
			t.Fatalf("stdin must be exactly one newline-terminated line, got %d bytes", len(stdin))
		}
		var msg struct {
			Type           string `json:"type"`
			ClientComposed bool   `json:"client_composed"`
			Message        struct {
				Role    string `json:"role"`
				Content []struct {
					Type   string `json:"type"`
					Text   string `json:"text"`
					Source struct {
						Type      string `json:"type"`
						MediaType string `json:"media_type"`
						Data      string `json:"data"`
					} `json:"source"`
				} `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal([]byte(stdin), &msg); err != nil {
			t.Fatalf("stdin is not JSON: %v", err)
		}
		if msg.Type != "user" || msg.Message.Role != "user" {
			t.Errorf("message type/role = %q/%q", msg.Type, msg.Message.Role)
		}
		if !msg.ClientComposed {
			t.Error("client_composed must be true, or the CLI expands @path mentions into file contents")
		}
		if len(msg.Message.Content) != 2 {
			t.Fatalf("want an image block and a text block, got %d blocks", len(msg.Message.Content))
		}
		image, text := msg.Message.Content[0], msg.Message.Content[1]
		if image.Type != "image" || image.Source.Type != "base64" || image.Source.MediaType != "image/jpeg" ||
			image.Source.Data != base64.StdEncoding.EncodeToString(pageImage) {
			t.Errorf("image block = %+v", image)
		}
		if text.Type != "text" || text.Text != "Transcribe the page. See @/etc/hostname and /help" {
			t.Errorf("text block = %+v", text)
		}
		if strings.Contains(stdin, "SYSTEM RULES") {
			t.Error("system text must not be part of the user message")
		}
	})

	t.Run("environment", func(t *testing.T) {
		env := map[string]string{}
		for _, line := range strings.Split(stub.read(t, "env"), "\n") {
			if key, value, ok := strings.Cut(line, "="); ok {
				env[key] = value
			}
		}
		for key, value := range env {
			if strings.Contains(value, "SECRET") {
				t.Errorf("secret leaked into the CLI environment: %s", key)
			}
			if strings.HasPrefix(key, "PAPERLESS_") || strings.HasPrefix(key, "ANTHROPIC_") ||
				strings.HasPrefix(key, "OPENAI_") || strings.HasPrefix(key, "CLAUDE_CODE_USE_") {
				t.Errorf("variable must not reach the CLI: %s", key)
			}
			// PWD, SHLVL, _ and OLDPWD are set by the shell that runs the stub.
			shellOwn := key == "PWD" || key == "SHLVL" || key == "_" || key == "OLDPWD"
			if !shellOwn && !envAllowList[key] && !strings.HasPrefix(key, "LC_") {
				t.Errorf("variable outside the allow-list reached the CLI: %s", key)
			}
		}
		for key, want := range map[string]string{
			"CLAUDE_CODE_OAUTH_TOKEN":                  "oauth-token",
			"CLAUDE_CONFIG_DIR":                        "/config/claude",
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
			"DISABLE_AUTOUPDATER":                      "1",
			"HTTPS_PROXY":                              "http://proxy.internal:3128",
			"LC_ALL":                                   "C.UTF-8",
			"PATH":                                     os.Getenv("PATH"),
			"HOME":                                     os.Getenv("HOME"),
		} {
			if env[key] != want {
				t.Errorf("CLI environment %s = %q, want %q", key, env[key], want)
			}
		}
	})

	t.Run("working directory", func(t *testing.T) {
		cwd := strings.TrimSpace(stub.read(t, "cwd"))
		own, _ := os.Getwd()
		if cwd == own || cwd == "" {
			t.Errorf("the CLI must not run in the application's directory, ran in %q", cwd)
		}
		if !strings.Contains(filepath.Base(cwd), "paperless-gpt-claude-") {
			t.Errorf("unexpected working directory %q", cwd)
		}
		if listing := strings.TrimSpace(stub.read(t, "cwdls")); listing != "" {
			t.Errorf("the working directory must be empty, it held: %q", listing)
		}
		if _, err := os.Stat(cwd); !os.IsNotExist(err) {
			t.Errorf("working directory %s was not removed (err=%v)", cwd, err)
		}
	})

	t.Run("no image file is written", func(t *testing.T) {
		matches, _ := filepath.Glob(filepath.Join(os.TempDir(), "paperless-gpt-cc-*"))
		if len(matches) > 0 {
			t.Errorf("temp image files exist: %v", matches)
		}
	})
}

// Each working directory is used by one call only.
func TestGenerateContent_WorkingDirectoryPerCall(t *testing.T) {
	stub := fakeCLI(t, printFixture(t, "success_text", "0"))
	p := NewFromEnv("haiku")
	seen := map[string]bool{}
	for range 3 {
		if _, err := p.Call(context.Background(), "hi"); err != nil {
			t.Fatal(err)
		}
		seen[strings.TrimSpace(stub.read(t, "cwd"))] = true
	}
	if len(seen) != 3 {
		t.Errorf("want 3 distinct working directories, got %v", seen)
	}
}

// The CLI's result is mapped to the error classes. The outputs are recorded
// from the real CLI (see fixture); the last cases cover messages that could
// not be produced on demand, with the wording the CLI binary contains.
func TestGenerateContent_ResultClasses(t *testing.T) {
	result := func(fields string) string {
		return `{"type":"system","subtype":"init","tools":[],"mcp_servers":[]}` + "\n" +
			`{"type":"result","subtype":"success",` + fields + `}`
	}
	echo := func(output, exitCode string) string {
		return "cat <<'STUB_EOF'\n" + output + "\nSTUB_EOF\nexit " + exitCode
	}

	tests := []struct {
		name     string
		body     func(t *testing.T) string
		want     error
		contains string
	}{
		{name: "recorded: not logged in", want: llmerrors.ErrAccount, contains: "Not logged in",
			body: func(t *testing.T) string { return printFixture(t, "not_logged_in", "1") }},
		{name: "recorded: invalid or expired token", want: llmerrors.ErrAccount, contains: "401 OAuth access token is invalid",
			body: func(t *testing.T) string { return printFixture(t, "invalid_token", "1") }},
		{name: "recorded: model not found", want: llmerrors.ErrAccount, contains: "issue with the selected model",
			body: func(t *testing.T) string { return printFixture(t, "model_not_found", "1") }},
		{name: "recorded: output token limit reached", want: llmerrors.ErrTruncated, contains: "output token maximum",
			body: func(t *testing.T) string { return printFixture(t, "max_output_tokens", "1") }},

		{name: "usage limit of the subscription", want: llmerrors.ErrAccount, contains: "session limit",
			body: func(*testing.T) string {
				return echo(result(`"is_error":true,"api_error_status":429,"result":"You've hit your session limit · resets 3pm"`), "1")
			}},
		{name: "usage limit without a status (older CLI)", want: llmerrors.ErrAccount,
			body: func(*testing.T) string {
				return echo(result(`"is_error":true,"result":"You've hit your usage limit"`), "1")
			}},
		{name: "out of extra usage", want: llmerrors.ErrAccount,
			body: func(*testing.T) string {
				return echo(result(`"is_error":true,"api_error_status":429,"result":"You're out of extra usage"`), "1")
			}},
		{name: "credit balance", want: llmerrors.ErrAccount,
			body: func(*testing.T) string {
				return echo(result(`"is_error":true,"api_error_status":400,"result":"Credit balance is too low"`), "1")
			}},
		{name: "account on hold", want: llmerrors.ErrAccount,
			body: func(*testing.T) string {
				return echo(result(`"is_error":true,"api_error_status":403,"result":"Your account is on hold and can't use Claude Code."`), "1")
			}},
		{name: "plain rate limit", want: llmerrors.ErrTransient,
			body: func(*testing.T) string {
				return echo(result(`"is_error":true,"api_error_status":429,"result":"API Error: Request rejected (429)"`), "1")
			}},
		{name: "overloaded", want: llmerrors.ErrTransient,
			body: func(*testing.T) string {
				return echo(result(`"is_error":true,"api_error_status":529,"result":"API Error: Repeated 529 Overloaded errors"`), "1")
			}},
		{name: "server error", want: llmerrors.ErrTransient,
			body: func(*testing.T) string {
				return echo(result(`"is_error":true,"api_error_status":500,"result":"API Error: 500 Internal server error"`), "1")
			}},
		{name: "connection error without a status", want: llmerrors.ErrTransient,
			body: func(*testing.T) string {
				return echo(result(`"is_error":true,"result":"API Error: Connection error."`), "1")
			}},
		{name: "invalid request has no class", contains: "Prompt is too long",
			body: func(*testing.T) string {
				return echo(result(`"is_error":true,"api_error_status":400,"result":"Prompt is too long"`), "1")
			}},

		{name: "stop reason max_tokens on a successful result", want: llmerrors.ErrTruncated,
			body: func(*testing.T) string {
				return echo(result(`"is_error":false,"num_turns":1,"stop_reason":"max_tokens","result":"first half of the pa"`), "0")
			}},
		{name: "stop reason refusal", want: llmerrors.ErrRefused,
			body: func(*testing.T) string {
				return echo(result(`"is_error":false,"num_turns":1,"stop_reason":"refusal","result":""`), "0")
			}},
		{name: "answer continued after the output limit", want: llmerrors.ErrTruncated, contains: "only the last part",
			body: func(*testing.T) string {
				return echo(`{"type":"system","subtype":"init","tools":[],"mcp_servers":[]}`+"\n"+
					`{"type":"assistant","message":{"content":[{"type":"text","text":"1 2 3 "}]}}`+"\n"+
					`{"type":"user","isSynthetic":true,"message":{"role":"user","content":[{"type":"text","text":"Output token limit hit. Resume directly"}]}}`+"\n"+
					`{"type":"assistant","message":{"content":[{"type":"text","text":"4 5 6"}]}}`+"\n"+
					`{"type":"result","subtype":"success","is_error":false,"num_turns":2,"stop_reason":"end_turn","result":"4 5 6"}`, "0")
			}},
		{name: "empty result", want: llmerrors.ErrNoText,
			body: func(*testing.T) string {
				return echo(result(`"is_error":false,"num_turns":1,"stop_reason":"end_turn","result":" \n"`), "0")
			}},
		{name: "error subtype has no class", contains: "error_during_execution",
			body: func(*testing.T) string {
				return echo(`{"type":"system","subtype":"init","tools":[],"mcp_servers":[]}`+"\n"+
					`{"type":"result","subtype":"error_during_execution","is_error":false,"errors":["something broke"]}`, "0")
			}},

		{name: "no JSON, login message on stderr", want: llmerrors.ErrAccount,
			body: func(*testing.T) string { return "echo 'Not logged in · Please run /login' >&2; exit 1" }},
		{name: "no JSON, unknown failure has no class", contains: "boom",
			body: func(*testing.T) string { return "echo 'boom' >&2; exit 2" }},
		{name: "killed by a signal that was not ours", want: llmerrors.ErrTransient,
			body: func(*testing.T) string { return "kill -KILL $$" }},
		{name: "exit 0 without any output", contains: "without a result message",
			body: func(*testing.T) string { return "exit 0" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeCLI(t, tt.body(t))
			resp, err := NewFromEnv("haiku").GenerateContent(context.Background(), humanParts(llms.TextContent{Text: "hi"}))
			if resp != nil {
				t.Errorf("no response may be returned, got %+v", resp.Choices[0])
			}
			assertClass(t, err, tt.want)
			if tt.contains != "" && !strings.Contains(err.Error(), tt.contains) {
				t.Errorf("error %q does not contain %q", err, tt.contains)
			}
			if strings.HasPrefix(tt.name, "recorded") {
				var cliErr *CLIError
				if !errors.As(err, &cliErr) {
					t.Errorf("expected a *CLIError in the chain, got %T: %v", err, err)
				}
			}
		})
	}
}

// A missing binary is a configuration problem: nothing about the document,
// and retrying cannot help.
func TestGenerateContent_MissingBinary(t *testing.T) {
	t.Setenv("CLAUDE_CODE_BINARY", filepath.Join(t.TempDir(), "no-such-claude"))
	_, err := NewFromEnv("haiku").Call(context.Background(), "hi")
	assertClass(t, err, llmerrors.ErrAccount)
	if !strings.Contains(err.Error(), "could not be started") {
		t.Errorf("unexpected error: %v", err)
	}
}

// The provider refuses an answer from a run that had a tool or an MCP server,
// or in which the model tried to call a tool, and stops the run as soon as the
// CLI says so.
func TestGenerateContent_ContainmentIsChecked(t *testing.T) {
	t.Run("tools listed at start: stopped before the answer", func(t *testing.T) {
		stub := fakeCLI(t, `echo '{"type":"system","subtype":"init","tools":["Read"],"mcp_servers":[]}'
sleep 20
echo finished > "$rec/finished"
echo '{"type":"result","subtype":"success","is_error":false,"num_turns":1,"result":"contents of a file"}'`)
		start := time.Now()
		resp, err := NewFromEnv("haiku").GenerateContent(context.Background(), humanParts(llms.TextContent{Text: "hi"}))
		if resp != nil || err == nil || !strings.Contains(err.Error(), "1 tool(s)") {
			t.Fatalf("resp=%v err=%v", resp, err)
		}
		assertClass(t, err, nil)
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Errorf("the run was not stopped early: %s", elapsed)
		}
		if _, statErr := os.Stat(filepath.Join(stub.dir, "finished")); statErr == nil {
			t.Error("the CLI was allowed to finish")
		}
	})

	bodies := map[string]string{
		"MCP server listed": `echo '{"type":"system","subtype":"init","tools":[],"mcp_servers":[{"name":"files","status":"connected"}]}'
echo '{"type":"result","subtype":"success","is_error":false,"num_turns":1,"result":"x"}'`,
		"tool call attempted": `echo '{"type":"system","subtype":"init","tools":[],"mcp_servers":[]}'
echo '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/etc/hostname"}}]}}'
echo '{"type":"result","subtype":"success","is_error":false,"num_turns":1,"result":"x"}'`,
		"permission denial reported": `echo '{"type":"system","subtype":"init","tools":[],"mcp_servers":[]}'
echo '{"type":"result","subtype":"success","is_error":false,"num_turns":1,"result":"x","permission_denials":[{"tool_name":"Read"}]}'`,
		"no session start message": `echo '{"type":"result","subtype":"success","is_error":false,"num_turns":1,"result":"x"}'`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			fakeCLI(t, body)
			resp, err := NewFromEnv("haiku").GenerateContent(context.Background(), humanParts(llms.TextContent{Text: "hi"}))
			if resp != nil || err == nil {
				t.Fatalf("the answer must be discarded: resp=%v err=%v", resp, err)
			}
			assertClass(t, err, nil)
		})
	}
}

func TestBuildRequest_RejectsWhatCannotBeSent(t *testing.T) {
	if _, err := buildRequest(nil); err == nil {
		t.Error("an empty message list must be rejected")
	}
	if _, err := buildRequest(humanParts(llms.BinaryContent{MIMEType: "application/pdf", Data: []byte("%PDF")})); err == nil ||
		!strings.Contains(err.Error(), "unsupported media type") {
		t.Errorf("a PDF part must be rejected, got %v", err)
	}
	if _, err := buildRequest(humanParts(llms.ToolCall{ID: "1"})); err == nil {
		t.Error("an unsupported part must be rejected")
	}
	req, err := buildRequest(humanParts(llms.BinaryContent{Data: []byte("x")}, llms.TextContent{Text: "ocr"}))
	if err != nil || !strings.Contains(string(req.stdin), `"media_type":"image/jpeg"`) {
		t.Errorf("a part without a MIME type is sent as JPEG: %s, %v", req.stdin, err)
	}
}

// The token usage of every run that produced a result is reported once,
// including a run that ended in an error after using tokens.
func TestGenerateContent_ReportsUsage(t *testing.T) {
	var records []llmusage.Record
	collect := func(record llmusage.Record) { records = append(records, record) }

	fakeCLI(t, printFixture(t, "success_image", "0"))
	p := NewFromEnv("haiku").WithUsage("ocr", collect)
	if _, err := p.GenerateContent(context.Background(), humanParts(llms.TextContent{Text: "hi"})); err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Fatalf("want 1 usage record, got %d", len(records))
	}
	got := records[0]
	if got.Duration <= 0 {
		t.Error("duration must be set")
	}
	got.Duration = 0
	want := llmusage.Record{Provider: "claudecode", Model: "claude-haiku-5-5", Purpose: "ocr",
		InputTokens: 2, OutputTokens: 8, CacheCreationInputTokens: 717, StopReason: "end_turn"}
	if got != want {
		t.Errorf("usage record = %+v, want %+v", got, want)
	}

	records = nil
	fakeCLI(t, printFixture(t, "max_output_tokens", "1"))
	_, err := NewFromEnv("haiku").WithUsage("classification", collect).Call(context.Background(), "hi")
	assertClass(t, err, llmerrors.ErrTruncated)
	if len(records) != 1 || records[0].OutputTokens != 256 || records[0].Purpose != "classification" {
		t.Errorf("a truncated run must report what it used, got %+v", records)
	}

	records = nil
	fakeCLI(t, "echo boom >&2; exit 2")
	_, _ = NewFromEnv("haiku").WithUsage("ocr", collect).Call(context.Background(), "hi")
	if len(records) != 0 {
		t.Errorf("a run without a result must report nothing, got %+v", records)
	}
}

func TestNewFromEnv_Defaults(t *testing.T) {
	t.Setenv("CLAUDE_CODE_TIMEOUT", "")
	p := NewFromEnv("")
	if p.Model() != defaultModel || p.timeout != defaultTimeout || !p.ClassifiesErrors() || p.ProviderName() != "claudecode" {
		t.Errorf("unexpected defaults: %+v", p)
	}
	t.Setenv("CLAUDE_CODE_TIMEOUT", "45s")
	if got := NewFromEnv("opus").timeout; got != 45*time.Second {
		t.Errorf("timeout = %s", got)
	}
}

func TestCheckAuthAndVersion(t *testing.T) {
	stub := fakeCLI(t, `case "$1" in
  --version) echo '2.1.282 (Claude Code)';;
  auth) echo '{"loggedIn":true,"authMethod":"claude.ai","email":"user@example.com"}';;
esac`)
	t.Setenv("PAPERLESS_API_TOKEN", "paperless-SECRET")
	v, err := Version(context.Background())
	if err != nil || v != "2.1.282 (Claude Code)" {
		t.Fatalf("Version = %q, %v", v, err)
	}
	st, err := CheckAuth(context.Background())
	if err != nil || !st.LoggedIn || st.Email != "user@example.com" {
		t.Fatalf("CheckAuth = %+v, %v", st, err)
	}
	if _, err := LookPath(); err != nil {
		t.Fatalf("LookPath: %v", err)
	}
	if strings.Contains(stub.read(t, "env"), "SECRET") {
		t.Error("probes must run with the allow-listed environment too")
	}
}

func TestCheckAuth_NotLoggedInNonZeroExit(t *testing.T) {
	fakeCLI(t, `echo '{"loggedIn":false}'; exit 1`)
	st, err := CheckAuth(context.Background())
	if err != nil {
		t.Fatalf("not-logged-in must be a status, not an error: %v", err)
	}
	if st.LoggedIn {
		t.Fatal("expected LoggedIn=false")
	}
}

func TestChildEnv_IsAnAllowList(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "x")
	t.Setenv("PAPERLESS_API_TOKEN", "x")
	t.Setenv("SOME_NEW_SECRET", "x")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "y")
	t.Setenv("CLAUDE_CONFIG_DIR", "/z")
	t.Setenv("LC_CTYPE", "C.UTF-8")
	env := "\n" + strings.Join(childEnv(), "\n") + "\n"
	for _, banned := range []string{"ANTHROPIC_API_KEY=", "PAPERLESS_API_TOKEN=", "SOME_NEW_SECRET="} {
		if strings.Contains(env, "\n"+banned) {
			t.Errorf("%s must not be passed", banned)
		}
	}
	for _, keep := range []string{"CLAUDE_CODE_OAUTH_TOKEN=y", "CLAUDE_CONFIG_DIR=/z", "LC_CTYPE=C.UTF-8"} {
		if !strings.Contains(env, "\n"+keep+"\n") {
			t.Errorf("%s must be passed", keep)
		}
	}
}
