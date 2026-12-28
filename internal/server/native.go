package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kstrlai/agent/internal/api"
	"github.com/kstrlai/agent/internal/engine"
	"github.com/kstrlai/agent/internal/gguf"
	"github.com/kstrlai/agent/internal/registry"
	"github.com/kstrlai/agent/internal/sched"
	"github.com/kstrlai/agent/internal/store"
)

func listModel(m *store.Model) api.ListModel {
	return api.ListModel{Name: m.Name.String(), Model: m.Name.String(), ModifiedAt: m.ModifiedAt, Size: m.Size,
		Digest: m.Digest, Details: m.Details(), Capabilities: m.Capabilities()}
}

func (s *Server) tags(w http.ResponseWriter, _ *http.Request) error {
	out := api.ListResponse{Models: []api.ListModel{}}
	for _, m := range s.store.List() {
		out.Models = append(out.Models, listModel(m))
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) ps(w http.ResponseWriter, _ *http.Request) error {
	out := api.ProcessResponse{Models: []api.ProcessModel{}}
	for _, i := range s.sched.Loaded() {
		if i.Loading {
			continue
		}
		out.Models = append(out.Models, api.ProcessModel{Name: i.Name, Model: i.Name, Size: i.Size, SizeVRAM: i.VRAM,
			Digest: i.Model.Digest, Details: i.Model.Details(), ExpiresAt: i.Expires, ContextLength: i.NumCtx})
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) show(w http.ResponseWriter, r *http.Request) error {
	var q api.ShowRequest
	if err := readJSON(r, &q); err != nil {
		return err
	}
	m, err := s.store.Get(first(q.Model, q.Name))
	if err != nil {
		return err
	}
	info := map[string]any{"general.parameter_count": m.GGUF.Parameters}
	for k, v := range m.GGUF.KV {
		switch v := v.(type) {
		case gguf.Array:
			info[k] = nil // too long to be useful
		case string:
			if k != "tokenizer.chat_template" || q.Verbose {
				info[k] = v
			}
		default:
			info[k] = v
		}
	}
	out := api.ShowResponse{License: m.License, Modelfile: m.Modelfile(), Parameters: m.ParamsText(), Template: m.ChatTemplate(),
		System: m.System, Details: m.Details(), Messages: m.Messages, ModelInfo: info, Capabilities: m.Capabilities(), ModifiedAt: m.ModifiedAt}
	if q.Verbose {
		out.Tensors = m.GGUF.Tensors
	}
	writeJSON(w, 200, out)
	return nil
}

func first(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}

func (s *Server) copy(w http.ResponseWriter, r *http.Request) error {
	var q api.CopyRequest
	if err := readJSON(r, &q); err != nil {
		return err
	}
	if err := s.store.Copy(q.Source, q.Destination); err != nil {
		return err
	}
	w.WriteHeader(200)
	return nil
}

func (s *Server) delete(w http.ResponseWriter, r *http.Request) error {
	var q api.ShowRequest
	if err := readJSON(r, &q); err != nil {
		return err
	}
	name := first(q.Model, q.Name)
	if m, err := s.store.Get(name); err == nil {
		s.sched.Unload(m.Digest)
	}
	if err := s.store.Delete(name); err != nil {
		return err
	}
	w.WriteHeader(200)
	return nil
}

func (s *Server) headBlob(w http.ResponseWriter, r *http.Request) error {
	if !s.store.HasBlob(r.PathValue("digest"), -1) {
		w.WriteHeader(404)
	}
	return nil
}

func (s *Server) postBlob(w http.ResponseWriter, r *http.Request) error {
	d := r.PathValue("digest")
	if _, err := store.BlobPath(d); err != nil {
		return badRequest("%v", err)
	}
	if s.store.HasBlob(d, -1) {
		w.WriteHeader(200)
		return nil
	}
	if _, err := s.store.WriteBlob(r.Body, d); err != nil {
		return badRequest("%v", err)
	}
	w.WriteHeader(201)
	return nil
}

// progress runs f, streaming its updates or replying once at the end.
func progress(w http.ResponseWriter, streaming *bool, f func(func(api.ProgressResponse)) error) error {
	st := &stream{w: w}
	err := f(func(p api.ProgressResponse) {
		if wantsStream(streaming) {
			_ = st.send(p)
		}
	})
	if err != nil {
		return st.fail(err)
	}
	if !wantsStream(streaming) {
		writeJSON(w, 200, api.ProgressResponse{Status: "success"})
	}
	return nil
}

func (s *Server) pull(w http.ResponseWriter, r *http.Request) error {
	var q api.PullRequest
	if err := readJSON(r, &q); err != nil {
		return err
	}
	name := first(q.Model, q.Name)
	if _, err := store.ParseName(name); err != nil {
		return badRequest("%v", err)
	}
	return progress(w, q.Stream, func(fn func(api.ProgressResponse)) error {
		return registry.Pull(r.Context(), s.store, name, q.Insecure, fn)
	})
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) error {
	var q api.CreateRequest
	if err := readJSON(r, &q); err != nil {
		return err
	}
	q.Model = first(q.Model, q.Name)
	return progress(w, q.Stream, func(fn func(api.ProgressResponse)) error {
		err := s.store.Create(q, engine.Quantize, func(st string) { fn(api.ProgressResponse{Status: st}) })
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return badRequest("%v", err)
		}
		if err == nil {
			fn(api.ProgressResponse{Status: "success"})
		}
		return err
	})
}

func (s *Server) checkCaps(m *store.Model, needChat bool, tools bool, think api.Think) error {
	switch {
	case needChat && m.IsEmbedding():
		return badRequest("%s is an embedding model and cannot chat", m.Name)
	case tools && !m.Has("tools"):
		return badRequest("%s does not support tools", m.Name)
	case think.Set && think.On && !m.CanThink():
		return badRequest("%s does not support thinking", m.Name)
	}
	return nil
}

// onlyLoads handles requests with nothing to generate, which clients use to
// preload a model or, with keep_alive 0, to unload it.
func (s *Server) onlyLoads(w http.ResponseWriter, r *http.Request, m *store.Model, l sched.Load) (string, time.Duration, error) {
	if l.KeepAlive != nil && *l.KeepAlive == 0 {
		s.sched.Unload(m.Digest)
		return "unload", 0, nil
	}
	h, err := s.sched.Acquire(r.Context(), m, l)
	if err != nil {
		return "", 0, err
	}
	defer h.Release()
	w.Header().Set(ctxHeader, strconv.Itoa(h.Opts.NumCtx))
	return "load", h.LoadDuration, nil
}

// liveOf returns speed and progress for clients that asked to see it.
func liveOf(r *http.Request, d delta) *api.Live {
	if r.Header.Get("X-Corral-Live") == "" {
		return nil
	}
	if p := d.Progress; p != nil {
		return &api.Live{PromptDone: p.Processed, PromptTotal: p.Total}
	}
	return &api.Live{Tokens: d.Tokens, TPS: d.TPS, TPSNow: d.Now}
}

func (s *Server) apiChat(w http.ResponseWriter, r *http.Request) error {
	var q api.ChatRequest
	if err := readJSON(r, &q); err != nil {
		return err
	}
	began := time.Now()
	m, err := s.store.Get(q.Model)
	if err != nil {
		return err
	}
	if err := s.checkCaps(m, true, len(q.Tools) > 0, q.Think); err != nil {
		return err
	}
	l := loadFrom(q.Options, q.KeepAlive)
	l.Shift = q.Shift != nil && *q.Shift
	if r.Header.Get(ctxHeader) != "" {
		l = agentLoad(r) // "corral launch" warming up the model
	}
	if len(q.Messages) == 0 {
		reason, d, err := s.onlyLoads(w, r, m, l)
		if err != nil {
			return err
		}
		writeJSON(w, 200, api.ChatResponse{Model: q.Model, CreatedAt: time.Now().UTC(), Message: api.Message{Role: "assistant"},
			Done: true, DoneReason: reason, Metrics: api.Metrics{LoadDuration: d, TotalDuration: time.Since(began)}})
		return nil
	}
	cq := chatReq{Messages: withSystem(m, q.Messages), Tools: q.Tools, Options: q.Options, Format: q.Format, Think: q.Think,
		Truncate: q.Truncate == nil || *q.Truncate, Logprobs: q.Logprobs, TopLogs: q.TopLogprobs}
	h, t, err := s.begin(r, "corral", m, l)
	if err != nil {
		return err
	}
	defer h.Release()
	if q.DebugRenderOnly {
		endTrack(t, nil, context.Canceled)
		p, err := s.renderOnly(r.Context(), h, cq)
		if err != nil {
			return err
		}
		writeJSON(w, 200, api.ChatResponse{Model: q.Model, CreatedAt: time.Now().UTC(), DebugInfo: map[string]any{"rendered_template": p}})
		return nil
	}
	st := &stream{w: w}
	var logs []api.Logprob
	reply := func(msg api.Message) api.ChatResponse {
		msg.Role = "assistant"
		return api.ChatResponse{Model: q.Model, CreatedAt: time.Now().UTC(), Message: msg}
	}
	res, err := s.chat(r.Context(), h, t, cq, func(d delta) error {
		if !wantsStream(q.Stream) {
			logs = append(logs, d.Logprobs...)
			return nil
		}
		lv := liveOf(r, d)
		if d.Content == "" && d.Thinking == "" && lv == nil {
			return nil // tool calls are sent whole, below
		}
		c := reply(api.Message{Content: d.Content, Thinking: d.Thinking})
		c.Logprobs, c.Live = d.Logprobs, lv
		return st.send(c)
	})
	if err != nil {
		endTrack(t, nil, err)
		return st.fail(err)
	}
	endTrack(t, &res.Metrics, nil)
	var final api.ChatResponse
	if wantsStream(q.Stream) {
		if len(res.Tools) > 0 {
			if err := st.send(reply(api.Message{ToolCalls: res.Tools})); err != nil {
				return nil
			}
		}
		final = reply(api.Message{})
	} else {
		final = reply(api.Message{Content: res.Content, Thinking: res.Thinking, ToolCalls: res.Tools})
		final.Logprobs = logs
	}
	final.Done, final.DoneReason, final.Metrics = true, doneReason(res), res.Metrics
	final.LoadDuration, final.TotalDuration = h.LoadDuration, time.Since(began)
	if wantsStream(q.Stream) {
		_ = st.send(final)
	} else {
		writeJSON(w, 200, final)
	}
	return nil
}

func doneReason(r *result) string {
	if r.Reason == "length" {
		return "length"
	}
	return "stop"
}

// renderOnly returns the prompt a conversation turns into.
func (s *Server) renderOnly(ctx context.Context, h *sched.Handle, q chatReq) (string, error) {
	q.Messages = normalize(q.Messages)
	if gt := h.Model.GoTemplate(); gt != "" && len(q.Tools) == 0 {
		return store.Render(gt, q.Messages, q.Think)
	}
	body, err := chatBody(h.Model, q)
	if err != nil {
		return "", err
	}
	delete(body, "stream")
	var out struct {
		Prompt string `json:"prompt"`
	}
	err = h.JSON(ctx, "/apply-template", body, &out)
	return out.Prompt, err
}

func (s *Server) apiGenerate(w http.ResponseWriter, r *http.Request) error {
	var q api.GenerateRequest
	if err := readJSON(r, &q); err != nil {
		return err
	}
	began := time.Now()
	m, err := s.store.Get(q.Model)
	if err != nil {
		return err
	}
	l := loadFrom(q.Options, q.KeepAlive)
	l.Shift = q.Shift != nil && *q.Shift
	if q.Prompt == "" && q.Suffix == "" && len(q.Images) == 0 {
		reason, d, err := s.onlyLoads(w, r, m, l)
		if err != nil {
			return err
		}
		writeJSON(w, 200, api.GenerateResponse{Model: q.Model, CreatedAt: time.Now().UTC(), Done: true, DoneReason: reason,
			Metrics: api.Metrics{LoadDuration: d, TotalDuration: time.Since(began)}})
		return nil
	}
	if err := s.checkCaps(m, true, false, q.Think); err != nil {
		return err
	}
	if q.Suffix != "" && !m.Has("insert") {
		return badRequest("%s does not support insert", m.Name)
	}
	if q.Template != "" {
		if err := store.ValidateTemplate(q.Template); err != nil {
			return badRequest("%v", err)
		}
	}
	h, t, err := s.begin(r, "corral", m, l)
	if err != nil {
		return err
	}
	defer h.Release()

	st := &stream{w: w}
	var logs []api.Logprob
	emit := func(d delta) error {
		if !wantsStream(q.Stream) {
			logs = append(logs, d.Logprobs...)
			return nil
		}
		if d.Content == "" && d.Thinking == "" {
			return nil
		}
		return st.send(api.GenerateResponse{Model: q.Model, CreatedAt: time.Now().UTC(), Response: d.Content, Thinking: d.Thinking, Logprobs: d.Logprobs})
	}
	ctx := r.Context()
	msgs := []api.Message{}
	if q.System != "" {
		msgs = append(msgs, api.Message{Role: "system", Content: q.System})
	}
	cq := chatReq{Messages: withSystem(m, append(msgs, api.Message{Role: "user", Content: q.Prompt, Images: q.Images})),
		Options: q.Options, Format: q.Format, Think: q.Think, Truncate: q.Truncate == nil || *q.Truncate, Logprobs: q.Logprobs, TopLogs: q.TopLogprobs}

	// The chat endpoint suffices unless the prompt itself must be controlled.
	direct := q.Raw || q.Suffix != "" || len(q.Context) > 0 || q.Template != ""
	var prompt string
	run := func() (*result, error) {
		if !direct && !q.DebugRenderOnly {
			return s.chat(ctx, h, t, cq, emit)
		}
		body := samplingBody(m, q.Options)
		if err := applyFormat(body, q.Format); err != nil {
			return nil, err
		}
		if q.Logprobs {
			body["n_probs"] = max(1, q.TopLogprobs)
		}
		if len(q.Images) > 0 && !q.DebugRenderOnly {
			return nil, badRequest("images cannot be combined with raw, template, context or suffix")
		}
		var err error
		switch {
		case q.Suffix != "":
			body["input_prefix"], body["input_suffix"], body["input_extra"] = q.Prompt, q.Suffix, []any{}
		case q.Raw:
			prompt = q.Prompt
		case q.Template != "":
			prompt, err = store.Render(q.Template, normalize(cq.Messages), q.Think)
		default:
			prompt, err = s.renderOnly(ctx, h, cq)
		}
		if err != nil || q.DebugRenderOnly {
			return nil, err
		}
		if len(q.Context) > 0 {
			prev, err := h.Detokenize(ctx, q.Context)
			if err != nil {
				return nil, err
			}
			prompt = prev + prompt
		}
		return s.complete(ctx, h, t, prompt, body, !q.Raw && q.Suffix == "", emit)
	}
	res, err := run()
	if err != nil {
		endTrack(t, nil, err)
		return st.fail(err)
	}
	if q.DebugRenderOnly {
		endTrack(t, nil, context.Canceled)
		writeJSON(w, 200, api.GenerateResponse{Model: q.Model, CreatedAt: time.Now().UTC(), DebugInfo: map[string]any{"rendered_template": prompt}})
		return nil
	}
	endTrack(t, &res.Metrics, nil)
	final := api.GenerateResponse{Model: q.Model, CreatedAt: time.Now().UTC(), Done: true, DoneReason: doneReason(res), Metrics: res.Metrics}
	final.LoadDuration, final.TotalDuration = h.LoadDuration, time.Since(began)
	if !q.Raw && q.Suffix == "" {
		// The token list lets a client continue this exchange.
		if !direct {
			prompt, _ = s.renderOnly(ctx, h, cq)
		}
		if toks, err := h.Tokenize(ctx, prompt+res.Content, false); err == nil && prompt != "" {
			final.Context = toks
		}
	}
	if wantsStream(q.Stream) {
		_ = st.send(final)
		return nil
	}
	final.Response, final.Thinking, final.Logprobs = res.Content, res.Thinking, logs
	writeJSON(w, 200, final)
	return nil
}

// embed returns one normalized vector per input.
func (s *Server) embed(r *http.Request, m *store.Model, inputs []string, l sched.Load, truncate bool, dims int) (*api.EmbedResponse, error) {
	began := time.Now()
	h, t, err := s.begin(r, "corral", m, l)
	if err != nil {
		return nil, err
	}
	defer h.Release()
	out := &api.EmbedResponse{Model: m.Name.String(), Embeddings: [][]float32{}, LoadDuration: h.LoadDuration}
	err = func() error {
		if !m.IsEmbedding() {
			return badRequest("%s does not support embeddings", m.Name)
		}
		limit := h.Opts.NumCtx - 2 // room for the start and end tokens
		send := make([]any, len(inputs))
		for i, in := range inputs {
			send[i] = in
			// A token is at least one byte, so short inputs cannot overflow.
			if len(in) <= limit {
				continue
			}
			toks, err := h.Tokenize(r.Context(), in, false)
			if err != nil {
				return err
			}
			if len(toks) > limit {
				if !truncate {
					return badRequest("input %d has %d tokens, over the model's limit of %d", i, len(toks), limit)
				}
				text, err := h.Detokenize(r.Context(), toks[:limit])
				if err != nil {
					return err
				}
				send[i] = text
			}
		}
		var res struct {
			Data []struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			} `json:"data"`
			Usage struct {
				PromptTokens int `json:"prompt_tokens"`
			} `json:"usage"`
		}
		if err := h.JSON(r.Context(), "/v1/embeddings", map[string]any{"input": send}, &res); err != nil {
			return err
		}
		out.Embeddings = make([][]float32, len(inputs))
		for _, d := range res.Data {
			if d.Index < 0 || d.Index >= len(inputs) {
				return errors.New("the engine returned an unexpected embedding")
			}
			v := d.Embedding
			if dims > 0 && dims < len(v) {
				v = v[:dims]
			}
			out.Embeddings[d.Index] = unit(v)
		}
		out.PromptEvalCount = res.Usage.PromptTokens
		return nil
	}()
	out.TotalDuration = time.Since(began)
	endTrack(t, &api.Metrics{PromptEvalCount: out.PromptEvalCount, PromptEvalDuration: out.TotalDuration - out.LoadDuration}, err)
	return out, err
}

