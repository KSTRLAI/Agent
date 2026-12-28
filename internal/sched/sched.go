// Package sched decides which models are in memory. It loads on demand, shares
// loaded models between requests, evicts idle ones to make room and unloads
// them when their keep-alive runs out.
package sched

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kstrlai/agent/internal/config"
	"github.com/kstrlai/agent/internal/engine"
	"github.com/kstrlai/agent/internal/gguf"
	"github.com/kstrlai/agent/internal/store"
)

// ErrBusy means the queue is full.
var ErrBusy = errors.New("server busy: too many requests are waiting, please try again")

const forever = 100 * 365 * 24 * time.Hour

// Load describes how a request wants its model loaded.
type Load struct {
	NumCtx    int  // 0 = use the model's or server's default
	SoftCtx   bool // NumCtx is a preference that may shrink to fit memory
	KeepAlive *time.Duration
	NumGPU    *int
	MainGPU   *int
	NumBatch  int
	NumThread int
	UseMMap   *bool
	Shift     bool
}

type entry struct {
	key      string
	name     string
	model    *store.Model
	runner   *engine.Runner // nil while loading
	busy     bool           // loading or stopping
	refs     int
	load     Load
	wantCtx  int // context first tried; the runner's may be smaller
	lastUsed time.Time
	expires  time.Time
}

type Scheduler struct {
	mu      sync.Mutex
	loaded  map[string]*entry
	changed chan struct{} // closed and replaced whenever state changes
	waiting atomic.Int64
	loading bool
	closed  bool

	// start is replaced in tests.
	start func(context.Context, engine.Options) (*engine.Runner, error)

	LoadsOK, LoadsFailed atomic.Int64
}

func New() *Scheduler {
	s := &Scheduler{loaded: map[string]*entry{}, changed: make(chan struct{}), start: engine.Start}
	go s.expire()
	return s
}

func (s *Scheduler) broadcast() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// Handle is a request's hold on a loaded model.
type Handle struct {
	*engine.Runner
	Model        *store.Model
	LoadDuration time.Duration
	release      func()
}

func (h *Handle) Release() { h.release() }

// Acquire returns the model loaded and ready, waiting for memory if needed.
// The caller must Release the handle.
func (s *Scheduler) Acquire(ctx context.Context, m *store.Model, l Load) (*Handle, error) {
	if s.waiting.Add(1) > int64(config.MaxQueue()) {
		s.waiting.Add(-1)
		return nil, ErrBusy
	}
	done := false
	leave := func() {
		if !done {
			done = true
			s.waiting.Add(-1)
		}
	}
	began := time.Now()
	key := m.Digest

	s.mu.Lock()
	for {
		if ctx.Err() != nil || s.closed {
			s.mu.Unlock()
			leave()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("server is shutting down")
		}
		e := s.loaded[key]
		switch {
		case e != nil && !e.busy && e.runner.Exited():
			slog.Warn("engine had stopped; reloading", "model", e.name)
			delete(s.loaded, key)
			continue
		case e != nil && !e.busy && !needsReload(e, m, l):
			e.refs++
			e.lastUsed = time.Now()
			e.name = m.Name.String()
			keep := config.KeepAlive()
			if l.KeepAlive != nil {
				keep = *l.KeepAlive
			}
			h := &Handle{Runner: e.runner, Model: m, LoadDuration: time.Since(began)}
			var once sync.Once
			h.release = func() { once.Do(func() { s.release(e, keep); leave() }) }
			s.mu.Unlock()
			return h, nil
		case e != nil && !e.busy && e.refs == 0:
			s.stop(e) // options changed
			continue
		case e == nil && !s.loading:
			if victim, wait := s.makeRoom(m, l); victim != nil {
				s.stop(victim)
				continue
			} else if !wait {
				if err := s.loadModel(ctx, key, m, l); err != nil {
					s.mu.Unlock()
					leave()
					return nil, err
				}
				continue
			}
		}
		ch := s.changed
		s.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
		}
		s.mu.Lock()
	}
}

func (s *Scheduler) release(e *entry, keep time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e.refs--
	e.lastUsed = time.Now()
	if keep < 0 {
		keep = forever
	}
	e.expires = time.Now().Add(keep)
	if keep == 0 && e.refs == 0 && !e.busy && s.loaded[e.key] == e {
		s.stop(e)
	}
	s.broadcast()
}

