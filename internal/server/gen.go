package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kstrlai/agent/internal/activity"
	"github.com/kstrlai/agent/internal/api"
	"github.com/kstrlai/agent/internal/engine"
	"github.com/kstrlai/agent/internal/sched"
	"github.com/kstrlai/agent/internal/store"
)

// timings are the engine's own measurements, so rates exclude network and
// template overhead.
type timings struct {
	CacheN      int     `json:"cache_n"`
	PromptN     int     `json:"prompt_n"`
	PromptMS    float64 `json:"prompt_ms"`
	PredictedN  int     `json:"predicted_n"`
	PredictedMS float64 `json:"predicted_ms"`
}

func (t timings) metrics() api.Metrics {
	cached := t.CacheN
	m := api.Metrics{
		PromptEvalCount: t.CacheN + t.PromptN, PromptEvalDuration: time.Duration(t.PromptMS * 1e6),
		EvalCount: t.PredictedN, EvalDuration: time.Duration(t.PredictedMS * 1e6),
	}
	if cached > 0 {
		m.PromptEvalCachedCount = &cached
	}
	return m
}

type promptProgress struct {
	Total     int     `json:"total"`
	Cache     int     `json:"cache"`
	Processed int     `json:"processed"`
	TimeMS    float64 `json:"time_ms"`
}

type toolDelta struct {
	Index int
	ID    string
	Name  string
	Args  string // a fragment of the JSON arguments
}

// delta is one increment of a reply.
type delta struct {
	Content  string
	Thinking string
	Tools    []toolDelta
	Logprobs []api.Logprob
	Progress *promptProgress
	TPS, Now float64
	Tokens   int
}

// result is a finished reply.
type result struct {
	Content  string
	Thinking string
	Tools    []api.ToolCall
	Reason   string // stop, length, tool_calls
	CtxFull  bool   // stopped because the context window filled up
	Metrics  api.Metrics
}

// chatReq is the API-neutral form every chat endpoint converts to.
type chatReq struct {
	Messages   []api.Message
	Tools      []json.RawMessage
	ToolChoice any // auto, none or required
	Options    map[string]any
	Format     json.RawMessage
	Think      api.Think
	Truncate   bool
	Logprobs   bool
	TopLogs    int
}

// optionNames maps option names to the engine's.
var optionNames = map[string]string{
	"temperature": "temperature", "top_k": "top_k", "top_p": "top_p", "min_p": "min_p", "typical_p": "typical_p",
	"repeat_penalty": "repeat_penalty", "repeat_last_n": "repeat_last_n", "presence_penalty": "presence_penalty",
	"frequency_penalty": "frequency_penalty", "seed": "seed", "stop": "stop", "num_predict": "n_predict", "num_keep": "n_keep",
}

// samplingBody merges model parameters with request options.
func samplingBody(m *store.Model, opts map[string]any) map[string]any {
	body := map[string]any{
		"stream": true, "timings_per_token": true, "return_progress": true, "cache_prompt": true,
	}
	for _, src := range []map[string]any{m.Params, opts} {
		for k, v := range src {
			if name, ok := optionNames[k]; ok && v != nil {
				body[name] = v
			}
		}
	}
	// 0 and -1 both mean unlimited here, but the engine takes 0 literally.
	if n, ok := asInt(body["n_predict"]); ok && n <= 0 {
		delete(body, "n_predict")
	}
	return body
}

func asInt(v any) (int, bool) {
	switch v := v.(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	}
	return 0, false
}

// loadFrom reads load-time options from a request.
func loadFrom(opts map[string]any, keep *api.Duration) sched.Load {
	l := sched.Load{}
	if n, ok := asInt(opts["num_ctx"]); ok {
		l.NumCtx = n
	}
	if n, ok := asInt(opts["num_gpu"]); ok && n >= 0 {
		l.NumGPU = &n
	}
	if n, ok := asInt(opts["main_gpu"]); ok {
		l.MainGPU = &n
	}
	if n, ok := asInt(opts["num_batch"]); ok {
		l.NumBatch = n
	}
	if n, ok := asInt(opts["num_thread"]); ok {
		l.NumThread = n
	}
	if b, ok := opts["use_mmap"].(bool); ok {
		l.UseMMap = &b
	}
	if keep != nil {
		l.KeepAlive = &keep.Duration
	}
	return l
}

