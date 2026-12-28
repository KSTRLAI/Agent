// Package activity tracks every inference request as it runs, so the UI can show
// live tokens per second for any client and /metrics can report totals.
package activity

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kstrlai/agent/internal/api"
)

// Request is the observable state of one inference request.
type Request struct {
	ID           int64     `json:"id"`
	API          string    `json:"api"`    // corral, openai, anthropic, chat
	Client       string    `json:"client"` // friendly client name
	Model        string    `json:"model"`
	State        string    `json:"state"` // loading, prompt, generating, done, error, canceled
	Started      time.Time `json:"started"`
	DurationMS   int64     `json:"duration_ms"`
	TTFTMS       int64     `json:"ttft_ms"`
	PromptTokens int       `json:"prompt_tokens"`
	PromptDone   int       `json:"prompt_done"`
	CachedTokens int       `json:"cached_tokens"`
	PromptTPS    float64   `json:"prompt_tps"`
	Tokens       int       `json:"tokens"`
	TPS          float64   `json:"tps"`     // average over the reply
	TPSNow       float64   `json:"tps_now"` // over about the last second
	Error        string    `json:"error,omitempty"`
}

const historySize = 200

// Hub collects requests.
type Hub struct {
	mu      sync.Mutex
	next    int64
	version int64
	active  []*Track
	recent  []Request // newest first
	totals  Totals
}

// Totals are counters since the server started.
type Totals struct {
	Requests     map[string]int64 `json:"requests"` // by outcome
	PromptTokens int64            `json:"prompt_tokens"`
	CachedTokens int64            `json:"cached_tokens"`
	Tokens       int64            `json:"tokens"`
	EvalSeconds  float64          `json:"eval_seconds"`
	Seconds      float64          `json:"seconds"`
	TTFTSeconds  float64          `json:"ttft_seconds"`
}

func NewHub() *Hub { return &Hub{totals: Totals{Requests: map[string]int64{}}} }

type sample struct {
	n  int
	ms float64
}

// Track updates one request. Its methods are safe for concurrent use and on nil.
type Track struct {
	hub     *Hub
	r       Request
	samples []sample
}

// Start registers a request.
func (h *Hub) Start(apiName, userAgent, model string) *Track {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.next++
	h.version++
	t := &Track{hub: h, r: Request{ID: h.next, API: apiName, Client: clientName(userAgent), Model: model, State: "loading", Started: time.Now()}}
	h.active = append(h.active, t)
	return t
}

func clientName(ua string) string {
	l := strings.ToLower(ua)
	for _, c := range [][2]string{
		{"claude-cli", "Claude Code"}, {"corral-cli", "Corral CLI"}, {"corral-ui", "Web UI"}, {"codex", "Codex"},
		{"opencode", "OpenCode"}, {"qwencode", "Qwen Code"}, {"qwen-code", "Qwen Code"}, {"copilot", "Copilot"},
		{"cline", "Cline"}, {"droid", "Droid"}, {"aider", "Aider"}, {"goose", "Goose"}, {"anthropic", "Anthropic SDK"},
		{"openai", "OpenAI SDK"}, {"ollama", "Ollama client"}, {"curl", "curl"}, {"mozilla", "Browser"},
	} {
		if strings.Contains(l, c[0]) {
			return c[1]
		}
	}
	name, _, _ := strings.Cut(ua, "/")
	if name == "" {
		return "Unknown"
	}
	return name[:min(len(name), 40)]
}

func (t *Track) update(f func(r *Request)) {
	if t == nil {
		return
	}
	t.hub.mu.Lock()
	defer t.hub.mu.Unlock()
	if t.r.State == "done" || t.r.State == "error" || t.r.State == "canceled" {
		return
	}
	f(&t.r)
	t.hub.version++
}

// Prompt reports prompt processing progress.
func (t *Track) Prompt(done, total, cached int, tps float64) {
	t.update(func(r *Request) {
		r.State, r.PromptDone, r.PromptTokens, r.CachedTokens = "prompt", done, total, cached
		if tps > 0 {
			r.PromptTPS = tps
		}
	})
}

// Tokens reports n tokens generated after ms of generation time. It returns the
// average and recent rates.
func (t *Track) Tokens(n int, ms float64) (avg, now float64) {
	t.update(func(r *Request) {
		if r.TTFTMS == 0 {
			r.TTFTMS = max(1, time.Since(r.Started).Milliseconds())
		}
		r.State, r.Tokens = "generating", n
		t.samples = append(t.samples, sample{n, ms})
		// Keep one sample older than the window so the rate spans all of it.
		for len(t.samples) > 2 && ms-t.samples[1].ms > 1000 {
			t.samples = t.samples[1:]
		}
		// The first token comes from prompt processing, so its time is near zero.
		if ms > 1 && n > 1 {
			r.TPS = float64(n-1) / ms * 1000
			first := t.samples[0]
			if d := ms - first.ms; d > 0 {
				r.TPSNow = float64(n-first.n) / d * 1000
			}
		}
		avg, now = r.TPS, r.TPSNow
	})
	return
}

