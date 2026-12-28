// Package server exposes the HTTP APIs and the web UI.
package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kstrlai/agent/internal/activity"
	"github.com/kstrlai/agent/internal/api"
	"github.com/kstrlai/agent/internal/config"
	"github.com/kstrlai/agent/internal/engine"
	"github.com/kstrlai/agent/internal/sched"
	"github.com/kstrlai/agent/internal/store"
	"github.com/kstrlai/agent/web"
)

type Server struct {
	store *store.Store
	sched *sched.Scheduler
	hub   *activity.Hub
	chats *chatStore
	http  *http.Server

	lnMu   sync.Mutex
	ln     net.Listener
	rebind bool
	pulls  pullSet
}

func New() *Server {
	s := &Server{store: store.New(), sched: sched.New(), hub: activity.NewHub(), chats: newChatStore()}
	s.http = &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 30 * time.Second}
	return s
}

// Run serves until ctx ends.
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", config.ListenAddr())
	if err != nil {
		return fmt.Errorf("cannot listen on %s: %w", config.ListenAddr(), err)
	}
	s.ln = ln
	go func() {
		<-ctx.Done()
		slog.Info("shutting down")
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = s.http.Shutdown(sctx)
		_ = s.http.Close()
	}()
	defer s.sched.Close()
	for {
		slog.Info("listening", "addr", ln.Addr().String(), "version", config.Version, "models", config.ModelsDir())
		err := s.http.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		// A changed "expose" setting closes the listener to move it.
		s.lnMu.Lock()
		again := s.rebind
		s.rebind = false
		s.lnMu.Unlock()
		if !again {
			return err
		}
		for try := 0; ; try++ {
			if ln, err = net.Listen("tcp", config.ListenAddr()); err == nil {
				break
			}
			if try == 20 {
				return err
			}
			time.Sleep(100 * time.Millisecond)
		}
		s.lnMu.Lock()
		s.ln = ln
		s.lnMu.Unlock()
	}
}

// moveListener rebinds to the configured address if it changed. Requests in
// flight are unaffected.
func (s *Server) moveListener() {
	s.lnMu.Lock()
	defer s.lnMu.Unlock()
	if s.ln != nil && s.ln.Addr().String() != config.ListenAddr() && !config.HostFromEnv() {
		s.rebind = true
		s.ln.Close()
	}
}

// Handler builds the routes.
func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /{$}", s.root)
	m.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"version": config.Version})
	})
	m.HandleFunc("GET /metrics", s.metrics)

	h := func(p string, f func(http.ResponseWriter, *http.Request) error) {
		m.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
			if err := f(w, r); err != nil {
				writeError(w, err)
			}
		})
	}
	h("GET /api/tags", s.tags)
	h("GET /api/ps", s.ps)
	h("POST /api/show", s.show)
	h("POST /api/chat", s.apiChat)
	h("POST /api/generate", s.apiGenerate)
	h("POST /api/embed", s.apiEmbed)
	h("POST /api/embeddings", s.apiEmbeddings)
	h("POST /api/pull", s.pull)
	h("POST /api/create", s.create)
	h("POST /api/copy", s.copy)
	h("DELETE /api/delete", s.delete)
	h("HEAD /api/blobs/{digest}", s.headBlob)
	h("POST /api/blobs/{digest}", s.postBlob)
	h("POST /api/push", func(http.ResponseWriter, *http.Request) error {
		return apiError{http.StatusNotImplemented, "pushing models to a registry is not supported"}
	})

	m.HandleFunc("POST /v1/chat/completions", s.openaiProxy("/v1/chat/completions"))
	m.HandleFunc("POST /v1/completions", s.openaiProxy("/v1/completions"))
	m.HandleFunc("POST /v1/embeddings", s.openaiProxy("/v1/embeddings"))
	m.HandleFunc("POST /v1/responses", s.openaiProxy("/v1/responses"))
	m.HandleFunc("GET /v1/models", s.v1Models)
	m.HandleFunc("GET /v1/models/{model...}", s.v1Model)
	m.HandleFunc("POST /v1/messages", s.messages)
	m.HandleFunc("POST /v1/messages/count_tokens", s.countTokens)

	s.uiRoutes(m)
	static, _ := fs.Sub(web.Static, "static")
	files := http.FileServerFS(static)
	m.Handle("GET /ui/", http.StripPrefix("/ui/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		files.ServeHTTP(w, r)
	})))
	return s.guard(m)
}

func (s *Server) root(w http.ResponseWriter, r *http.Request) {
	if !strings.Contains(r.Header.Get("Accept"), "text/html") {
		fmt.Fprint(w, "Ollama is running") // what Ollama clients probe for
		return
	}
	b, err := web.Static.ReadFile("static/index.html")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	_, _ = w.Write(b)
}

func hostOnly(h string) string {
	if a, _, err := net.SplitHostPort(h); err == nil {
		h = a
	}
	return strings.ToLower(strings.Trim(h, "[]"))
}

func localName(h string) bool {
	return h == "localhost" || strings.HasSuffix(h, ".localhost") || net.ParseIP(h).IsLoopback()
}

func fromLoopback(r *http.Request) bool {
	return net.ParseIP(hostOnly(r.RemoteAddr)).IsLoopback()
}

