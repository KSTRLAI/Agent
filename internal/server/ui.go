package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kstrlai/agent/internal/api"
	"github.com/kstrlai/agent/internal/config"
	"github.com/kstrlai/agent/internal/engine"
	"github.com/kstrlai/agent/internal/launch"
	"github.com/kstrlai/agent/internal/registry"
	"github.com/kstrlai/agent/internal/store"
)

// Attachment is a file the user added to a message.
type Attachment struct {
	Name string `json:"name"`
	Type string `json:"type"` // image or text
	Data []byte `json:"data"`
}

// ChatMessage is one stored turn, including the tool steps that led to it.
type ChatMessage struct {
	Role        string         `json:"role"`
	Content     string         `json:"content"`
	Thinking    string         `json:"thinking,omitempty"`
	ThinkingMS  int64          `json:"thinking_ms,omitempty"`
	Attachments []Attachment   `json:"attachments,omitempty"`
	ToolCalls   []api.ToolCall `json:"tool_calls,omitempty"`
	ToolName    string         `json:"tool_name,omitempty"`
	ToolCallID  string         `json:"tool_call_id,omitempty"`
	Model       string         `json:"model,omitempty"`
	Stats       *Stats         `json:"stats,omitempty"`
	Error       string         `json:"error,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
}

// Stats is the speed of one reply.
type Stats struct {
	Tokens       int     `json:"tokens"`
	TPS          float64 `json:"tps"`
	PromptTokens int     `json:"prompt_tokens"`
	CachedTokens int     `json:"cached_tokens"`
	PromptTPS    float64 `json:"prompt_tps"`
	TTFTMS       int64   `json:"ttft_ms"`
	TotalMS      int64   `json:"total_ms"`
	LoadMS       int64   `json:"load_ms"`
	Reason       string  `json:"reason"`
}

// Chat is a saved conversation.
type Chat struct {
	ID        string        `json:"id"`
	Title     string        `json:"title"`
	Model     string        `json:"model"`
	CreatedAt time.Time     `json:"created_at"`
	UpdatedAt time.Time     `json:"updated_at"`
	Messages  []ChatMessage `json:"messages,omitempty"`
}

// chatStore keeps each conversation in its own JSON file.
type chatStore struct {
	mu    sync.Mutex
	index map[string]Chat // without messages; nil until first use
	busy  map[string]bool
}

func newChatStore() *chatStore { return &chatStore{busy: map[string]bool{}} }

var chatIDRE = regexp.MustCompile(`^[a-z0-9_-]{4,64}$`)

func chatPath(id string) string { return filepath.Join(config.Home(), "chats", id+".json") }

func readChat(id string) (*Chat, error) {
	if !chatIDRE.MatchString(id) {
		return nil, badRequest("invalid chat id")
	}
	b, err := os.ReadFile(chatPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, apiError{404, "chat not found"}
	}
	if err != nil {
		return nil, err
	}
	var c Chat
	return &c, json.Unmarshal(b, &c)
}

func (c *chatStore) load() {
	if c.index != nil {
		return
	}
	c.index = map[string]Chat{}
	files, _ := filepath.Glob(filepath.Join(config.Home(), "chats", "*.json"))
	for _, f := range files {
		if ch, err := readChat(strings.TrimSuffix(filepath.Base(f), ".json")); err == nil {
			ch.Messages = nil
			c.index[ch.ID] = *ch
		}
	}
}

func (c *chatStore) list() []Chat {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.load()
	out := []Chat{}
	for _, ch := range c.index {
		out = append(out, ch)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out
}

func (c *chatStore) save(ch *Chat) error {
	b, err := json.Marshal(ch)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.load()
	if err := config.WriteFileAtomic(chatPath(ch.ID), b, 0o600); err != nil {
		return err
	}
	meta := *ch
	meta.Messages = nil
	c.index[ch.ID] = meta
	return nil
}

func (c *chatStore) remove(id string) error {
	if !chatIDRE.MatchString(id) {
		return badRequest("invalid chat id")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.load()
	if c.busy[id] {
		return apiError{409, "this chat is still replying; stop it first"}
	}
	delete(c.index, id)
	if err := os.Remove(chatPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (c *chatStore) lock(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.busy[id] {
		return false
	}
	c.busy[id] = true
	return true
}

func (c *chatStore) unlock(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.busy, id)
}

func (s *Server) uiRoutes(m *http.ServeMux) {
	h := func(p string, f func(http.ResponseWriter, *http.Request) error) {
		m.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
			// Chats, settings and launching tools are for this machine's user.
			if !fromLoopback(r) && !config.UIRemote() {
				writeError(w, apiError{403, "the web UI only works on the machine running Corral; set CORRAL_UI_REMOTE=1 to allow other machines"})
				return
			}
			if err := f(w, r); err != nil {
				writeError(w, err)
			}
		})
	}
	h("GET /ui/api/chats", func(w http.ResponseWriter, _ *http.Request) error {
		writeJSON(w, 200, s.chats.list())
		return nil
	})
	h("GET /ui/api/chats/{id}", func(w http.ResponseWriter, r *http.Request) error {
		c, err := readChat(r.PathValue("id"))
		if err == nil {
			writeJSON(w, 200, c)
		}
		return err
	})
	h("DELETE /ui/api/chats/{id}", func(w http.ResponseWriter, r *http.Request) error { return s.chats.remove(r.PathValue("id")) })
	h("PUT /ui/api/chats/{id}", s.renameChat)
	h("POST /ui/api/chats/{id}/send", s.sendChat)
	h("GET /ui/api/settings", s.getSettings)
	h("POST /ui/api/settings", s.setSettings)
	h("GET /ui/api/system", s.system)
	h("GET /ui/api/activity", s.activityStream)
	h("GET /ui/api/catalog", s.catalog)
	h("GET /ui/api/pulls", func(w http.ResponseWriter, _ *http.Request) error { writeJSON(w, 200, s.pulls.list()); return nil })
	h("POST /ui/api/pulls", s.startPull)
	h("DELETE /ui/api/pulls", s.cancelPull)
	h("POST /ui/api/engine", s.installEngine)
	h("GET /ui/api/apps", s.apps)
	h("POST /ui/api/apps/{name}/test", s.testApp)
}

func (s *Server) renameChat(w http.ResponseWriter, r *http.Request) error {
	var q struct {
		Title string `json:"title"`
	}
	if err := readJSON(r, &q); err != nil {
		return err
	}
	if q.Title = strings.TrimSpace(q.Title); q.Title == "" {
		return badRequest("a chat needs a title")
	}
	id := r.PathValue("id")
	if !s.chats.lock(id) {
		return apiError{409, "this chat is still replying"}
	}
	defer s.chats.unlock(id)
	c, err := readChat(id)
	if err != nil {
		return err
	}
	c.Title = excerpt(q.Title, 120)
	return s.chats.save(c)
}

func excerpt(t string, n int) string {
	r := []rune(strings.Join(strings.Fields(t), " "))
	if len(r) > n {
		return strings.TrimSpace(string(r[:n])) + "…"
	}
	return string(r)
}

// toAPI converts stored messages for the model.
func toAPI(in []ChatMessage) []api.Message {
	out := []api.Message{}
	for _, m := range in {
		if m.Role == "assistant" && m.Content == "" && len(m.ToolCalls) == 0 {
			continue // failed or stopped before saying anything
		}
		a := api.Message{Role: m.Role, Content: m.Content, ToolCalls: m.ToolCalls, ToolName: m.ToolName, ToolCallID: m.ToolCallID}
		var files strings.Builder
		for _, f := range m.Attachments {
			if f.Type == "image" {
				a.Images = append(a.Images, f.Data)
			} else {
				fmt.Fprintf(&files, "<file name=%q>\n%s\n</file>\n\n", f.Name, strings.ToValidUTF8(string(f.Data), "\ufffd"))
			}
		}
		a.Content = files.String() + a.Content
		out = append(out, a)
	}
	return out
}

const maxToolRounds = 8

// sendChat adds a user message to a chat and streams the reply as NDJSON
// events, saving both as it goes.
func (s *Server) sendChat(w http.ResponseWriter, r *http.Request) error {
	var q struct {
		Model       string         `json:"model"`
		Content     string         `json:"content"`
		Attachments []Attachment   `json:"attachments"`
		Index       *int           `json:"index"` // replace history from here on
		Regenerate  bool           `json:"regenerate"`
		Think       api.Think      `json:"think"`
		WebSearch   bool           `json:"web_search"`
		Options     map[string]any `json:"options"`
	}
	if err := readJSON(r, &q); err != nil {
		return err
	}
	id := r.PathValue("id")
	if !chatIDRE.MatchString(id) {
		return badRequest("invalid chat id")
	}
	m, err := s.store.Get(q.Model)
	if err != nil {
		return err
	}
	if !m.CanThink() {
		q.Think = api.Think{}
	}
	if err := s.checkCaps(m, true, false, q.Think); err != nil {
		return err
	}
	if !s.chats.lock(id) {
		return apiError{409, "this chat is still replying"}
	}
	defer s.chats.unlock(id)
	c, err := readChat(id)
	if statusOf(err) == 404 && err != nil {
		c = &Chat{ID: id, CreatedAt: time.Now()}
	} else if err != nil {
		return err
	}
	if q.Index != nil {
		if *q.Index < 0 || *q.Index > len(c.Messages) {
			return badRequest("message index out of range")
		}
		c.Messages = c.Messages[:*q.Index]
	}
	if q.Regenerate {
		for len(c.Messages) > 0 && c.Messages[len(c.Messages)-1].Role != "user" {
			c.Messages = c.Messages[:len(c.Messages)-1]
		}
		if len(c.Messages) == 0 {
			return badRequest("nothing to regenerate")
		}
	} else {
		if strings.TrimSpace(q.Content) == "" && len(q.Attachments) == 0 {
			return badRequest("message is empty")
		}
		c.Messages = append(c.Messages, ChatMessage{Role: "user", Content: q.Content, Attachments: q.Attachments, CreatedAt: time.Now()})
	}
	if c.Title == "" {
		c.Title = excerpt(q.Content, 60)
		if c.Title == "" {
			c.Title = q.Attachments[0].Name
		}
	}
	c.Model, c.UpdatedAt = m.Name.String(), time.Now()
	if err := s.chats.save(c); err != nil {
		return err
	}
	st := &stream{w: w}
	if err := st.send(map[string]any{"type": "start", "chat": Chat{ID: c.ID, Title: c.Title, Model: c.Model, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt}}); err != nil {
		return nil
	}

	began := time.Now()
	r.Header.Set("User-Agent", "corral-ui")
	h, t, err := s.begin(r, "chat", m, loadFrom(q.Options, nil))
	fail := func(err error) {
		if errors.Is(err, context.Canceled) {
			return
		}
		c.Messages = append(c.Messages, ChatMessage{Role: "assistant", Model: c.Model, Error: err.Error(), CreatedAt: time.Now()})
		_ = st.send(map[string]any{"type": "error", "error": err.Error()})
	}
	defer func() {
		c.UpdatedAt = time.Now()
		if err := s.chats.save(c); err != nil {
			slog.Error("saving chat", "err", err)
		}
	}()
	if err != nil {
		fail(err)
		return nil
	}
	defer h.Release()

	cq := chatReq{Options: q.Options, Think: q.Think, Truncate: true}
	msgs := toAPI(c.Messages)
	if sys := config.Load().SystemPrompt; sys != "" && m.System == "" {
		msgs = append([]api.Message{{Role: "system", Content: sys}}, msgs...)
	}
	cq.Messages = withSystem(m, msgs)
	if q.WebSearch && m.Has("tools") && !config.Load().Offline {
		if searchReady() {
			cq.Tools = append(cq.Tools, webSearchTool)
		}
		cq.Tools = append(cq.Tools, webFetchTool)
	}

	total := api.Metrics{}
	var ttft int64
	for round := 0; ; round++ {
		if round == maxToolRounds {
			cq.Tools = nil
		}
		cur := ChatMessage{Role: "assistant", Model: c.Model, CreatedAt: time.Now()}
		var thinkStart time.Time
		res, err := s.chat(r.Context(), h, t, cq, func(d delta) error {
			if d.Progress != nil {
				return st.send(map[string]any{"type": "prompt", "done": d.Progress.Processed, "total": d.Progress.Total})
			}
			if ttft == 0 {
				ttft = time.Since(began).Milliseconds()
			}
			if d.Thinking != "" && thinkStart.IsZero() {
				thinkStart = time.Now()
			}
			if (d.Content != "" || len(d.Tools) > 0) && !thinkStart.IsZero() && cur.ThinkingMS == 0 {
				cur.ThinkingMS = max(1, time.Since(thinkStart).Milliseconds())
			}
			cur.Content += d.Content
			cur.Thinking += d.Thinking
			return st.send(map[string]any{"type": "delta", "content": d.Content, "thinking": d.Thinking, "thinking_ms": cur.ThinkingMS,
				"tokens": total.EvalCount + d.Tokens, "tps": d.TPS, "tps_now": d.Now})
		})
		if err != nil {
			if r.Context().Err() != nil {
				err = context.Canceled
			}
			if cur.Content != "" || cur.Thinking != "" {
				c.Messages = append(c.Messages, cur) // keep what was said before stopping
			}
			endTrack(t, nil, err)
			fail(err)
			return nil
		}
		total.PromptEvalCount, total.PromptEvalCachedCount = res.Metrics.PromptEvalCount, res.Metrics.PromptEvalCachedCount
		total.PromptEvalDuration = res.Metrics.PromptEvalDuration
		total.EvalCount += res.Metrics.EvalCount
		total.EvalDuration += res.Metrics.EvalDuration
		cur.ToolCalls = res.Tools
		if len(res.Tools) == 0 {
			cur.Stats = &Stats{Tokens: total.EvalCount, TPS: total.EvalRate(), PromptTokens: total.PromptEvalCount, CachedTokens: total.Cached(),
				PromptTPS: total.PromptRate(), TTFTMS: ttft, TotalMS: time.Since(began).Milliseconds(), LoadMS: h.LoadDuration.Milliseconds(), Reason: doneReason(res)}
			c.Messages = append(c.Messages, cur)
			endTrack(t, &total, nil)
			_ = st.send(map[string]any{"type": "done", "message": cur})
			return nil
		}
		c.Messages = append(c.Messages, cur)
		_ = st.send(map[string]any{"type": "tool_calls", "message": cur})
		cq.Messages = append(cq.Messages, api.Message{Role: "assistant", Content: cur.Content, Thinking: cur.Thinking, ToolCalls: res.Tools})
		for _, tc := range res.Tools {
			tm := ChatMessage{Role: "tool", ToolName: tc.Function.Name, ToolCallID: tc.ID, Content: runTool(r.Context(), tc), CreatedAt: time.Now()}
			c.Messages = append(c.Messages, tm)
			_ = st.send(map[string]any{"type": "tool_result", "message": tm})
			cq.Messages = append(cq.Messages, api.Message{Role: "tool", ToolName: tm.ToolName, ToolCallID: tm.ToolCallID, Content: tm.Content})
		}
	}
}

func runTool(ctx context.Context, tc api.ToolCall) string {
	var a struct{ Query, URL string }
	_ = json.Unmarshal(tc.Function.Arguments, &a)
	var out string
	var err error
	switch tc.Function.Name {
	case "web_search":
		var rs []searchResult
		if rs, err = webSearch(ctx, a.Query); err == nil {
			out = searchText(rs)
		}
	case "web_fetch":
		out, err = webFetch(ctx, a.URL)
	default:
		err = fmt.Errorf("there is no tool named %q", tc.Function.Name)
	}
	if err != nil {
		return "Error: " + err.Error()
	}
	return out
}

func (s *Server) getSettings(w http.ResponseWriter, _ *http.Request) error {
	v := config.Load()
	hasKey := v.SearchKey != ""
	v.SearchKey = "" // never sent back to the browser
	writeJSON(w, 200, map[string]any{"settings": v, "has_search_key": hasKey, "models_dir": config.ModelsDir(), "url": config.ClientURL(),
		"host_from_env": config.HostFromEnv(), "search_ready": searchReady()})
	return nil
}

// setSettings merges the fields present in the body into the saved settings.
func (s *Server) setSettings(w http.ResponseWriter, r *http.Request) error {
	v := config.Load()
	if err := readJSON(r, &v); err != nil {
		return err
	}
	if err := config.Save(v); err != nil {
		return badRequest("%v", err)
	}
	if err := s.getSettings(w, r); err != nil {
		return err
	}
	_ = http.NewResponseController(w).Flush()
	s.moveListener()
	return nil
}

func (s *Server) system(w http.ResponseWriter, _ *http.Request) error {
	total, free := engine.SystemMemory()
	bin, err := engine.Find()
	out := map[string]any{"version": config.Version, "os": runtime.GOOS, "arch": runtime.GOARCH, "cpus": runtime.NumCPU(),
		"ram": total, "ram_free": free, "gpus": engine.Devices(),
		"engine": map[string]any{"installed": err == nil, "path": bin, "release": engine.Release, "flavor": engine.InstalledFlavor(), "suggested": engine.DetectFlavor()}}
	writeJSON(w, 200, out)
	return nil
}

// activityStream sends a snapshot whenever something changes.
func (s *Server) activityStream(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	rc := http.NewResponseController(w)
	last := ""
	for tick := time.NewTicker(250 * time.Millisecond); ; {
		snap := s.hub.Snapshot(50)
		loaded := []map[string]any{}
		key := fmt.Sprint(snap.Version)
		for _, i := range s.sched.Loaded() {
			loaded = append(loaded, map[string]any{"name": i.Name, "size": i.Size, "vram": i.VRAM, "num_ctx": i.NumCtx,
				"expires": i.Expires, "active": i.Refs, "loading": i.Loading})
			key += fmt.Sprint(i.Name, i.Loading, i.Refs, i.Expires.Unix())
		}
		if key != last || len(snap.Active) > 0 {
			last = key
			b, err := json.Marshal(map[string]any{"activity": snap, "loaded": loaded})
			if err != nil {
				return nil
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
				return nil
			}
			if rc.Flush() != nil {
				return nil
			}
		}
		select {
		case <-r.Context().Done():
			tick.Stop()
			return nil
		case <-tick.C:
		}
	}
}

type catalogEntry struct {
	Name        string   `json:"name"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Size        int64    `json:"size,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Downloads   int      `json:"downloads,omitempty"`
}

// recommended models span common memory sizes.
var recommended = []catalogEntry{
	{Name: "hf.co/Qwen/Qwen3-0.6B-GGUF:Q8_0", Title: "Qwen3 0.6B", Description: "Tiny and quick; good for trying things out", Size: 639446688, Tags: []string{"tools", "thinking"}},
	{Name: "hf.co/Qwen/Qwen3-4B-GGUF:Q4_K_M", Title: "Qwen3 4B", Description: "Capable small model for 8 GB machines", Size: 2497280256, Tags: []string{"tools", "thinking"}},
	{Name: "hf.co/Qwen/Qwen3-8B-GGUF:Q4_K_M", Title: "Qwen3 8B", Description: "Good all-rounder for 16 GB machines", Size: 5027783488, Tags: []string{"tools", "thinking"}},
	{Name: "hf.co/ggml-org/gpt-oss-20b-GGUF:latest", Title: "gpt-oss 20B", Description: "Strong reasoning with adjustable effort, 16 GB+", Size: 12109566624, Tags: []string{"tools", "thinking"}},
	{Name: "hf.co/unsloth/Qwen3-Coder-30B-A3B-Instruct-GGUF:Q4_K_M", Title: "Qwen3 Coder 30B", Description: "A good fit for Claude Code, 24 GB+", Size: 18556689568, Tags: []string{"tools", "coding"}},
	{Name: "hf.co/nomic-ai/nomic-embed-text-v1.5-GGUF:Q8_0", Title: "Nomic Embed Text", Description: "Embeddings for search and retrieval", Size: 146146432, Tags: []string{"embedding"}},
}

// catalog returns recommendations, or Hugging Face search results for ?q=.
func (s *Server) catalog(w http.ResponseWriter, r *http.Request) error {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, 200, recommended)
		return nil
	}
	if config.Load().Offline {
		return apiError{403, "web access is turned off in Settings"}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	get := func(u string, v any) error {
		req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return fmt.Errorf("cannot reach Hugging Face: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return fmt.Errorf("Hugging Face replied %s", resp.Status)
		}
		return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(v)
	}
	if repo := r.URL.Query().Get("repo"); repo != "" {
		// List the quantizations in one repository.
		if !regexp.MustCompile(`^[\w.-]+/[\w.-]+$`).MatchString(repo) {
			return badRequest("invalid repository name")
		}
		var files []struct {
			Path string `json:"path"`
			Size int64  `json:"size"`
		}
		if err := get("https://huggingface.co/api/models/"+repo+"/tree/main", &files); err != nil {
			return err
		}
		out := []catalogEntry{}
		for _, f := range files {
			tag := quantRE.FindString(strings.TrimSuffix(f.Path, ".gguf"))
			if !strings.HasSuffix(f.Path, ".gguf") || tag == "" || strings.Contains(f.Path, "-of-") || strings.HasPrefix(strings.ToLower(f.Path), "mmproj") {
				continue
			}
			tag = strings.TrimLeft(tag, "-._")
			out = append(out, catalogEntry{Name: "hf.co/" + repo + ":" + tag, Title: tag, Size: f.Size})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Size < out[j].Size })
		writeJSON(w, 200, out)
		return nil
	}
	var found []struct {
		ID        string `json:"id"`
		Downloads int    `json:"downloads"`
		Tag       string `json:"pipeline_tag"`
	}
	if err := get("https://huggingface.co/api/models?filter=gguf&sort=downloads&direction=-1&limit=30&search="+url.QueryEscape(q), &found); err != nil {
		return err
	}
	out := []catalogEntry{}
	for _, f := range found {
		out = append(out, catalogEntry{Name: "hf.co/" + f.ID, Title: f.ID, Description: strings.ReplaceAll(f.Tag, "-", " "), Downloads: f.Downloads})
	}
	writeJSON(w, 200, out)
	return nil
}

var quantRE = regexp.MustCompile(`(?i)[-._](?:UD-)?(?:I?Q\d+(?:_[A-Z0-9]+)*|BF16|F16|F32|MXFP4)$`)

// pullSet runs downloads that outlive the page that started them.
type pullSet struct {
	mu   sync.Mutex
	jobs []*pullJob
}

type pullJob struct {
	Name      string `json:"name"`
	Status    string `json:"status"`
	Total     int64  `json:"total"`
	Completed int64  `json:"completed"`
	Error     string `json:"error,omitempty"`
	Done      bool   `json:"done"`
	cancel    context.CancelFunc
}

func (p *pullSet) list() []pullJob {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := []pullJob{}
	for _, j := range p.jobs {
		out = append(out, *j)
	}
	return out
}

func (s *Server) startPull(w http.ResponseWriter, r *http.Request) error {
	var q struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &q); err != nil {
		return err
	}
	n, err := store.ParseName(q.Name)
	if err != nil {
		return badRequest("%v", err)
	}
	p := &s.pulls
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, j := range p.jobs {
		if j.Name == n.String() && !j.Done {
			return nil
		}
	}
	p.jobs = slices.DeleteFunc(p.jobs, func(j *pullJob) bool { return j.Name == n.String() })
	ctx, cancel := context.WithCancel(context.Background())
	j := &pullJob{Name: n.String(), Status: "starting", cancel: cancel}
	p.jobs = append(p.jobs, j)
	go func() {
		defer cancel()
		sizes := map[string][2]int64{} // layers download one after another
		err := registry.Pull(ctx, s.store, q.Name, false, func(pr api.ProgressResponse) {
			p.mu.Lock()
			defer p.mu.Unlock()
			j.Status = pr.Status
			if pr.Digest != "" {
				sizes[pr.Digest] = [2]int64{pr.Completed, pr.Total}
				j.Completed, j.Total = 0, 0
				for _, v := range sizes {
					j.Completed += v[0]
					j.Total += v[1]
				}
			}
		})
		p.mu.Lock()
		defer p.mu.Unlock()
		j.Done = true
		if errors.Is(err, context.Canceled) {
			j.Error = "canceled"
		} else if err != nil {
			j.Error = err.Error()
		}
	}()
	return nil
}

// cancelPull stops a download, or clears a finished one from the list. Partial
// files stay, so pulling again resumes.
func (s *Server) cancelPull(w http.ResponseWriter, r *http.Request) error {
	name := r.URL.Query().Get("name")
	p := &s.pulls
	p.mu.Lock()
	defer p.mu.Unlock()
	p.jobs = slices.DeleteFunc(p.jobs, func(j *pullJob) bool {
		if j.Name == name {
			j.cancel()
		}
		return j.Name == name
	})
	return nil
}

func (s *Server) installEngine(w http.ResponseWriter, r *http.Request) error {
	st := &stream{w: w}
	last := time.Time{}
	err := engine.Install(r.Context(), "", false, func(status string, done, total int64) {
		if time.Since(last) > 200*time.Millisecond || total == 0 {
			last = time.Now()
			_ = st.send(api.ProgressResponse{Status: status, Completed: done, Total: total})
		}
	})
	if err != nil {
		return st.fail(err)
	}
	return st.send(api.ProgressResponse{Status: "success"})
}

func (s *Server) apps(w http.ResponseWriter, _ *http.Request) error {
	type app struct {
		launch.Integration
		Installed bool `json:"installed"`
	}
	out := []app{}
	for _, i := range launch.Integrations() {
		out = append(out, app{i, i.Path() != ""})
	}
	writeJSON(w, 200, out)
	return nil
}

// testApp runs Claude Code once, with no tools, to prove the connection works
// end to end.
func (s *Server) testApp(w http.ResponseWriter, r *http.Request) error {
	var q struct {
		Model string `json:"model"`
	}
	if err := readJSON(r, &q); err != nil {
		return err
	}
	if r.PathValue("name") != "claude" {
		return badRequest("only Claude Code can be tested from here")
	}
	m, err := s.store.Get(q.Model)
	if err != nil {
		return err
	}
	i, _ := launch.Find("claude")
	cmd, err := i.Command(launch.Params{Base: config.ClientURL(), Key: config.APIKey(), Model: m.Name.String(), Ctx: 16384,
		Args: []string{"-p", "Reply with one short sentence confirming you are connected.", "--tools", "", "--strict-mcp-config",
			"--no-session-persistence", "--setting-sources", "", "--system-prompt", "You are a connection test. Answer briefly."}})
	if err != nil {
		return badRequest("%v", err)
	}
	dir, err := os.MkdirTemp("", "corral-test-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	cmd.Dir = dir
	began := time.Now()
	stop := context.AfterFunc(r.Context(), func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	defer stop()
	timer := time.AfterFunc(5*time.Minute, func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	defer timer.Stop()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		return apiError{502, "Claude Code failed: " + excerpt(first(strings.TrimSpace(string(b)), stderr.String(), err.Error()), 500)}
	}
	writeJSON(w, 200, map[string]any{"reply": strings.TrimSpace(string(b)), "ms": time.Since(began).Milliseconds()})
	return nil
}
