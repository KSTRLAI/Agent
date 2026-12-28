package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"text/template"
	"time"

	"github.com/kstrlai/agent/internal/api"
)

// RawJSON prints as compact JSON inside a template.
type RawJSON json.RawMessage

func (r RawJSON) String() string { return string(r) }

var funcs = template.FuncMap{
	"json":        func(v any) string { b, _ := json.Marshal(v); return string(b) },
	"currentDate": func(...string) string { return time.Now().Format("2006-01-02") },
	"yesterdayDate": func(...string) string {
		return time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	},
	"toTypeScriptType": func(any) string { return "any" },
}

func parseTemplate(t string) (*template.Template, error) {
	if !strings.Contains(t, ".Response") && !strings.Contains(t, ".Messages") {
		t += "{{ .Response }}"
	}
	return template.New("prompt").Option("missingkey=zero").Funcs(funcs).Parse(t)
}

// ValidateTemplate checks Go-syntax templates; Jinja ones are left to the engine.
func ValidateTemplate(t string) error {
	if strings.Contains(t, "{%") {
		return nil
	}
	if _, err := parseTemplate(t); err != nil {
		return fmt.Errorf("invalid template: %w", err)
	}
	return nil
}

// cutMark stands in for the reply being generated; text from it on is dropped.
const cutMark = "\x00\x01reply\x01\x00"

// Render turns a conversation into a prompt with a Go-syntax template.
func Render(text string, msgs []api.Message, think api.Think) (string, error) {
	t, err := parseTemplate(text)
	if err != nil {
		return "", fmt.Errorf("invalid template: %w", err)
	}
	var b strings.Builder
	exec := func(v map[string]any) error {
		v["Think"], v["ThinkLevel"], v["IsThinkSet"] = think.On, think.Level, think.Set
		return t.Execute(&b, v)
	}
	if strings.Contains(text, ".Messages") {
		var system []string
		for _, m := range msgs {
			if m.Role == "system" {
				system = append(system, m.Content)
			}
		}
		if err := exec(map[string]any{"System": strings.Join(system, "\n\n"), "Messages": msgs, "Tools": nil, "Response": cutMark}); err != nil {
			return "", err
		}
		s, _, _ := strings.Cut(b.String(), cutMark)
		return s, nil
	}

	// Older templates render one system/prompt/response turn at a time.
	var system, prompt, response string
	flush := func() error {
		err := exec(map[string]any{"System": system, "Prompt": prompt, "Response": response})
		system, prompt, response = "", "", ""
		return err
	}
	for _, m := range msgs {
		var err error
		switch m.Role {
		case "system":
			if prompt != "" || response != "" {
				err = flush()
			}
			system = m.Content
		case "assistant":
			response += m.Content
		default:
			if response != "" {
				err = flush()
			}
			if prompt != "" {
				prompt += "\n\n"
			}
			prompt += m.Content
		}
		if err != nil {
			return "", err
		}
	}
	response += cutMark // also continues a trailing assistant message
	if err := flush(); err != nil {
		return "", err
	}
	s, _, _ := strings.Cut(b.String(), cutMark)
	return s, nil
}