// Finish records the outcome. A nil metrics keeps the last observed numbers.
func (t *Track) Finish(m *api.Metrics, state string, err error) {
	if t == nil {
		return
	}
	h := t.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	i := slices.Index(h.active, t)
	if i < 0 {
		return
	}
	h.active = slices.Delete(h.active, i, i+1)
	r := &t.r
	r.DurationMS = time.Since(r.Started).Milliseconds()
	if m != nil {
		r.PromptTokens, r.PromptDone, r.CachedTokens = m.PromptEvalCount, m.PromptEvalCount, m.Cached()
		r.PromptTPS, r.Tokens, r.TPS = m.PromptRate(), m.EvalCount, m.EvalRate()
		h.totals.EvalSeconds += m.EvalDuration.Seconds()
	}
	r.TPSNow = 0
	r.State = state
	if err != nil {
		r.Error = err.Error()
	}
	h.totals.Requests[state]++
	// Work done for a stopped or failed request still counts as tokens.
	h.totals.PromptTokens += int64(r.PromptDone)
	h.totals.CachedTokens += int64(r.CachedTokens)
	h.totals.Tokens += int64(r.Tokens)
	if m == nil && r.TPS > 0 {
		h.totals.EvalSeconds += float64(r.Tokens) / r.TPS
	}
	if state == "done" {
		h.totals.Seconds += float64(r.DurationMS) / 1000
		h.totals.TTFTSeconds += float64(r.TTFTMS) / 1000
	}
	h.recent = slices.Insert(h.recent, 0, *r)
	if len(h.recent) > historySize {
		h.recent = h.recent[:historySize]
	}
	h.version++
}

// Snapshot is a consistent view for the UI.
type Snapshot struct {
	Version int64     `json:"version"`
	TPS     float64   `json:"tps"` // summed over active requests
	Active  []Request `json:"active"`
	Recent  []Request `json:"recent"`
	Totals  Totals    `json:"totals"`
}

// Snapshot returns the current state with at most limit finished requests.
func (h *Hub) Snapshot(limit int) Snapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := Snapshot{Version: h.version, Active: []Request{}, Recent: slices.Clone(h.recent[:min(limit, len(h.recent))])}
	if s.Recent == nil {
		s.Recent = []Request{}
	}
	for _, t := range h.active {
		r := t.r
		r.DurationMS = time.Since(r.Started).Milliseconds()
		s.TPS += r.TPSNow
		s.Active = append(s.Active, r)
	}
	s.Totals = h.totals
	s.Totals.Requests = map[string]int64{}
	for k, v := range h.totals.Requests {
		s.Totals.Requests[k] = v
	}
	return s
}

// WriteMetrics writes counters in Prometheus text format.
func (h *Hub) WriteMetrics(w io.Writer) {
	s := h.Snapshot(0)
	running, waiting := 0, 0
	for _, r := range s.Active {
		if r.State == "loading" {
			waiting++
		} else {
			running++
		}
	}
	out := func(name, typ, help string, v any) {
		fmt.Fprintf(w, "# HELP corral_%s %s\n# TYPE corral_%s %s\ncorral_%s %v\n", name, help, name, typ, name, v)
	}
	out("requests_running", "gauge", "Requests being processed by a model", running)
	out("requests_waiting", "gauge", "Requests waiting for a model to load", waiting)
	fmt.Fprint(w, "# HELP corral_requests_total Finished requests by status\n# TYPE corral_requests_total counter\n")
	for _, k := range []string{"done", "canceled", "error"} {
		fmt.Fprintf(w, "corral_requests_total{status=%q} %d\n", k, s.Totals.Requests[k])
	}
	out("tokens_per_second", "gauge", "Current generation speed over all requests", s.TPS)
	out("prompt_tokens_total", "counter", "Prompt tokens, including cached ones", s.Totals.PromptTokens)
	out("cached_tokens_total", "counter", "Prompt tokens reused from the cache", s.Totals.CachedTokens)
	out("completion_tokens_total", "counter", "Generated tokens", s.Totals.Tokens)
	out("generation_seconds_total", "counter", "Time spent generating tokens", s.Totals.EvalSeconds)
	out("request_seconds_total", "counter", "Total duration of successful requests", s.Totals.Seconds)
	out("time_to_first_token_seconds_total", "counter", "Total time to first token of successful requests", s.Totals.TTFTSeconds)
}
