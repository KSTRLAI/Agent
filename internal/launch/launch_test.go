package launch

import (
	"slices"
	"strings"
	"testing"
)

func TestClaude(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "real-key")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "real-token")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "real-oauth")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "outer")
	tool, _ := Find("claude")
	tool.binary = "true"
	if tool.Path() == "" {
		t.Skip("needs a program named true")
	}
	cmd, err := tool.Command(Params{Base: "http://127.0.0.1:1", Model: "m", Ctx: 65536, Lite: true, Args: []string{"-p", "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	env := strings.Join(cmd.Env, "\n")
	for _, secret := range []string{"real-", "outer", "CLAUDECODE="} {
		if strings.Contains(env, secret) {
			t.Errorf("%q leaked into the tool's environment", secret)
		}
	}
	for _, want := range []string{"ANTHROPIC_BASE_URL=http://127.0.0.1:1", "ANTHROPIC_AUTH_TOKEN=corral", "ANTHROPIC_API_KEY=", "ANTHROPIC_DEFAULT_HAIKU_MODEL=m", "CLAUDE_CODE_MAX_CONTEXT_TOKENS=65536"} {
		if !slices.Contains(cmd.Env, want) {
			t.Errorf("missing %s", want)
		}
	}
	if a := cmd.Args; !slices.Contains(a, LiteTools) || a[len(a)-1] != "hi" {
		t.Error(a)
	}
}

func TestShellQuote(t *testing.T) {
	if q := shellQuote(`it's $HOME`); q != `'it'\''s $HOME'` {
		t.Error(q)
	}
}
