package claudecode

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tmc/langchaingo/llms"
)

// fakeCLI writes an executable shell script standing in for the claude binary,
// points CLAUDE_CODE_BINARY at it and returns the paths where it records argv
// and stdin. body is the shell snippet that produces the CLI's stdout.
func fakeCLI(t *testing.T, body string) (argsFile, stdinFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args")
	stdinFile = filepath.Join(dir, "stdin")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > " + argsFile + "\n" +
		"cat > " + stdinFile + "\n" +
		body + "\n"
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CODE_BINARY", bin)
	return argsFile, stdinFile
}

func TestGenerateContent_SuccessPassesArgsAndPrompt(t *testing.T) {
	argsFile, stdinFile := fakeCLI(t, `echo '{"type":"result","subtype":"success","is_error":false,"result":"OK","usage":{"input_tokens":5,"output_tokens":1}}'`)
	t.Setenv("CLAUDE_CODE_EFFORT", "low")
	t.Setenv("ANTHROPIC_API_KEY", "must-be-scrubbed")

	p := NewFromEnv("sonnet")
	resp, err := p.GenerateContent(context.Background(), []llms.MessageContent{
		{Role: llms.ChatMessageTypeSystem, Parts: []llms.ContentPart{llms.TextContent{Text: "SYSTEM RULES"}}},
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{
			llms.BinaryContent{MIMEType: "image/jpeg", Data: []byte("not-really-a-jpeg")},
			llms.TextContent{Text: "Transcribe the page."},
		}},
	})
	if err != nil {
		t.Fatalf("GenerateContent: %v", err)
	}
	if got := resp.Choices[0].Content; got != "OK" {
		t.Fatalf("content = %q, want OK", got)
	}
	if resp.Choices[0].GenerationInfo["TotalTokens"] != 6 {
		t.Fatalf("TotalTokens = %v, want 6", resp.Choices[0].GenerationInfo["TotalTokens"])
	}

	args, _ := os.ReadFile(argsFile)
	checkRecordedArgv(t, strings.Split(strings.TrimSpace(string(args)), "\n"))

	stdin, _ := os.ReadFile(stdinFile)
	checkRecordedStdin(t, string(stdin))
}

// checkRecordedArgv verifies the flags a headless call passes to the CLI.
func checkRecordedArgv(t *testing.T, argv []string) {
	t.Helper()
	joined := strings.Join(argv, " ")
	for _, want := range []string{"-p", "--output-format json", "--no-session-persistence", "--max-turns 8", "--model sonnet", "--effort low", "--tools Read", "--allowed-tools Read", "--add-dir " + os.TempDir()} {
		if !strings.Contains(joined, want) {
			t.Errorf("argv missing %q: %s", want, joined)
		}
	}
	// System text rides on --append-system-prompt together with the backend preamble.
	var sys string
	for i, a := range argv {
		if a == "--append-system-prompt" && i+1 < len(argv) {
			sys = argv[i+1]
		}
	}
	if sys == "" {
		t.Fatalf("no --append-system-prompt in argv: %s", joined)
	}
	// The fake records argv one entry per line, so a multi-line value is split;
	// check the first line carries the backend preamble and that the rest of the
	// recorded argv carries the caller's system text.
	if !strings.Contains(sys, "document-processing backend") {
		t.Errorf("system prompt does not start with backend preamble: %q", sys)
	}
	if !strings.Contains(joined, "SYSTEM RULES") {
		t.Errorf("caller system text not passed: %s", joined)
	}
	// Variadic flags must be last so the CLI cannot swallow values as tool names.
	if argv[len(argv)-2] != "--allowed-tools" || argv[len(argv)-1] != "Read" {
		t.Errorf("argv must end with --allowed-tools Read, got %v", argv[len(argv)-2:])
	}

}

// checkRecordedStdin verifies the prompt a headless call sends on stdin.
func checkRecordedStdin(t *testing.T, stdin string) {
	t.Helper()
	if !strings.Contains(stdin, "Read the image file at ") || !strings.Contains(stdin, ".jpg") {
		t.Errorf("stdin lacks image reference: %q", stdin)
	}
	if !strings.Contains(stdin, "Transcribe the page.") {
		t.Errorf("stdin lacks user text: %q", stdin)
	}
	if strings.Contains(stdin, "SYSTEM RULES") {
		t.Errorf("system text must not be in stdin prompt: %q", stdin)
	}
	// Temp image is removed after the call.
	line := strings.SplitN(stdin, "\n", 2)[0]
	path := strings.TrimSuffix(strings.TrimPrefix(line, "Read the image file at "), " and use its contents to answer.")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("temp image %s not cleaned up (err=%v)", path, err)
	}
}

func TestGenerateContent_CLIErrorIsSurfaced(t *testing.T) {
	fakeCLI(t, `echo '{"type":"result","subtype":"error_during_execution","is_error":true,"result":"Not logged in · Please run /login"}'; exit 1`)
	p := NewFromEnv("")
	_, err := p.Call(context.Background(), "hi")
	if err == nil {
		t.Fatal("expected error")
	}
	var cliErr *CLIError
	if !errorsAs(err, &cliErr) {
		t.Fatalf("expected *CLIError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "Not logged in") {
		t.Fatalf("error should carry CLI message: %v", err)
	}
	if p.Model() != defaultModel {
		t.Fatalf("empty model should default to %q, got %q", defaultModel, p.Model())
	}
}

func TestGenerateContent_NonJSONFailure(t *testing.T) {
	fakeCLI(t, `echo 'boom' >&2; exit 2`)
	p := NewFromEnv("sonnet")
	_, err := p.Call(context.Background(), "hi")
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected stderr in error, got %v", err)
	}
}

func TestCheckAuthAndVersion(t *testing.T) {
	fakeCLI(t, `case "$1" in
  --version) echo '2.1.282 (Claude Code)';;
  auth) echo '{"loggedIn":true,"authMethod":"claude.ai","email":"user@example.com"}';;
esac`)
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

func TestCleanEnvScrubsAPIKeyKeepsOAuth(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "x")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "y")
	t.Setenv("CLAUDE_CONFIG_DIR", "/z")
	env := strings.Join(cleanEnv(), "\n")
	if strings.Contains(env, "ANTHROPIC_API_KEY=") {
		t.Error("ANTHROPIC_API_KEY must be scrubbed")
	}
	for _, keep := range []string{"CLAUDE_CODE_OAUTH_TOKEN=y", "CLAUDE_CONFIG_DIR=/z"} {
		if !strings.Contains(env, keep) {
			t.Errorf("%s must be kept", keep)
		}
	}
}

// errorsAs is a tiny local wrapper so the test file doesn't need the errors
// import juggling for a single call.
func errorsAs(err error, target **CLIError) bool {
	for err != nil {
		if e, ok := err.(*CLIError); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