// stop ends an idle entry. It is called with the lock held, and drops it while
// the process exits.
func (s *Scheduler) stop(e *entry) {
	e.busy = true
	slog.Info("unloading model", "model", e.name)
	s.mu.Unlock()
	e.runner.Stop()
	s.mu.Lock()
	delete(s.loaded, e.key)
	s.broadcast()
}

// loadModel starts an engine. It is called with the lock held, and drops it
// while loading.
func (s *Scheduler) loadModel(ctx context.Context, key string, m *store.Model, l Load) error {
	e := &entry{key: key, name: m.Name.String(), model: m, busy: true, load: l, lastUsed: time.Now()}
	s.loaded[key] = e
	s.loading = true
	s.mu.Unlock()

	par := config.NumParallel()
	if m.IsEmbedding() {
		par = 1
	}
	opts := engine.Options{
		Alias:     m.Name.String(),
		ModelPath: m.Path, Projector: m.Projector, Adapters: m.Adapters, Template: m.JinjaOverride(),
		NumCtx: ContextFor(m, l), Parallel: par, Embedding: m.IsEmbedding(), Shift: l.Shift,
		NumGPU: l.NumGPU, MainGPU: l.MainGPU, NumBatch: l.NumBatch, NumThread: l.NumThread, UseMMap: l.UseMMap,
	}
	e.wantCtx = opts.NumCtx
	began := time.Now()
	r, err := s.start(ctx, opts)
	// Without an explicit size, a smaller context beats failing outright.
	for err != nil && ctx.Err() == nil && (l.NumCtx == 0 || l.SoftCtx) && opts.NumCtx > 4096 && !errors.Is(err, engine.ErrNotInstalled) {
		slog.Warn("load failed; retrying with a smaller context", "num_ctx", opts.NumCtx/2, "err", err)
		opts.NumCtx /= 2
		r, err = s.start(ctx, opts)
	}

	s.mu.Lock()
	s.loading = false
	if err != nil {
		s.LoadsFailed.Add(1)
		delete(s.loaded, key)
		s.broadcast()
		return err
	}
	s.LoadsOK.Add(1)
	e.runner, e.busy = r, false
	e.expires = time.Now().Add(config.KeepAlive())
	total, vram := r.Memory()
	slog.Info("model loaded", "model", e.name, "num_ctx", opts.NumCtx, "took", time.Since(began).Round(time.Millisecond),
		"memory_mib", total>>20, "vram_mib", vram>>20)
	s.broadcast()
	return nil
}

func needsReload(e *entry, m *store.Model, l Load) bool {
	differs := func(want, have *int) bool { return want != nil && (have == nil || *have != *want) }
	o := e.runner.Opts
	return (l.NumCtx > 0 && ContextFor(m, l) > max(o.NumCtx, e.wantCtx)) ||
		differs(l.NumGPU, o.NumGPU) || differs(l.MainGPU, o.MainGPU) ||
		(l.NumThread > 0 && l.NumThread != o.NumThread) ||
		(l.NumBatch > 0 && l.NumBatch != o.NumBatch) ||
		(l.UseMMap != nil && (o.UseMMap == nil || *o.UseMMap != *l.UseMMap)) ||
		(l.Shift && !o.Shift)
}

func clampCtx(m *store.Model, n int) int {
	if t := m.GGUF.ContextLength(); t > 0 {
		n = min(n, t)
	}
	return n
}

func fileSize(paths ...string) (n int64) {
	for _, p := range paths {
		if fi, err := os.Stat(p); err == nil {
			n += fi.Size()
		}
	}
	return
}

func kvPerToken(g *gguf.File) int64 {
	n := g.KVBytesPerToken()
	switch config.KVCacheType() {
	case "q8_0":
		n = n * 17 / 32
	case "q4_0":
		n = n * 9 / 32
	}
	return n
}

