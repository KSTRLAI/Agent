package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kstrlai/agent/internal/activity"
	"github.com/kstrlai/agent/internal/api"
	"github.com/kstrlai/agent/internal/engine"
	"github.com/kstrlai/agent/internal/store"
)

// The engine speaks the OpenAI protocols itself, so these endpoints adjust the
// request, forward it, and watch the reply go by to measure it.

func openaiError(w http.ResponseWriter, err error) {
	code, typ := statusOf(err), "server_error"
	if code < 500 {
		typ = "invalid_request_error"
	}
	var ec any
	switch {
	case code == 404:
		ec = "model_not_found"
	default:
		var e *engine.Error
		if errors.As(err, &e) && e.ContextExceeded() {
			ec = "context_length_exceeded"
		}
	}
	writeJSON(w, code, map[string]any{"error": map[string]any{"message": err.Error(), "type": typ, "param": nil, "code": ec}})
}

// adapt applies the model's own defaults and smooths over what local chat
// templates cannot take.
func adapt(path string, m *store.Model, body map[string]any) {
	setDefault := func(k string, v any) {
		if body[k] == nil {
			body[k] = v
		}
	}
	for k, v := range m.Params {
		if name, ok := optionNames[k]; ok && k != "num_predict" {
			setDefault(name, v)
		}
	}
	body["timings_per_token"] = true

	think := api.Think{}
	if e, ok := body["reasoning_effort"].(string); ok {
		think, _ = api.ParseThink(e)
	}
	if rs, ok := body["reasoning"].(map[string]any); ok {
		if e, ok := rs["effort"].(string); ok {
			think, _ = api.ParseThink(e)
		}
	}
	if think.Set && m.CanThink() && !m.ThinkLevels() {
		setDefault("chat_template_kwargs", map[string]any{"enable_thinking": think.On, "thinking": think.On})
	}

	key := "messages"
	if path == "/v1/responses" {
		key = "input"
		if m.System != "" {
			setDefault("instructions", m.System)
		}
		// Only function tools can run here; hosted ones have no local equivalent.
		if tools, ok := body["tools"].([]any); ok {
			body["tools"] = slices.DeleteFunc(tools, func(t any) bool {
				d, ok := t.(map[string]any)
				return !ok || d["type"] != "function"
			})
		}
	}
	if tools, ok := body["tools"].([]any); ok {
		if len(tools) == 0 {
			delete(body, "tools")
			delete(body, "tool_choice")
			delete(body, "parallel_tool_calls")
		}
		for _, t := range tools {
			d, _ := t.(map[string]any)
			if f, ok := d["function"].(map[string]any); ok {
				d = f
			}
			if p, ok := d["parameters"].(map[string]any); ok {
				d["parameters"] = simplifySchema(p)
			}
		}
	}
	msgs, ok := body[key].([]any)
	if !ok {
		return
	}
	hasSystem := false
	for i, x := range msgs {
		d, ok := x.(map[string]any)
		if !ok {
			continue
		}
		role, _ := d["role"].(string)
		if role != "system" && role != "developer" {
			continue
		}
		hasSystem = true
		d["role"] = "system"
		if i > 0 || (key == "input" && body["instructions"] != nil) {
			d["role"] = "user" // templates want a single, leading system message
		}
	}
	if key == "messages" && !hasSystem && m.System != "" {
		body[key] = append([]any{map[string]any{"role": "system", "content": m.System}}, msgs...)
	}
}