func originAllowed(r *http.Request, origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Host != "" && u.Host == r.Host {
		return true
	}
	switch u.Scheme {
	case "http", "https":
		if localName(hostOnly(u.Host)) {
			return true
		}
	case "app", "file", "tauri", "vscode-webview", "vscode-file":
		return true
	}
	return slices.Contains(config.Origins(), origin) || slices.Contains(config.Origins(), "*")
}

// guard protects a server that has no login. Browsers may only call it from
// allowed origins, a loopback listener only answers to loopback host names
// (which defeats DNS rebinding), and an API key can be demanded of remote
// clients.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if la, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
			bound := hostOnly(la.String())
			if host := hostOnly(r.Host); net.ParseIP(bound).IsLoopback() && fromLoopback(r) &&
				!localName(host) && net.ParseIP(host) == nil && host != "host.docker.internal" {
				http.Error(w, "forbidden host name", http.StatusForbidden)
				return
			}
		}
		if o := r.Header.Get("Origin"); o != "" {
			if o == "null" || !originAllowed(r, o) {
				http.Error(w, "origin not allowed; add it to CORRAL_ORIGINS", http.StatusForbidden)
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", o)
			w.Header().Add("Vary", "Origin")
			if r.Method == http.MethodOptions {
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, HEAD, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", r.Header.Get("Access-Control-Request-Headers"))
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		if key := config.APIKey(); key != "" && !fromLoopback(r) {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if got == "" {
				got = r.Header.Get("X-Api-Key")
			}
			if subtle.ConstantTimeCompare([]byte(got), []byte(key)) != 1 {
				writeError(w, apiError{http.StatusUnauthorized, "missing or wrong API key"})
				return
			}
		}
		began := time.Now()
		next.ServeHTTP(w, r)
		slog.Debug("request", "method", r.Method, "path", r.URL.Path, "took", time.Since(began).Round(time.Millisecond))
	})
}

type apiError struct {
	Code int
	Msg  string
}

func (e apiError) Error() string { return e.Msg }

func badRequest(format string, a ...any) error {
	return apiError{http.StatusBadRequest, fmt.Sprintf(format, a...)}
}

// statusOf maps an error to an HTTP status.
func statusOf(err error) int {
	var a apiError
	var e *engine.Error
	switch {
	case errors.As(err, &a):
		return a.Code
	case errors.As(err, &e):
		return e.Code
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, store.ErrBadName):
		return http.StatusBadRequest
	case errors.Is(err, sched.ErrBusy):
		return http.StatusServiceUnavailable
	case errors.Is(err, context.Canceled):
		return 499
	}
	return http.StatusInternalServerError
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	writeJSON(w, statusOf(err), map[string]string{"error": err.Error()})
}

func readJSON(r *http.Request, v any) error {
	d := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 256<<20))
	if err := d.Decode(v); err != nil {
		return badRequest("invalid request body: %v", err)
	}
	return nil
}

func newID(prefix string) string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// stream writes NDJSON objects, or, when streaming is off, only collects.
type stream struct {
	w     http.ResponseWriter
	begun bool
}

func (s *stream) send(v any) error {
	if !s.begun {
		s.begun = true
		s.w.Header().Set("Content-Type", "application/x-ndjson")
	}
	if err := json.NewEncoder(s.w).Encode(v); err != nil {
		return err
	}
	return http.NewResponseController(s.w).Flush()
}

// fail reports err in the stream if it has begun, or else returns it so that a
// proper status can be sent.
func (s *stream) fail(err error) error {
	if !s.begun {
		return err
	}
	_ = s.send(map[string]string{"error": err.Error()})
	return nil
}

func wantsStream(p *bool) bool { return p == nil || *p }

// begin resolves and loads a model for a request and starts tracking it.
func (s *Server) begin(r *http.Request, apiName string, m *store.Model, l sched.Load) (*sched.Handle, *activity.Track, error) {
	t := s.hub.Start(apiName, r.UserAgent(), m.Name.String())
	h, err := s.sched.Acquire(r.Context(), m, l)
	if err != nil {
		endTrack(t, nil, err)
		return nil, nil, err
	}
	return h, t, nil
}

func endTrack(t *activity.Track, m *api.Metrics, err error) {
	switch {
	case err == nil:
		t.Finish(m, "done", nil)
	case errors.Is(err, context.Canceled):
		t.Finish(nil, "canceled", nil)
	default:
		t.Finish(nil, "error", err)
	}
}

func (s *Server) metrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	s.hub.WriteMetrics(w)
	var ram, vram int64
	for _, i := range s.sched.Loaded() {
		ram += i.Size - i.VRAM
		vram += i.VRAM
	}
	fmt.Fprintf(w, "# HELP corral_memory_bytes Memory used by loaded models\n# TYPE corral_memory_bytes gauge\n")
	fmt.Fprintf(w, "corral_memory_bytes{device=\"cpu\"} %d\ncorral_memory_bytes{device=\"gpu\"} %d\n", ram, vram)
	fmt.Fprintf(w, "# HELP corral_model_loads_total Model loads by outcome\n# TYPE corral_model_loads_total counter\n")
	fmt.Fprintf(w, "corral_model_loads_total{outcome=\"success\"} %d\ncorral_model_loads_total{outcome=\"error\"} %d\n",
		s.sched.LoadsOK.Load(), s.sched.LoadsFailed.Load())
}