func unit(v []float32) []float32 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return v
	}
	n := float32(1 / math.Sqrt(sum))
	v = slices.Clone(v)
	for i := range v {
		v[i] *= n
	}
	return v
}

func (s *Server) apiEmbed(w http.ResponseWriter, r *http.Request) error {
	var q api.EmbedRequest
	if err := readJSON(r, &q); err != nil {
		return err
	}
	var in []string
	switch v := q.Input.(type) {
	case nil:
	case string:
		in = []string{v}
	case []any:
		for _, x := range v {
			t, ok := x.(string)
			if !ok {
				return badRequest("input must be a string or a list of strings")
			}
			in = append(in, t)
		}
	default:
		return badRequest("input must be a string or a list of strings")
	}
	m, err := s.store.Get(q.Model)
	if err != nil {
		return err
	}
	l := loadFrom(q.Options, q.KeepAlive)
	if len(in) == 0 {
		_, d, err := s.onlyLoads(w, r, m, l)
		if err != nil {
			return err
		}
		writeJSON(w, 200, api.EmbedResponse{Model: q.Model, Embeddings: [][]float32{}, LoadDuration: d})
		return nil
	}
	out, err := s.embed(r, m, in, l, q.Truncate == nil || *q.Truncate, q.Dimensions)
	if err != nil {
		return err
	}
	out.Model = q.Model
	writeJSON(w, 200, out)
	return nil
}

// apiEmbeddings is the older single-prompt endpoint.
func (s *Server) apiEmbeddings(w http.ResponseWriter, r *http.Request) error {
	var q struct {
		Model     string         `json:"model"`
		Prompt    string         `json:"prompt"`
		KeepAlive *api.Duration  `json:"keep_alive"`
		Options   map[string]any `json:"options"`
	}
	if err := readJSON(r, &q); err != nil {
		return err
	}
	m, err := s.store.Get(q.Model)
	if err != nil {
		return err
	}
	out, err := s.embed(r, m, []string{q.Prompt}, loadFrom(q.Options, q.KeepAlive), true, 0)
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"embedding": out.Embeddings[0]})
	return nil
}

// decodeDataURL returns the bytes of a base64 data URL.
func decodeDataURL(u string) ([]byte, error) {
	_, b, ok := strings.Cut(u, ";base64,")
	if !ok || !strings.HasPrefix(u, "data:") {
		return nil, fmt.Errorf("only base64 data URLs are supported")
	}
	return base64.StdEncoding.DecodeString(b)
}
