package engine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kstrlai/agent/internal/config"
)

// Options are the settings fixed when a model is loaded.
type Options struct {
	Alias     string // model name shown in replies
	ModelPath string
	Projector string
	Adapters  []string
	Template  string // Jinja override
	NumCtx    int    // per request
	Parallel  int
	Embedding bool
	Shift     bool
	NumGPU    *int // nil = let the engine fit layers to memory
	MainGPU   *int
	NumBatch  int
	NumThread int
	UseMMap   *bool
}

// Runner is a llama-server process serving one model.
type Runner struct {
	Opts Options
	base string
	key  string
	cmd  *exec.Cmd
	http *http.Client
	tmpl string
	done chan struct{}

	mu      sync.Mutex
	tail    []string // recent log lines, for error messages
	offload string
	mem     map[string]float64 // MiB by device
	err     error
}

func libEnv(bin string) []string {
	dir, env := filepath.Dir(bin), os.Environ()
	switch runtime.GOOS {
	case "linux":
		env = append(env, "LD_LIBRARY_PATH="+strings.TrimSuffix(dir+":"+os.Getenv("LD_LIBRARY_PATH"), ":"))
	case "darwin":
		env = append(env, "DYLD_LIBRARY_PATH="+strings.TrimSuffix(dir+":"+os.Getenv("DYLD_LIBRARY_PATH"), ":"))
	}
	// OpenMP threads spin while they wait. With two engines on the CPU, the
	// spinners of one keep the other's threads from running and both all but stop.
	if os.Getenv("GOMP_SPINCOUNT") == "" && os.Getenv("OMP_WAIT_POLICY") == "" {
		env = append(env, "GOMP_SPINCOUNT=2000")
	}
	return env
}

func (o Options) args(port int, tmplFile string) []string {
	par := max(1, o.Parallel)
	a := []string{
		"--model", o.ModelPath, "--host", "127.0.0.1", "--port", strconv.Itoa(port),
		"--no-ui", "--alias", o.Alias, "--offline", "--jinja", "-lv", "4", "--no-log-timestamps", "--log-colors", "off",
		"-c", strconv.Itoa(o.NumCtx * par), "-np", strconv.Itoa(par),
	}
	add := func(s ...string) { a = append(a, s...) }
	if o.Projector != "" {
		add("--mmproj", o.Projector)
	}
	for _, p := range o.Adapters {
		add("--lora", p)
	}
	if tmplFile != "" {
		add("--chat-template-file", tmplFile)
	}
	switch {
	case o.Embedding:
		// Each input must fit in a single physical batch.
		add("--embedding", "-b", strconv.Itoa(o.NumCtx), "-ub", strconv.Itoa(o.NumCtx))
	case o.NumBatch > 0:
		add("-b", strconv.Itoa(o.NumBatch), "-ub", strconv.Itoa(o.NumBatch))
	}
	if o.Shift {
		add("--context-shift")
	}
	if o.NumGPU != nil && *o.NumGPU >= 0 {
		add("-ngl", strconv.Itoa(*o.NumGPU))
	}
	if o.MainGPU != nil {
		add("--split-mode", "none", "--main-gpu", strconv.Itoa(*o.MainGPU))
	}
	if o.NumThread > 0 {
		add("-t", strconv.Itoa(o.NumThread))
	}
	if o.UseMMap != nil {
		mode := "none"
		if *o.UseMMap {
			mode = "mmap"
		}
		add("--load-mode", mode)
	}
	if k := config.KVCacheType(); k != "" {
		add("--cache-type-k", k, "--cache-type-v", k)
	}
	if f := config.FlashAttention(); f != "" {
		add("--flash-attn", f)
	}
	return a
}

// Start launches the engine and waits for the model to be ready. Cancelling ctx
// abandons the load.
func Start(ctx context.Context, o Options) (*Runner, error) {
	bin, err := Find()
	if err != nil {
		return nil, err
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	secret := make([]byte, 16)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	r := &Runner{
		Opts: o, base: fmt.Sprintf("http://127.0.0.1:%d", port), key: hex.EncodeToString(secret),
		http: &http.Client{Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 32}},
		done: make(chan struct{}), mem: map[string]float64{},
	}
	if o.Template != "" {
		f, err := os.CreateTemp("", "corral-template-*.jinja")
		if err != nil {
			return nil, err
		}
		_, err = f.WriteString(o.Template)
		f.Close()
		r.tmpl = f.Name()
		if err != nil {
			os.Remove(r.tmpl)
			return nil, err
		}
	}
	args := o.args(port, r.tmpl)
	slog.Debug("starting engine", "bin", bin, "args", args)
	r.cmd = exec.Command(bin, args...)
	// The key stops other local users from reaching the engine directly.
	r.cmd.Env = append(libEnv(bin), "LLAMA_API_KEY="+r.key)
	r.cmd.SysProcAttr = sysProcAttr()
	pr, pw := io.Pipe()
	r.cmd.Stdout, r.cmd.Stderr = pw, pw
	if err := startProcess(r.cmd); err != nil {
		os.Remove(r.tmpl)
		return nil, fmt.Errorf("starting the engine: %w", err)
	}
	go r.readLog(pr)
	go func() {
		err := r.cmd.Wait()
		pw.Close()
		r.mu.Lock()
		r.err = err
		r.mu.Unlock()
		if r.tmpl != "" {
			os.Remove(r.tmpl)
		}
		close(r.done)
	}()

	ctx, cancel := context.WithTimeout(ctx, config.LoadTimeout())
	defer cancel()
	for {
		select {
		case <-r.done:
			return nil, r.exitError()
		case <-ctx.Done():
			r.Stop()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, errors.New("timed out loading the model; raise CORRAL_LOAD_TIMEOUT if it is large or on slow storage")
			}
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, r.base+"/health", nil)
		if resp, err := r.http.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return r, nil
			}
		}
	}
}