func (s *Server) openaiProxy(path string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := readJSON(r, &body); err != nil {
			openaiError(w, err)
			return
		}
		name, _ := body["model"].(string)
		m, err := s.store.Get(name)
		if err == nil && path != "/v1/embeddings" && m.IsEmbedding() {
			err = badRequest("%s is an embedding model and cannot chat", m.Name)
		}
		if err == nil && path == "/v1/embeddings" && !m.IsEmbedding() {
			err = badRequest("%s does not support embeddings", m.Name)
		}
		if err != nil {
			openaiError(w, err)
			return
		}
		if path != "/v1/embeddings" {
			adapt(path, m, body)
		}
		h, t, err := s.begin(r, "openai", m, agentLoad(r))
		if err != nil {
			openaiError(w, err)
			return
		}
		defer h.Release()
		began := time.Now()
		resp, err := h.Request(r.Context(), path, body)
		if err != nil {
			endTrack(t, nil, err)
			openaiError(w, err)
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		o := &observer{t: t}
		if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			err = o.copyEvents(w, resp.Body)
		} else {
			var b []byte
			if b, err = io.ReadAll(resp.Body); err == nil {
				o.see(b)
				_, err = w.Write(b)
			}
		}
		if err != nil && r.Context().Err() != nil {
			err = r.Context().Err()
		}
		mt := o.last.metrics()
		if mt.PromptEvalCount == 0 {
			mt.PromptEvalCount = o.prompt
			if path == "/v1/embeddings" {
				mt.PromptEvalDuration = time.Since(began)
			}
		}
		if mt.EvalCount == 0 && o.output > 0 {
			mt.EvalCount = o.output
			if !o.first.IsZero() {
				mt.EvalDuration = time.Since(o.first)
			}
		}
		endTrack(t, &mt, err)
	}
}

// observer extracts measurements from replies passing through.
type observer struct {
	t              *activity.Track
	last           timings
	prompt, output int
	deltas         int
	first          time.Time
}

func (o *observer) see(b []byte) {
	type use struct {
		Prompt     int `json:"prompt_tokens"`
		Completion int `json:"completion_tokens"`
		Input      int `json:"input_tokens"`
		Output     int `json:"output_tokens"`
	}
	var c struct {
		Type     string   `json:"type"`
		Timings  *timings `json:"timings"`
		Usage    *use     `json:"usage"`
		Response *struct {
			Usage   *use     `json:"usage"`
			Timings *timings `json:"timings"`
		} `json:"response"`
	}
	if json.Unmarshal(b, &c) != nil {
		return
	}
	if c.Response != nil {
		if c.Response.Usage != nil {
			c.Usage = c.Response.Usage
		}
		if c.Response.Timings != nil {
			c.Timings = c.Response.Timings
		}
	}
	if u := c.Usage; u != nil {
		o.prompt = max(o.prompt, u.Prompt+u.Input)
		o.output = max(o.output, u.Completion+u.Output)
	}
	if c.Timings != nil {
		o.last = *c.Timings
		o.t.Tokens(o.last.PredictedN, o.last.PredictedMS)
	} else if strings.HasSuffix(c.Type, ".delta") {
		// The Responses API carries no timings; count its deltas instead.
		if o.first.IsZero() {
			o.first = time.Now()
		}
		o.deltas++
		o.t.Tokens(o.deltas, float64(time.Since(o.first).Milliseconds()))
	}
}

func (o *observer) copyEvents(w http.ResponseWriter, src io.Reader) error {
	rd := bufio.NewReaderSize(src, 64<<10)
	rc := http.NewResponseController(w)
	for {
		line, err := rd.ReadBytes('\n')
		if len(line) > 0 {
			if d, ok := bytes.CutPrefix(line, []byte("data: ")); ok {
				o.see(d)
			}
			if _, werr := w.Write(line); werr != nil {
				return werr
			}
			if len(line) == 1 { // a blank line ends an event
				if ferr := rc.Flush(); ferr != nil {
					return ferr
				}
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// v1Entry satisfies both the OpenAI and the Anthropic model schemas.
func v1Entry(m *store.Model) map[string]any {
	n := m.Name.String()
	return map[string]any{"id": n, "object": "model", "created": m.ModifiedAt.Unix(), "owned_by": m.Name.Namespace,
		"type": "model", "display_name": n, "created_at": m.ModifiedAt.UTC().Format(time.RFC3339)}
}

func (s *Server) v1Models(w http.ResponseWriter, _ *http.Request) {
	data := []map[string]any{}
	for _, m := range s.store.List() {
		data = append(data, v1Entry(m))
	}
	out := map[string]any{"object": "list", "data": data, "has_more": false, "first_id": nil, "last_id": nil}
	if len(data) > 0 {
		out["first_id"], out["last_id"] = data[0]["id"], data[len(data)-1]["id"]
	}
	writeJSON(w, 200, out)
}

func (s *Server) v1Model(w http.ResponseWriter, r *http.Request) {
	m, err := s.store.Get(r.PathValue("model"))
	if err != nil {
		openaiError(w, err)
		return
	}
	writeJSON(w, 200, v1Entry(m))
}