func imageURL(b []byte) string {
	mt := http.DetectContentType(b)
	if !strings.HasPrefix(mt, "image/") {
		mt = "image/png"
	}
	return "data:" + mt + ";base64," + base64.StdEncoding.EncodeToString(b)
}

// normalize reshapes a conversation into what chat templates accept: one
// leading system message, and no neighbouring messages from the same side.
func normalize(in []api.Message) []api.Message {
	var system []string
	var out []api.Message
	for _, m := range in {
		if m.Role == "developer" {
			m.Role = "system"
		}
		if m.Role == "system" {
			if len(out) == 0 {
				if strings.TrimSpace(m.Content) != "" {
					system = append(system, m.Content)
				}
				continue
			}
			// Many templates reject a system message after the start.
			m = api.Message{Role: "user", Content: "<system-reminder>\n" + m.Content + "\n</system-reminder>", Images: m.Images}
		}
		if n := len(out); n > 0 && m.Role == out[n-1].Role && (m.Role == "user" || m.Role == "assistant") {
			p := &out[n-1]
			join := func(a, b string) string {
				if a == "" || b == "" {
					return a + b
				}
				return a + "\n\n" + b
			}
			p.Content, p.Thinking = join(p.Content, m.Content), join(p.Thinking, m.Thinking)
			p.Images = append(slices.Clone(p.Images), m.Images...)
			p.ToolCalls = append(slices.Clone(p.ToolCalls), m.ToolCalls...)
			continue
		}
		out = append(out, m)
	}
	if len(system) > 0 {
		out = append([]api.Message{{Role: "system", Content: strings.Join(system, "\n\n")}}, out...)
	}
	return out
}

// wireMessages converts to the engine's OpenAI-style messages.
func wireMessages(msgs []api.Message) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	var pending []api.ToolCall // calls awaiting results, for replies without an id
	for i, m := range msgs {
		w := map[string]any{"role": m.Role, "content": m.Content}
		if len(m.Images) > 0 {
			parts := []map[string]any{}
			// Small vision models only look at images that come before the text.
			for _, im := range m.Images {
				parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": imageURL(im)}})
			}
			if m.Content != "" {
				parts = append(parts, map[string]any{"type": "text", "text": m.Content})
			}
			w["content"] = parts
		}
		if m.Thinking != "" {
			w["reasoning_content"] = m.Thinking
		}
		if len(m.ToolCalls) > 0 {
			calls := []map[string]any{}
			pending = nil
			for j, c := range m.ToolCalls {
				if c.ID == "" {
					c.ID = fmt.Sprintf("call_%d_%d", i, j)
				}
				args := string(c.Function.Arguments)
				var s string // some clients send the arguments as a string
				if json.Unmarshal(c.Function.Arguments, &s) == nil {
					args = s
				}
				if strings.TrimSpace(args) == "" || args == "null" {
					args = "{}"
				}
				pending = append(pending, c)
				calls = append(calls, map[string]any{"id": c.ID, "type": "function",
					"function": map[string]any{"name": c.Function.Name, "arguments": args}})
			}
			w["tool_calls"] = calls
		}
		if m.Role == "tool" {
			id, name := m.ToolCallID, m.ToolName
			for j, c := range pending {
				if (id != "" && c.ID == id) || (id == "" && (name == "" || name == c.Function.Name)) {
					id, name = c.ID, c.Function.Name
					pending = slices.Delete(slices.Clone(pending), j, j+1)
					break
				}
			}
			w["tool_call_id"] = id
			if name != "" {
				w["name"] = name
			}
		}
		out = append(out, w)
	}
	return out
}

func responseFormat(f json.RawMessage) (any, error) {
	f = bytes.TrimSpace(f)
	switch {
	case len(f) == 0 || string(f) == "null" || string(f) == `""`:
		return nil, nil
	case string(f) == `"json"`:
		return map[string]any{"type": "json_object"}, nil
	case f[0] == '{':
		return map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "reply", "schema": f}}, nil
	}
	return nil, badRequest("format must be \"json\" or a JSON schema")
}