// ContextFor picks the context length: an explicit request, then the model's
// num_ctx, then the server default, then one sized to GPU memory. Only an
// explicit request may exceed what memory is estimated to hold.
func ContextFor(m *store.Model, l Load) int {
	requested := l.NumCtx
	if m.IsEmbedding() {
		if requested <= 0 {
			requested = 8192
		}
		return max(64, clampCtx(m, requested))
	}
	if requested > 0 && !l.SoftCtx {
		return max(256, clampCtx(m, requested))
	}
	vram, _ := engine.GPUMemory()
	n := requested
	if f, ok := m.Params["num_ctx"].(float64); ok && n <= 0 {
		n = int(f)
	}
	if n <= 0 {
		n = config.ContextLength()
	}
	if n <= 0 {
		switch {
		case vram >= 47<<30:
			n = 131072
		case vram >= 23<<30:
			n = 32768
		default:
			n = 8192
		}
	}
	n = clampCtx(m, n)
	ram, _ := engine.SystemMemory()
	if per := kvPerToken(m.GGUF) * int64(config.NumParallel()); per > 0 && ram > 0 {
		room := (ram+vram)*85/100 - fileSize(m.Path, m.Projector) - 1<<30
		if fit := int(room / per); fit < n {
			n = max(2048, fit/1024*1024)
		}
	}
	return n
}

// makeRoom returns an idle model to evict before loading m, or wait=true when
// room is needed but everything is in use.
func (s *Scheduler) makeRoom(m *store.Model, l Load) (victim *entry, wait bool) {
	if len(s.loaded) == 0 {
		return nil, false // nothing to gain by waiting; let the engine try
	}
	if len(s.loaded) < config.MaxLoadedModels() && s.fits(m, l) {
		return nil, false
	}
	idle := []*entry{}
	for _, e := range s.loaded {
		if !e.busy && e.refs == 0 {
			idle = append(idle, e)
		}
	}
	if len(idle) == 0 {
		return nil, true
	}
	sort.Slice(idle, func(i, j int) bool { return idle[i].lastUsed.Before(idle[j].lastUsed) })
	return idle[0], false
}

func (s *Scheduler) fits(m *store.Model, l Load) bool {
	need := fileSize(m.Path, m.Projector)*105/100 + 512<<20 +
		kvPerToken(m.GGUF)*int64(ContextFor(m, l))*int64(config.NumParallel())
	if vram, free := engine.GPUMemory(); vram > 0 {
		return need < free
	}
	total, free := engine.SystemMemory()
	return total == 0 || need < free
}

func (s *Scheduler) expire() {
	for range time.Tick(500 * time.Millisecond) {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		for _, e := range s.loaded {
			if !e.busy && e.refs == 0 && time.Now().After(e.expires) {
				s.stop(e)
				break // the map changed while unlocked
			}
		}
		s.mu.Unlock()
	}
}

// Unload stops a model once its current requests finish. It reports whether the
// model was loaded.
func (s *Scheduler) Unload(digest string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.loaded[digest]
	if e == nil {
		return false
	}
	e.expires = time.Time{}
	if !e.busy && e.refs == 0 {
		s.stop(e)
	}
	return true
}

// Info describes a loaded model.
type Info struct {
	Name    string
	Model   *store.Model
	Expires time.Time
	Size    int64
	VRAM    int64
	NumCtx  int
	Refs    int
	Loading bool
}

// Loaded lists models in memory, most recently used first.
func (s *Scheduler) Loaded() []Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	es := []*entry{}
	for _, e := range s.loaded {
		es = append(es, e)
	}
	sort.Slice(es, func(i, j int) bool { return es[i].lastUsed.After(es[j].lastUsed) })
	out := []Info{}
	for _, e := range es {
		in := Info{Name: e.name, Model: e.model, Expires: e.expires, Refs: e.refs, Loading: e.runner == nil}
		if e.runner != nil {
			in.Size, in.VRAM = e.runner.Memory()
			in.NumCtx = e.runner.Opts.NumCtx
		}
		out = append(out, in)
	}
	return out
}

// Close stops every engine.
func (s *Scheduler) Close() {
	s.mu.Lock()
	s.closed = true
	var rs []*engine.Runner
	for _, e := range s.loaded {
		if e.runner != nil {
			rs = append(rs, e.runner)
		}
	}
	s.broadcast()
	s.mu.Unlock()
	var wg sync.WaitGroup
	for _, r := range rs {
		wg.Add(1)
		go func() { defer wg.Done(); r.Stop() }()
	}
	wg.Wait()
}