var bufRE = regexp.MustCompile(`:\s+(\S+)\s+(?:model|KV|RS|compute|output) buffer size =\s+([\d.]+) MiB`)

func (r *Runner) readLog(src io.Reader) {
	sc := bufio.NewScanner(src)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		line := sc.Text()
		slog.Debug("engine", "log", line)
		r.mu.Lock()
		if strings.Contains(line, "layers to GPU") && strings.Contains(line, "offloaded") {
			// Fitting layers to memory does trial loads; only the last one counts.
			r.mem = map[string]float64{}
			_, r.offload, _ = strings.Cut(line, "offloaded ")
		}
		if m := bufRE.FindStringSubmatch(line); m != nil {
			v, _ := strconv.ParseFloat(m[2], 64)
			r.mem[m[1]] += v
		}
		if strings.HasPrefix(line, "E ") || strings.Contains(strings.ToLower(line), "error") || strings.Contains(line, "failed") {
			r.tail = append(r.tail, strings.TrimPrefix(line, "E "))
			if len(r.tail) > 8 {
				r.tail = r.tail[1:]
			}
		}
		r.mu.Unlock()
	}
	// Keep draining so an over-long line cannot block the engine.
	_, _ = io.Copy(io.Discard, src)
}

func (r *Runner) exitError() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	msg := "the engine stopped unexpectedly"
	if r.err != nil {
		msg += " (" + r.err.Error() + ")"
	}
	if len(r.tail) > 0 {
		msg += ": " + strings.Join(r.tail[max(0, len(r.tail)-3):], "; ")
	}
	return errors.New(msg)
}

// Memory returns bytes in use overall and on GPUs.
func (r *Runner) Memory() (total, vram int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for dev, mib := range r.mem {
		b := int64(mib * (1 << 20))
		total += b
		// CPU, CPU_Mapped, CPU_REPACK, CUDA_Host and AMX (a CPU matrix unit) all
		// live in system memory.
		if !strings.HasPrefix(dev, "CPU") && !strings.HasSuffix(dev, "_Host") && dev != "BLAS" && dev != "AMX" {
			vram += b
		}
	}
	return
}

// Exited reports whether the process has gone away.
func (r *Runner) Exited() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

// Stop ends the process and waits for it.
func (r *Runner) Stop() {
	if r.Exited() {
		return
	}
	interrupt(r.cmd.Process)
	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
		_ = r.cmd.Process.Kill()
		<-r.done
	}
}

// Error is an error reply from the engine.
type Error struct {
	Code         int
	Message      string
	Type         string
	PromptTokens int
	NumCtx       int
}

func (e *Error) Error() string { return e.Message }

// ContextExceeded reports whether the prompt was too long.
func (e *Error) ContextExceeded() bool { return e.Type == "exceed_context_size_error" }

// Request sends body to path. Non-200 replies become *Error.
func (r *Runner) Request(ctx context.Context, path string, body any) (*http.Response, error) {
	b, ok := body.([]byte)
	if !ok {
		var err error
		if b, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.base+path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.key)
	resp, err := r.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		select {
		case <-r.done:
			return nil, r.exitError()
		case <-time.After(200 * time.Millisecond):
		}
		return nil, fmt.Errorf("engine: %w", err)
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return nil, ParseError(resp.StatusCode, raw)
}

// ParseError decodes the engine's error JSON.
func ParseError(code int, raw []byte) *Error {
	var e struct {
		Error struct {
			Message      string `json:"message"`
			Type         string `json:"type"`
			PromptTokens int    `json:"n_prompt_tokens"`
			NumCtx       int    `json:"n_ctx"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &e) != nil || e.Error.Message == "" {
		e.Error.Message = strings.TrimSpace(string(raw))
	}
	return &Error{code, e.Error.Message, e.Error.Type, e.Error.PromptTokens, e.Error.NumCtx}
}

// JSON sends body and decodes the reply into out.
func (r *Runner) JSON(ctx context.Context, path string, body, out any) error {
	resp, err := r.Request(ctx, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(out)
}

// Tokenize converts text to token ids.
func (r *Runner) Tokenize(ctx context.Context, text string, special bool) ([]int, error) {
	var out struct {
		Tokens []int `json:"tokens"`
	}
	err := r.JSON(ctx, "/tokenize", map[string]any{"content": text, "add_special": special, "parse_special": true}, &out)
	return out.Tokens, err
}

// Detokenize converts token ids to text.
func (r *Runner) Detokenize(ctx context.Context, tokens []int) (string, error) {
	var out struct {
		Content string `json:"content"`
	}
	err := r.JSON(ctx, "/detokenize", map[string]any{"tokens": tokens}, &out)
	return out.Content, err
}

// ErrInterrupted means the engine died partway through a reply.
var ErrInterrupted = errors.New("the engine stopped partway through the reply")

// Events reads a server-sent event stream, calling fn with each data payload.
func Events(body io.Reader, fn func([]byte) error) error {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	for sc.Scan() {
		data, ok := bytes.CutPrefix(sc.Bytes(), []byte("data: "))
		if !ok {
			continue
		}
		if bytes.Equal(data, []byte("[DONE]")) {
			return nil
		}
		if err := fn(data); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return ErrInterrupted
}