// chatBody builds the engine request for a normalized conversation.
func chatBody(m *store.Model, q chatReq) (map[string]any, error) {
	body := samplingBody(m, q.Options)
	body["messages"] = wireMessages(q.Messages)
	body["stream_options"] = map[string]any{"include_usage": true}
	rf, err := responseFormat(q.Format)
	if err != nil {
		return nil, err
	}
	if rf != nil {
		body["response_format"] = rf
	}
	if len(q.Tools) > 0 {
		body["tools"] = q.Tools
		body["parallel_tool_calls"] = true
		if q.ToolChoice != nil {
			body["tool_choice"] = q.ToolChoice
		}
	}
	if q.Think.Set && m.CanThink() {
		kw := map[string]any{"enable_thinking": q.Think.On, "thinking": q.Think.On}
		if m.ThinkLevels() {
			level := q.Think.Level
			switch {
			case !q.Think.On:
				level = "low" // these models cannot turn thinking off
			case level == "":
				level = "medium"
			case level == "xhigh" || level == "max":
				level = "high"
			case level == "minimal":
				level = "low"
			}
			kw["reasoning_effort"] = level
		}
		body["chat_template_kwargs"] = kw
	}
	if q.Logprobs {
		body["logprobs"] = true
		body["top_logprobs"] = q.TopLogs
	}
	return body, nil
}

// withSystem prepends the model's own system prompt and seed messages.
func withSystem(m *store.Model, msgs []api.Message) []api.Message {
	out := []api.Message{}
	if m.System != "" && !slices.ContainsFunc(msgs, func(x api.Message) bool { return x.Role == "system" }) {
		out = append(out, api.Message{Role: "system", Content: m.System})
	}
	return append(append(out, m.Messages...), msgs...)
}

// dropOldest removes the oldest turns so that roughly keep (0..1) of the text
// remains, never the system prompt or the last message. It returns nil when
// nothing can be dropped.
func dropOldest(msgs []api.Message, keep float64) []api.Message {
	start := 0
	if len(msgs) > 0 && msgs[0].Role == "system" {
		start = 1
	}
	total := 0
	for _, m := range msgs {
		total += len(m.Content) + len(m.Thinking) + 16
	}
	excess := int(float64(total) * (1 - keep))
	i := start
	for ; i < len(msgs)-1; i++ {
		// A tool result cannot stand without the call that asked for it.
		if excess <= 0 && msgs[i].Role != "tool" && i > start {
			break
		}
		excess -= len(msgs[i].Content) + len(msgs[i].Thinking) + 16
	}
	if i == start || msgs[i].Role == "tool" {
		return nil
	}
	return append(slices.Clone(msgs[:start]), msgs[i:]...)
}

// chat runs a conversation, streaming increments to emit.
func (s *Server) chat(ctx context.Context, h *sched.Handle, t *activity.Track, q chatReq, emit func(delta) error) (*result, error) {
	q.Messages = normalize(q.Messages)
	if len(q.Messages) == 0 {
		return nil, badRequest("messages must not be empty")
	}
	for _, m := range q.Messages {
		if len(m.Images) > 0 && h.Model.Projector == "" {
			return nil, badRequest("%s does not support images", h.Model.Name)
		}
	}
	for {
		res, err := s.chatOnce(ctx, h, t, q, emit)
		var ee *engine.Error
		if !errors.As(err, &ee) || !ee.ContextExceeded() || !q.Truncate {
			return res, err
		}
		keep := 0.5
		if ee.PromptTokens > 0 && ee.NumCtx > 0 {
			keep = min(0.95, float64(ee.NumCtx)*0.85/float64(ee.PromptTokens))
		}
		shorter := dropOldest(q.Messages, keep)
		if shorter == nil {
			return nil, err
		}
		q.Messages = shorter
	}
}

func hasImages(msgs []api.Message) bool {
	return slices.ContainsFunc(msgs, func(m api.Message) bool { return len(m.Images) > 0 })
}

