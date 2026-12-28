// Package launch points coding agents at local models. Everything is passed
// through environment variables and flags for that one run, so the tools' own
// configuration files and logins are left untouched.
package launch

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Params describe one launch.
type Params struct {
	Base  string // server URL, without a trailing slash
	Key   string // API key, or "" for a local server
	Model string
	Ctx   int  // context the server gives the model
	Lite  bool // trim the tool's own prompt for small models
	Args  []string
}

func (p Params) key() string {
	if p.Key != "" {
		return p.Key
	}
	return "corral" // clients insist on something; a local server ignores it
}

// Integration is a tool that can run on local models.
type Integration struct {
	Name        string   `json:"name"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Install     []string `json:"install"` // command that installs it
	URL         string   `json:"url"`

	binary string
	// build returns the environment to set ("" values blank a variable) and the
	// full argument list.
	build func(Params) (map[string]string, []string)
	drop  func(name string) bool // inherited variables to remove
}

// Integrations lists the supported tools.
func Integrations() []Integration { return integrations }

// Find looks a tool up by name.
func Find(name string) (Integration, bool) {
	i := slices.IndexFunc(integrations, func(i Integration) bool { return i.Name == strings.ToLower(name) })
	if i < 0 {
		return Integration{}, false
	}
	return integrations[i], true
}

var integrations = []Integration{
	{
		Name: "claude", Title: "Claude Code", Description: "Anthropic's agentic coding tool, on a local model",
		Install: claudeInstall(), URL: "https://code.claude.com/docs/en/quickstart",
		binary: "claude", build: claude,
		drop: claudeDrop,
	},
	{
		Name: "codex", Title: "Codex CLI", Description: "OpenAI's open-source coding agent",
		Install: []string{"npm", "install", "-g", "@openai/codex"}, URL: "https://developers.openai.com/codex/cli/",
		binary: "codex", build: codex,
	},
	{
		Name: "opencode", Title: "OpenCode", Description: "Open-source coding agent for the terminal",
		Install: []string{"npm", "install", "-g", "opencode-ai"}, URL: "https://opencode.ai",
		binary: "opencode", build: opencode,
	},
	{
		Name: "qwen", Title: "Qwen Code", Description: "Coding agent tuned for Qwen models",
		Install: []string{"npm", "install", "-g", "@qwen-code/qwen-code"}, URL: "https://github.com/QwenLM/qwen-code",
		binary: "qwen", build: qwen,
	},
	{
		Name: "copilot", Title: "Copilot CLI", Description: "GitHub's coding agent for the terminal",
		Install: []string{"npm", "install", "-g", "@github/copilot"}, URL: "https://github.com/features/copilot/cli/",
		binary: "copilot", build: copilot,
	},
	{
		Name: "aider", Title: "Aider", Description: "Pair programming in the terminal, with git commits",
		Install: []string{"python3", "-m", "pip", "install", "aider-chat"}, URL: "https://aider.chat",
		binary: "aider", build: aider,
	},
}

func claudeInstall() []string {
	if runtime.GOOS == "windows" {
		return []string{"powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", "irm https://claude.ai/install.ps1 | iex"}
	}
	return []string{"bash", "-c", "curl -fsSL https://claude.ai/install.sh | bash"}
}

// claudeDrop removes logins, which must not reach a model server, and the state
// of an enclosing Claude Code session, which would otherwise supply its own.
func claudeDrop(name string) bool {
	if strings.HasPrefix(name, "CLAUDE_CODE_OAUTH") {
		return true
	}
	_, remote := os.LookupEnv("CLAUDE_CODE_REMOTE")
	if os.Getenv("CLAUDECODE") == "" && !remote {
		return false
	}
	return name == "CLAUDECODE" || name == "CLAUDE_PID" || strings.HasPrefix(name, "CLAUDE_CODE_") || strings.HasPrefix(name, "CCR_")
}

// LiteTools is the minimum Claude Code needs to work on a codebase.
const LiteTools = "Bash,Read,Edit,Write"

const litePrompt = "You are a coding agent working in the user's terminal. Use the tools to read, edit and run things " +
	"instead of guessing. Use absolute paths. Read a file before editing it. Be brief, and say when you are done."

func claude(p Params) (map[string]string, []string) {
	env := map[string]string{
		"ANTHROPIC_BASE_URL":   p.Base,
		"ANTHROPIC_AUTH_TOKEN": p.key(),
		"ANTHROPIC_API_KEY":    "",
		// Keep this run on this server even if settings name another provider.
		"CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST": "1",
		"CLAUDE_CODE_USE_BEDROCK":              "",
		"CLAUDE_CODE_USE_VERTEX":               "",
		"CLAUDE_CODE_USE_FOUNDRY":              "",
		"ENABLE_CLAUDEAI_MCP_SERVERS":          "false",
		// Every tier, including background work and subagents, uses one model;
		// swapping models in and out of memory would be far slower.
		"ANTHROPIC_DEFAULT_OPUS_MODEL":   p.Model,
		"ANTHROPIC_DEFAULT_SONNET_MODEL": p.Model,
		"ANTHROPIC_DEFAULT_HAIKU_MODEL":  p.Model,
		"CLAUDE_CODE_SUBAGENT_MODEL":     p.Model,
		// A per-request header in the prompt would defeat prompt caching.
		"CLAUDE_CODE_ATTRIBUTION_HEADER":           "0",
		"CLAUDE_CODE_TOTAL_TOKENS_REMINDER":        "off",
		"CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS":   "1",
		"CLAUDE_CODE_AUTO_MODE_SERVER":             "0",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		// Local prompt processing can exceed the default request timeout.
		"API_TIMEOUT_MS": "3600000",
	}
	if p.Ctx > 0 {
		env["CLAUDE_CODE_MAX_CONTEXT_TOKENS"] = strconv.Itoa(p.Ctx)
		env["CLAUDE_CODE_MAX_OUTPUT_TOKENS"] = strconv.Itoa(min(p.Ctx/4, 32000))
		h := "X-Corral-Num-Ctx: " + strconv.Itoa(p.Ctx)
		if old := os.Getenv("ANTHROPIC_CUSTOM_HEADERS"); old != "" {
			h = old + "\n" + h
		}
		env["ANTHROPIC_CUSTOM_HEADERS"] = h
	}
	args := []string{"--model", p.Model}
	if p.Lite {
		args = append(args, "--tools", LiteTools, "--strict-mcp-config", "--system-prompt", litePrompt)
	}
	return env, append(args, p.Args...)
}

func codex(p Params) (map[string]string, []string) {
	q := strconv.Quote
	args := []string{
		"-c", `model_provider="corral"`,
		"-c", `model_providers.corral.name="Corral"`,
		"-c", "model_providers.corral.base_url=" + q(p.Base+"/v1"),
		"-c", `model_providers.corral.wire_api="responses"`,
		"-c", `model_providers.corral.env_key="CORRAL_CLIENT_KEY"`,
		"-c", `web_search="disabled"`,
	}
	if p.Ctx > 0 {
		args = append(args, "-c", "model_context_window="+strconv.Itoa(p.Ctx),
			"-c", "model_providers.corral.http_headers={X-Corral-Num-Ctx="+q(strconv.Itoa(p.Ctx))+"}")
	}
	args = append(args, "-m", p.Model)
	return map[string]string{"CORRAL_CLIENT_KEY": p.key()}, append(args, p.Args...)
}

func opencode(p Params) (map[string]string, []string) {
	model := map[string]any{"name": p.Model, "tool_call": true}
	if p.Ctx > 0 {
		model["limit"] = map[string]any{"context": p.Ctx, "output": min(p.Ctx/4, 32000)}
	}
	cfg, _ := json.Marshal(map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"model":   "corral/" + p.Model,
		// Titles and summaries would otherwise go to a hosted model.
		"small_model": "corral/" + p.Model,
		"provider": map[string]any{"corral": map[string]any{
			"npm": "@ai-sdk/openai-compatible", "name": "Corral",
			"options": map[string]any{"baseURL": p.Base + "/v1", "apiKey": p.key(), "headers": map[string]string{"X-Corral-Num-Ctx": strconv.Itoa(p.Ctx)}},
			"models":  map[string]any{p.Model: model},
		}},
	})
	return map[string]string{"OPENCODE_CONFIG_CONTENT": string(cfg)}, p.Args
}

func qwen(p Params) (map[string]string, []string) {
	return map[string]string{"OPENAI_API_KEY": p.key(), "OPENAI_BASE_URL": p.Base + "/v1", "OPENAI_MODEL": p.Model},
		append([]string{"--auth-type", "openai", "--model", p.Model}, p.Args...)
}

func copilot(p Params) (map[string]string, []string) {
	return map[string]string{
		"COPILOT_PROVIDER_BASE_URL": p.Base + "/v1", "COPILOT_PROVIDER_API_KEY": p.key(),
		"COPILOT_PROVIDER_WIRE_API": "responses", "COPILOT_MODEL": p.Model,
	}, append([]string{"--model", p.Model}, p.Args...)
}

func aider(p Params) (map[string]string, []string) {
	return map[string]string{"OPENAI_API_KEY": p.key(), "OPENAI_API_BASE": p.Base + "/v1"},
		append([]string{"--model", "openai/" + p.Model, "--no-show-model-warnings"}, p.Args...)
}

// Path returns the tool's executable, or "" when it is not installed.
func (i Integration) Path() string {
	if p, err := exec.LookPath(i.binary); err == nil {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	for _, d := range []string{".local/bin", ".claude/local", ".opencode/bin"} {
		p := filepath.Join(home, d, i.binary)
		if runtime.GOOS == "windows" {
			p += ".exe"
		}
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

// Command prepares the tool to run against p. Set its streams before starting.
func (i Integration) Command(p Params) (*exec.Cmd, error) {
	bin := i.Path()
	if bin == "" {
		return nil, fmt.Errorf("%s is not installed", i.Title)
	}
	env, args := i.build(p)
	cmd := exec.Command(bin, args...)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if _, ours := env[k]; !ours && (i.drop == nil || !i.drop(k)) {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	return cmd, nil
}

// EnvScript prints shell commands that set up the current shell, for running
// the tool by hand or from an IDE.
func (i Integration) EnvScript(p Params) string {
	env, args := i.build(p)
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "export %s=%s\n", k, shellQuote(env[k]))
	}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); i.drop != nil && i.drop(k) {
			if _, ours := env[k]; !ours {
				fmt.Fprintf(&b, "unset %s\n", k)
			}
		}
	}
	fmt.Fprintf(&b, "# then run: %s", i.binary)
	for _, a := range args {
		b.WriteString(" " + shellQuote(a))
	}
	return b.String() + "\n"
}

func shellQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\$`!*?[](){}<>|&;#~=%^,") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
