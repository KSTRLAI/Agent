package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kstrlai/agent/internal/api"
	"github.com/kstrlai/agent/internal/config"
	"github.com/kstrlai/agent/internal/engine"
	"github.com/kstrlai/agent/internal/sched"
	"github.com/kstrlai/agent/internal/store"
)

// This file implements the Anthropic Messages API on local models, which is
// what lets Claude Code run against them.

type anthropicBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Title     string          `json:"title"`
	URL       string          `json:"url"`
	ToolName  string          `json:"tool_name"`
	Source    *struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
		URL       string `json:"url"`
	} `json:"source"`
}

type anthropicTool struct {
	Type         string          `json:"type"`
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"input_schema"`
	DeferLoading bool            `json:"defer_loading"`
	MaxUses      int             `json:"max_uses"`
}

type anthropicRequest struct {
	Model     string          `json:"model"`
	MaxTokens int             `json:"max_tokens"`
	System    json.RawMessage `json:"system"`
	Messages  []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Stream        bool            `json:"stream"`
	Temperature   *float64        `json:"temperature"`
	TopP          *float64        `json:"top_p"`
	TopK          *int            `json:"top_k"`
	StopSequences []string        `json:"stop_sequences"`
	Tools         []anthropicTool `json:"tools"`
	ToolChoice    *struct {
		Type                   string `json:"type"`
		Name                   string `json:"name"`
		DisableParallelToolUse bool   `json:"disable_parallel_tool_use"`
	} `json:"tool_choice"`
	Thinking *struct {
		Type string `json:"type"`
	} `json:"thinking"`
	OutputConfig *struct {
		Effort string `json:"effort"`
		Format *struct {
			Type   string          `json:"type"`
			Schema json.RawMessage `json:"schema"`
		} `json:"format"`
	} `json:"output_config"`
}

// blocks parses content given as a string or a list of blocks.
func blocks(raw json.RawMessage) ([]anthropicBlock, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	if raw[0] == '"' {
		var s string
		err := json.Unmarshal(raw, &s)
		return []anthropicBlock{{Type: "text", Text: s}}, err
	}
	var b []anthropicBlock
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, badRequest("invalid content: %v", err)
	}
	return b, nil
}

func (b anthropicBlock) image() ([]byte, error) {
	if b.Source == nil {
		return nil, badRequest("image block has no source")
	}
	if b.Source.Type != "base64" {
		return nil, badRequest("only base64 images are supported")
	}
	d, err := base64.StdEncoding.DecodeString(b.Source.Data)
	if err != nil {
		return nil, badRequest("invalid base64 image")
	}
	return d, nil
}

// flatten turns a tool result or document into text and images.
func flatten(raw json.RawMessage, loaded map[string]bool) (string, [][]byte, error) {
	bs, err := blocks(raw)
	if err != nil {
		return "", nil, err
	}
	var text []string
	var images [][]byte
	for _, b := range bs {
		switch b.Type {
		case "image":
			im, err := b.image()
			if err != nil {
				return "", nil, err
			}
			images = append(images, im)
		case "tool_reference":
			loaded[b.ToolName] = true
			text = append(text, "The tool "+b.ToolName+" is now available.")
		case "web_search_result":
			text = append(text, "- "+b.Title+": "+b.URL)
		default:
			if b.Text != "" {
				text = append(text, b.Text)
			}
		}
	}
	return strings.Join(text, "\n"), images, nil
}

// convert translates the request. The bool reports whether hosted web search
// was requested.
func (q *anthropicRequest) convert(m *store.Model) (chatReq, bool, error) {
	out := chatReq{Options: map[string]any{}}
	fail := func(err error) (chatReq, bool, error) { return chatReq{}, false, err }
	loaded := map[string]bool{} // deferred tools the model has discovered

	sys, err := blocks(q.System)
	if err != nil {
		return fail(err)
	}
	var system []string
	for _, b := range sys {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			system = append(system, b.Text)
		}
	}
	msgs := []api.Message{}
	if len(system) > 0 {
		msgs = append(msgs, api.Message{Role: "system", Content: strings.Join(system, "\n\n")})
	}
	for _, am := range q.Messages {
		bs, err := blocks(am.Content)
		if err != nil {
			return fail(err)
		}
		msg := api.Message{Role: am.Role}
		var text []string
		for _, b := range bs {
			switch b.Type {
			case "text":
				if b.Text != "" {
					text = append(text, b.Text)
				}
			case "image":
				im, err := b.image()
				if err != nil {
					return fail(err)
				}
				if m.Projector == "" {
					text = append(text, "[An image was attached, but this model cannot see images.]")
					continue
				}
				msg.Images = append(msg.Images, im)
			case "document":
				if b.Source == nil || b.Source.Type != "text" {
					return fail(badRequest("only plain-text documents are supported"))
				}
				text = append(text, "<document title="+strconv.Quote(b.Title)+">\n"+b.Source.Data+"\n</document>")
			case "thinking":
				msg.Thinking += b.Thinking
			case "redacted_thinking":
			case "tool_use", "server_tool_use":
				if b.Name == "" || b.ID == "" {
					return fail(badRequest("%s block needs an id and a name", b.Type))
				}
				loaded[b.Name] = true
				msg.ToolCalls = append(msg.ToolCalls, api.ToolCall{ID: b.ID, Function: api.ToolCallFunction{Name: b.Name, Arguments: b.Input}})
			case "tool_result", "web_search_tool_result":
				t, ims, err := flatten(b.Content, loaded)
				if err != nil {
					return fail(err)
				}
				if b.IsError {
					t = "Error: " + t
				}
				if m.Projector == "" && len(ims) > 0 {
					t += "\n[The result includes an image, but this model cannot see images.]"
					ims = nil
				}
				if b.Type == "web_search_tool_result" && am.Role == "assistant" {
					// Hosted search results sit inside the assistant turn.
					msg.Content, text = strings.Join(text, "\n\n"), nil
					msgs = append(msgs, msg)
					msg = api.Message{Role: am.Role}
				}
				msgs = append(msgs, api.Message{Role: "tool", Content: t, ToolCallID: b.ToolUseID})
				// Tool messages are text only in most templates.
				msg.Images = append(msg.Images, ims...)
			case "tool_addition", "tool_removal":
				// Refusing makes Claude Code resend its tools the regular way.
				return fail(badRequest("%s blocks are not supported", b.Type))
			default:
				slog.Debug("ignoring content block", "type", b.Type)
			}
		}
		msg.Content = strings.Join(text, "\n\n")
		if msg.Content != "" || msg.Thinking != "" || len(msg.Images) > 0 || len(msg.ToolCalls) > 0 {
			msgs = append(msgs, msg)
		}
	}
	out.Messages = msgs

	search := slices.ContainsFunc(q.Tools, func(t anthropicTool) bool { return strings.HasPrefix(t.Type, "web_search_") })
	for _, t := range q.Tools {
		switch {
		case strings.HasPrefix(t.Type, "web_search_"):
			out.Tools = append(out.Tools, webSearchTool)
			continue
		case search && t.Name == "web_search":
			continue // clashes with the hosted tool
		case t.DeferLoading && !loaded[t.Name]:
			continue
		case t.Type != "" && t.Type != "custom" && len(t.InputSchema) == 0:
			slog.Debug("ignoring hosted tool", "type", t.Type)
			continue
		case q.ToolChoice != nil && q.ToolChoice.Type == "tool" && q.ToolChoice.Name != t.Name:
			continue
		}
		b, err := functionTool(t.Name, t.Description, t.InputSchema)
		if err != nil {
			return fail(err)
		}
		out.Tools = append(out.Tools, b)
	}
	if q.ToolChoice != nil {
		switch q.ToolChoice.Type {
		case "any", "tool":
			out.ToolChoice = "required"
		case "none":
			out.Tools, search = nil, false
		}
	}
	if !m.Has("tools") && len(out.Tools) > 0 {
		return fail(badRequest("%s does not support tools; choose a model with the tools capability", m.Name))
	}

	o := out.Options
	if q.MaxTokens > 0 {
		o["num_predict"] = q.MaxTokens
	}
	if q.Temperature != nil {
		o["temperature"] = *q.Temperature
	}
	if q.TopP != nil {
		o["top_p"] = *q.TopP
	}
	if q.TopK != nil {
		o["top_k"] = *q.TopK
	}
	if len(q.StopSequences) > 0 {
		o["stop"] = q.StopSequences
	}
	if q.Thinking != nil {
		out.Think = api.Think{Set: true, On: q.Thinking.Type != "disabled"}
	}
	if c := q.OutputConfig; c != nil {
		if out.Think.On {
			if t, err := api.ParseThink(c.Effort); err == nil && t.Level != "" {
				out.Think.Level = t.Level
			}
		}
		if c.Format != nil && c.Format.Type == "json_schema" {
			out.Format = c.Format.Schema
		}
	}
	return out, search, nil
}

func functionTool(name, desc string, schema json.RawMessage) (json.RawMessage, error) {
	if name == "" {
		return nil, badRequest("tool has no name")
	}
	var params any = map[string]any{"type": "object", "properties": map[string]any{}}
	if len(schema) > 0 {
		if err := json.Unmarshal(schema, &params); err != nil {
			return nil, badRequest("invalid input_schema for tool %q", name)
		}
	}
	return json.Marshal(map[string]any{"type": "function", "function": map[string]any{
		"name": name, "description": desc, "parameters": simplifySchema(params)}})
}

// simplifySchema drops JSON Schema keywords that only validate. The engine
// compiles schemas to a grammar, and some of these it rejects outright.
func simplifySchema(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, x := range v {
			switch k {
			case "$schema", "$id", "$comment", "pattern", "format", "propertyNames", "examples", "default",
				"minLength", "maxLength", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf",
				"minItems", "maxItems", "uniqueItems", "minProperties", "maxProperties":
				// These are also legal property names, whose values are schemas.
				if _, isSchema := x.(map[string]any); !isSchema || k == "propertyNames" {
					continue
				}
			case "enum", "const", "required":
				out[k] = x
				continue
			}
			out[k] = simplifySchema(x)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = simplifySchema(x)
		}
		return out
	}
	return v
}

func anthropicError(w http.ResponseWriter, err error) {
	code := statusOf(err)
	writeJSON(w, code, anthropicErrorBody(code, err))
}

func anthropicErrorBody(code int, err error) map[string]any {
	typ := "api_error"
	switch code {
	case 400, 413:
		typ = "invalid_request_error"
	case 401:
		typ = "authentication_error"
	case 404:
		typ = "not_found_error"
	case 503:
		typ = "overloaded_error"
	}
	msg := err.Error()
	var e *engine.Error
	if errors.As(err, &e) && e.ContextExceeded() {
		// Claude Code recognizes this wording and compacts the conversation.
		typ, msg = "invalid_request_error", fmt.Sprintf("prompt is too long: %d tokens > %d maximum", e.PromptTokens, e.NumCtx)
	}
	return map[string]any{"type": "error", "error": map[string]any{"type": typ, "message": msg}}
}

// claudeModel resolves a model for Anthropic clients. Names like claude-* that
// are not installed fall back to the configured model, then to whichever model
// is loaded, so that a client's built-in defaults still work.
func (s *Server) claudeModel(name string) (*store.Model, error) {
	name = strings.TrimSuffix(name, "[1m]")
	m, err := s.store.Get(name)
	if err == nil || !strings.HasPrefix(name, "claude") {
		return m, err
	}
	if alt := config.Load().ClaudeModel; alt != "" {
		return s.store.Get(alt)
	}
	for _, l := range s.sched.Loaded() {
		if !l.Model.IsEmbedding() {
			return l.Model, nil
		}
	}
	return nil, fmt.Errorf("%w: choose a local model to answer for Claude model names in Settings", err)
}

const (
	ctxHeader        = "X-Corral-Num-Ctx"
	claudeCodeMinCtx = 65536
)

// agentLoad sizes the context for coding agents, whose prompts run to tens of
// thousands of tokens and which have no way to ask for a context length.
func agentLoad(r *http.Request) sched.Load {
	l := sched.Load{SoftCtx: true}
	if n, err := strconv.Atoi(r.Header.Get(ctxHeader)); err == nil && n > 0 {
		l.NumCtx = n
	} else if strings.HasPrefix(r.UserAgent(), "claude-cli") {
		l.NumCtx = max(claudeCodeMinCtx, config.ContextLength())
	}
	return l
}

func (s *Server) countTokens(w http.ResponseWriter, r *http.Request) {
	n, err := func() (int, error) {
		var q anthropicRequest
		if err := readJSON(r, &q); err != nil {
			return 0, err
		}
		m, err := s.claudeModel(q.Model)
		if err != nil {
			return 0, err
		}
		cq, _, err := q.convert(m)
		if err != nil {
			return 0, err
		}
		cq.Messages = normalize(cq.Messages)
		body, err := chatBody(m, cq)
		if err != nil {
			return 0, err
		}
		h, err := s.sched.Acquire(r.Context(), m, agentLoad(r))
		if err != nil {
			return 0, err
		}
		defer h.Release()
		var out struct {
			InputTokens int `json:"input_tokens"`
		}
		err = h.JSON(r.Context(), "/v1/chat/completions/input_tokens", body, &out)
		return out.InputTokens, err
	}()
	if err != nil {
		anthropicError(w, err)
		return
	}
	writeJSON(w, 200, map[string]int{"input_tokens": n})
}

// anthropicStream writes Messages API server-sent events. Blocks open and close
// as the kind of output changes.
type anthropicStream struct {
	w     http.ResponseWriter
	id    string
	model string
	begun bool
	index int
	open  string // kind of the open block: thinking, text or tool:<n>
	err   error
}

func (a *anthropicStream) event(name string, v map[string]any) {
	if a.err != nil {
		return
	}
	v["type"] = name
	b, err := json.Marshal(v)
	if err == nil {
		_, err = fmt.Fprintf(a.w, "event: %s\ndata: %s\n\n", name, b)
	}
	if err == nil {
		err = http.NewResponseController(a.w).Flush()
	}
	a.err = err
}

func (a *anthropicStream) begin(input int) {
	if a.begun {
		return
	}
	a.begun = true
	a.w.Header().Set("Content-Type", "text/event-stream")
	a.w.Header().Set("Cache-Control", "no-cache")
	a.event("message_start", map[string]any{"message": map[string]any{
		"id": a.id, "type": "message", "role": "assistant", "model": a.model, "content": []any{},
		"stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": input, "output_tokens": 0}}})
}

func (a *anthropicStream) close() {
	if a.open == "" {
		return
	}
	if a.open == "thinking" {
		a.delta(map[string]any{"type": "signature_delta", "signature": localSignature})
	}
	a.event("content_block_stop", map[string]any{"index": a.index})
	a.open = ""
	a.index++
}

func (a *anthropicStream) start(kind string, block map[string]any) {
	if a.open == kind {
		return
	}
	a.close()
	a.open = kind
	a.event("content_block_start", map[string]any{"index": a.index, "content_block": block})
}

func (a *anthropicStream) delta(d map[string]any) {
	a.event("content_block_delta", map[string]any{"index": a.index, "delta": d})
}

// localSignature fills the field clients expect on thinking blocks. Nothing
// verifies it here.
const localSignature = "Y29ycmFs"

func (a *anthropicStream) write(d delta, toolIDs map[int]string) {
	if d.Thinking != "" {
		a.start("thinking", map[string]any{"type": "thinking", "thinking": "", "signature": ""})
		a.delta(map[string]any{"type": "thinking_delta", "thinking": d.Thinking})
	}
	// Models often emit blank lines around tool calls; an empty text block
	// would only confuse clients.
	if d.Content != "" && (a.open == "text" || strings.TrimSpace(d.Content) != "") {
		a.start("text", map[string]any{"type": "text", "text": ""})
		a.delta(map[string]any{"type": "text_delta", "text": d.Content})
	}
	for _, t := range d.Tools {
		kind := "tool:" + strconv.Itoa(t.Index)
		if a.open != kind {
			if t.Name == "" {
				continue
			}
			toolIDs[t.Index] = newID("toolu_")
			a.start(kind, map[string]any{"type": "tool_use", "id": toolIDs[t.Index], "name": t.Name, "input": map[string]any{}})
		}
		if t.Args != "" {
			a.delta(map[string]any{"type": "input_json_delta", "partial_json": t.Args})
		}
	}
}

func usage(m api.Metrics) map[string]any {
	return map[string]any{"input_tokens": m.PromptEvalCount - m.Cached(), "cache_read_input_tokens": m.Cached(),
		"cache_creation_input_tokens": 0, "output_tokens": m.EvalCount}
}

func stopReason(r *result) string {
	switch {
	case r.CtxFull:
		return "model_context_window_exceeded"
	case r.Reason == "length":
		return "max_tokens"
	case len(r.Tools) > 0:
		return "tool_use"
	}
	return "end_turn"
}

func (s *Server) messages(w http.ResponseWriter, r *http.Request) {
	var q anthropicRequest
	if err := readJSON(r, &q); err != nil {
		anthropicError(w, err)
		return
	}
	m, err := s.claudeModel(q.Model)
	if err != nil {
		anthropicError(w, err)
		return
	}
	cq, search, err := q.convert(m)
	if err != nil {
		anthropicError(w, err)
		return
	}
	if len(cq.Messages) == 0 {
		anthropicError(w, badRequest("messages must not be empty"))
		return
	}
	h, t, err := s.begin(r, "anthropic", m, agentLoad(r))
	if err != nil {
		anthropicError(w, err)
		return
	}
	defer h.Release()

	st := &anthropicStream{w: w, id: newID("msg_"), model: q.Model}
	content := []map[string]any{} // the reply when not streaming
	total := api.Metrics{}
	res := &result{}
	lastPing := time.Now()
	for round := 0; ; round++ {
		if round >= maxSearchRounds {
			cq.Tools = slices.DeleteFunc(slices.Clone(cq.Tools), func(t json.RawMessage) bool { return bytes.Equal(t, webSearchTool) })
		}
		toolIDs := map[int]string{}
		searching := map[int]bool{}
		res, err = s.chat(r.Context(), h, t, cq, func(d delta) error {
			if !q.Stream {
				return nil
			}
			if d.Progress != nil {
				st.begin(d.Progress.Total)
				// Prompt processing can take minutes on a CPU; pings stop the
				// client from giving up.
				if time.Since(lastPing) > 5*time.Second {
					lastPing = time.Now()
					st.event("ping", map[string]any{})
				}
				return st.err
			}
			st.begin(0)
			// Searches are run here rather than handed to the client.
			d.Tools = slices.DeleteFunc(d.Tools, func(t toolDelta) bool {
				if search && t.Name == "web_search" {
					searching[t.Index] = true
				}
				return searching[t.Index]
			})
			st.write(d, toolIDs)
			return st.err
		})
		if err != nil {
			break
		}
		total.PromptEvalCount = res.Metrics.PromptEvalCount
		total.PromptEvalCachedCount = res.Metrics.PromptEvalCachedCount
		total.PromptEvalDuration += res.Metrics.PromptEvalDuration
		total.EvalCount += res.Metrics.EvalCount
		total.EvalDuration += res.Metrics.EvalDuration

		var searches, rest []api.ToolCall
		for i, c := range res.Tools {
			if search && c.Function.Name == "web_search" {
				searches = append(searches, c)
				continue
			}
			if id := toolIDs[i]; id != "" {
				c.ID = id
			} else {
				c.ID = newID("toolu_")
			}
			rest = append(rest, c)
		}
		if res.Thinking != "" {
			content = append(content, map[string]any{"type": "thinking", "thinking": res.Thinking, "signature": localSignature})
		}
		if strings.TrimSpace(res.Content) != "" {
			content = append(content, map[string]any{"type": "text", "text": res.Content})
		}
		for _, c := range rest {
			content = append(content, map[string]any{"type": "tool_use", "id": c.ID, "name": c.Function.Name, "input": c.Function.Arguments})
		}
		res.Tools = rest
		if len(searches) == 0 {
			break
		}
		cq.Messages = append(cq.Messages, api.Message{Role: "assistant", Content: res.Content, Thinking: res.Thinking, ToolCalls: searches})
		cq.ToolChoice = nil
		for _, c := range searches {
			use, found, text := s.hostedSearch(r.Context(), c)
			content = append(content, use, found)
			if q.Stream {
				for _, b := range []map[string]any{use, found} {
					st.start("hosted:"+newID(""), b)
					st.close()
				}
			}
			cq.Messages = append(cq.Messages, api.Message{Role: "tool", Content: text, ToolCallID: c.ID, ToolName: "web_search"})
		}
		if len(rest) > 0 {
			break // the client has tools to run first
		}
	}
	if err != nil {
		endTrack(t, nil, err)
		if !st.begun {
			anthropicError(w, err)
		} else {
			st.event("error", anthropicErrorBody(statusOf(err), err))
		}
		return
	}
	endTrack(t, &total, nil)
	reason := stopReason(res)
	if !q.Stream {
		writeJSON(w, 200, map[string]any{"id": st.id, "type": "message", "role": "assistant", "model": q.Model,
			"content": content, "stop_reason": reason, "stop_sequence": nil, "usage": usage(total)})
		return
	}
	st.begin(total.PromptEvalCount)
	st.close()
	st.event("message_delta", map[string]any{"delta": map[string]any{"stop_reason": reason, "stop_sequence": nil}, "usage": usage(total)})
	st.event("message_stop", map[string]any{})
}

const maxSearchRounds = 5

// hostedSearch runs one web_search call, returning the request and result
// blocks for the client and the text for the model.
func (s *Server) hostedSearch(ctx context.Context, c api.ToolCall) (use, found map[string]any, text string) {
	var a struct {
		Query string `json:"query"`
	}
	_ = json.Unmarshal(c.Function.Arguments, &a)
	id := newID("srvtoolu_")
	use = map[string]any{"type": "server_tool_use", "id": id, "name": "web_search", "input": map[string]any{"query": a.Query}}
	results, err := webSearch(ctx, a.Query)
	if err != nil {
		return use, map[string]any{"type": "web_search_tool_result", "tool_use_id": id,
			"content": map[string]any{"type": "web_search_tool_result_error", "error_code": "unavailable"}}, "Error: " + err.Error()
	}
	list := []map[string]any{}
	for _, x := range results {
		list = append(list, map[string]any{"type": "web_search_result", "url": x.URL, "title": x.Title, "encrypted_content": "", "page_age": nil})
	}
	return use, map[string]any{"type": "web_search_tool_result", "tool_use_id": id, "content": list}, searchText(results)
}