func (s *Server) chatOnce(ctx context.Context, h *sched.Handle, t *activity.Track, q chatReq, emit func(delta) error) (*result, error) {
	// Go-syntax templates are rendered here; everything else, and anything the
	// engine must parse or embed, goes through its own chat endpoint.
	if gt := h.Model.GoTemplate(); gt != "" && len(q.Tools) == 0 && !hasImages(q.Messages) {
		p, err := store.Render(gt, q.Messages, q.Think)
		if err != nil {
			return nil, err
		}
		body := samplingBody(h.Model, q.Options)
		if err := applyFormat(body, q.Format); err != nil {
			return nil, err
		}
		if q.Logprobs {
			body["n_probs"] = max(1, q.TopLogs)
		}
		return s.complete(ctx, h, t, p, body, true, emit)
	}
	body, err := chatBody(h.Model, q)
	if err != nil {
		return nil, err
	}
	resp, err := h.Request(ctx, "/v1/chat/completions", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	res := &result{}
	var last timings
	err = engine.Events(resp.Body, func(b []byte) error {
		var c struct {
			Choices []struct {
				FinishReason *string `json:"finish_reason"`
				Delta        struct {
					Content   *string `json:"content"`
					Reasoning *string `json:"reasoning_content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				Logprobs *struct {
					Content []api.Logprob `json:"content"`
				} `json:"logprobs"`
			} `json:"choices"`
			Timings  *timings        `json:"timings"`
			Progress *promptProgress `json:"prompt_progress"`
			Error    json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(b, &c); err != nil {
			return fmt.Errorf("bad reply from the engine: %w", err)
		}
		if len(c.Error) > 0 {
			return engine.ParseError(500, b)
		}
		var d delta
		trackPrompt(t, c.Progress)
		d.Progress = c.Progress
		if c.Timings != nil {
			last = *c.Timings
		}
		for _, ch := range c.Choices {
			if ch.Delta.Content != nil {
				d.Content += *ch.Delta.Content
			}
			if ch.Delta.Reasoning != nil {
				d.Thinking += *ch.Delta.Reasoning
			}
			for _, tc := range ch.Delta.ToolCalls {
				for len(res.Tools) <= tc.Index {
					res.Tools = append(res.Tools, api.ToolCall{Function: api.ToolCallFunction{Index: len(res.Tools)}})
				}
				rt := &res.Tools[tc.Index]
				if tc.ID != "" {
					rt.ID = tc.ID
				}
				rt.Function.Name += tc.Function.Name
				rt.Function.Arguments = append(rt.Function.Arguments, tc.Function.Arguments...)
				d.Tools = append(d.Tools, toolDelta{tc.Index, tc.ID, tc.Function.Name, tc.Function.Arguments})
			}
			if ch.Logprobs != nil {
				d.Logprobs = ch.Logprobs.Content
			}
			if ch.FinishReason != nil {
				res.Reason = *ch.FinishReason
			}
		}
		res.Content += d.Content
		res.Thinking += d.Thinking
		if c.Timings != nil && c.Progress == nil {
			d.Tokens = last.PredictedN
			d.TPS, d.Now = t.Tokens(last.PredictedN, last.PredictedMS)
		}
		if d.Content == "" && d.Thinking == "" && len(d.Tools) == 0 && d.Progress == nil {
			return nil
		}
		return emit(d)
	})
	if err != nil {
		return nil, engineDeath(ctx, h, err)
	}
	for i := range res.Tools {
		if a := &res.Tools[i].Function.Arguments; !json.Valid(*a) {
			*a = json.RawMessage("{}") // cut off by a token limit
		}
		if res.Tools[i].ID == "" {
			res.Tools[i].ID = newID("call_")
		}
	}
	finish(res, last, h)
	return res, nil
}

func finish(res *result, last timings, h *sched.Handle) {
	res.Metrics = last.metrics()
	if res.Reason == "" {
		res.Reason = "stop"
	}
	used := res.Metrics.PromptEvalCount + res.Metrics.EvalCount
	res.CtxFull = res.Reason == "length" && used >= h.Opts.NumCtx-1
}

// engineDeath prefers the engine's own account of a crash.
func engineDeath(ctx context.Context, h *sched.Handle, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, engine.ErrInterrupted) {
		return errors.New("the engine stopped partway through the reply; it may have run out of memory")
	}
	return err
}

func trackPrompt(t *activity.Track, p *promptProgress) {
	if p == nil {
		return
	}
	rate := 0.0
	if p.TimeMS > 0 {
		rate = float64(p.Processed-p.Cache) / p.TimeMS * 1000
	}
	t.Prompt(p.Processed, p.Total, p.Cache, rate)
}

func applyFormat(body map[string]any, f json.RawMessage) error {
	rf, err := responseFormat(f)
	if err != nil || rf == nil {
		return err
	}
	if string(bytes.TrimSpace(f)) == `"json"` {
		body["json_schema"] = map[string]any{"type": "object"}
	} else {
		body["json_schema"] = f
	}
	return nil
}

// complete continues a raw prompt. With splitThink, text inside think tags is
// reported separately.
func (s *Server) complete(ctx context.Context, h *sched.Handle, t *activity.Track, prompt any, body map[string]any, splitThink bool, emit func(delta) error) (*result, error) {
	path := "/completion"
	if body["input_prefix"] != nil {
		path = "/infill"
	} else {
		body["prompt"] = prompt
	}
	resp, err := h.Request(ctx, path, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	res := &result{}
	var last timings
	sp := thinkSplitter{}
	if p, ok := prompt.(string); ok && splitThink && strings.HasSuffix(strings.TrimSpace(p), "<think>") {
		sp.inside, sp.decided = true, true
	}
	send := func(content, thinking string, d delta) error {
		d.Content, d.Thinking = content, thinking
		res.Content += content
		res.Thinking += thinking
		if content == "" && thinking == "" && d.Progress == nil {
			return nil
		}
		return emit(d)
	}
	stopped := false
	err = engine.Events(resp.Body, func(b []byte) error {
		var c struct {
			Content  string          `json:"content"`
			Stop     bool            `json:"stop"`
			StopType string          `json:"stop_type"`
			Timings  *timings        `json:"timings"`
			Progress *promptProgress `json:"prompt_progress"`
			Probs    []api.Logprob   `json:"completion_probabilities"`
			Error    json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(b, &c); err != nil {
			return fmt.Errorf("bad reply from the engine: %w", err)
		}
		if len(c.Error) > 0 {
			return engine.ParseError(500, b)
		}
		trackPrompt(t, c.Progress)
		d := delta{Progress: c.Progress, Logprobs: c.Probs}
		if c.Timings != nil {
			last = *c.Timings
			if c.Progress == nil {
				d.Tokens = last.PredictedN
				d.TPS, d.Now = t.Tokens(last.PredictedN, last.PredictedMS)
			}
		}
		content, thinking := c.Content, ""
		if splitThink {
			content, thinking = sp.feed(c.Content)
		}
		if err := send(content, thinking, d); err != nil {
			return err
		}
		if c.Stop {
			stopped = true
			res.Reason = "stop"
			if c.StopType == "limit" {
				res.Reason = "length"
			}
		}
		return nil
	})
	// This endpoint ends its stream without a [DONE] marker.
	if err != nil && !(stopped && errors.Is(err, engine.ErrInterrupted)) {
		return nil, engineDeath(ctx, h, err)
	}
	if c, th := sp.flush(); c+th != "" {
		if err := send(c, th, delta{}); err != nil {
			return nil, err
		}
	}
	finish(res, last, h)
	return res, nil
}

// thinkSplitter separates a leading <think> block from streamed text.
type thinkSplitter struct {
	buf     string
	inside  bool
	decided bool // the start of the reply has been classified
	closed  bool
}

func (t *thinkSplitter) feed(s string) (content, thinking string) {
	t.buf += s
	if !t.decided {
		l := strings.TrimLeft(t.buf, " \n")
		switch {
		case strings.HasPrefix(l, "<think>"):
			t.decided, t.inside, t.buf = true, true, strings.TrimPrefix(l, "<think>")
		case strings.HasPrefix("<think>", l):
			return "", "" // could still become a tag
		default:
			t.decided = true
		}
	}
	if !t.inside {
		content, t.buf = t.buf, ""
		if t.closed {
			if content = strings.TrimLeft(content, "\n"); content != "" {
				t.closed = false
			}
		}
		return content, ""
	}
	if a, b, ok := strings.Cut(t.buf, "</think>"); ok {
		t.inside, t.closed, t.buf = false, true, ""
		c, _ := t.feed(b)
		return c, a
	}
	// Hold back a tail that might be the start of the closing tag.
	hold := 0
	for n := min(len("</think>")-1, len(t.buf)); n > 0; n-- {
		if strings.HasSuffix(t.buf, "</think>"[:n]) {
			hold = n
			break
		}
	}
	thinking, t.buf = t.buf[:len(t.buf)-hold], t.buf[len(t.buf)-hold:]
	return "", thinking
}

func (t *thinkSplitter) flush() (content, thinking string) {
	b := t.buf
	t.buf = ""
	if t.inside {
		return "", b
	}
	return b, ""
}
