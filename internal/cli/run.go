package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/kstrlai/agent/internal/api"
	"github.com/kstrlai/agent/internal/config"
	"github.com/kstrlai/agent/internal/store"
)

// thinkFlag allows --think, --think=false and --think=high.
type thinkFlag struct{ v api.Think }

func (t *thinkFlag) String() string { return "" }
func (t *thinkFlag) Set(s string) (err error) {
	t.v, err = api.ParseThink(s)
	return
}
func (t *thinkFlag) IsBoolFlag() bool { return true }

// session is one chat in the terminal.
type session struct {
	c         *api.Client
	model     string
	caps      []string
	msgs      []api.Message
	options   map[string]any
	system    string
	format    json.RawMessage
	think     api.Think
	keep      *api.Duration
	hideThink bool
	noWrap    bool
	verbose   bool // full timing after each reply
	stats     bool // live speed, and one line after each reply
}

func run(ctx context.Context, fs *flag.FlagSet, args []string) error {
	s := &session{options: map[string]any{}}
	var think thinkFlag
	fs.Var(&think, "think", "true, false, low, medium or high")
	fs.BoolVar(&s.hideThink, "hidethinking", false, "do not show thinking")
	fs.BoolVar(&s.verbose, "verbose", false, "show detailed timings after each reply")
	fs.BoolVar(&s.noWrap, "nowordwrap", false, "do not wrap words")
	quiet := fs.Bool("quiet", false, "do not show tokens per second")
	format := fs.String("format", "", `"json", or a JSON schema`)
	keep := fs.String("keepalive", "", "how long to keep the model loaded, such as 5m or -1")
	numCtx := fs.Int("ctx", 0, "context length in tokens")
	dims := fs.Int("dimensions", 0, "embedding models: size of the output vector")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if s.format, err = parseFormat(*format); err != nil {
		return err
	}
	if *keep != "" {
		d, err := config.ParseKeepAlive(*keep)
		if err != nil {
			return err
		}
		s.keep = &api.Duration{Duration: d}
	}
	if *numCtx > 0 {
		s.options["num_ctx"] = *numCtx
	}
	s.think, s.stats = think.v, !*quiet && isTTY(os.Stderr)
	if s.c, err = connect(ctx); err != nil {
		return err
	}
	s.c.Header.Set("X-Corral-Live", "1")
	if len(pos) == 0 {
		m, err := pickModel(ctx, s.c, "completion")
		if err != nil {
			return err
		}
		pos = []string{m}
	}

	prompt := strings.Join(pos[1:], " ")
	if hasInput(os.Stdin, prompt == "") {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		prompt = strings.TrimSpace(prompt + "\n\n" + string(b))
	}
	err = s.load(ctx, pos[0])
	if api.IsNotFound(err) {
		if err = pull(ctx, s.c, pos[0], false); err == nil {
			err = s.load(ctx, pos[0])
		}
	}
	if err != nil {
		return err
	}
	if slices.Contains(s.caps, "embedding") {
		if prompt == "" {
			return errors.New("embedding models need text: corral run MODEL \"some text\"")
		}
		var r api.EmbedResponse
		if err := s.c.Do(ctx, "POST", "/api/embed", api.EmbedRequest{Model: s.model, Input: prompt, KeepAlive: s.keep, Dimensions: *dims}, &r); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(r.Embeddings[0])
	}
	if prompt != "" {
		ok, err := s.send(ctx, prompt)
		if err == nil && !ok {
			err = context.Canceled
		}
		return err
	}
	if !isTTY(os.Stdin) {
		return errors.New("no prompt given")
	}
	return s.repl(ctx)
}

// hasInput reports whether to read f as part of the prompt. Under a service
// manager or an editor, standard input can be a socket that never ends, so with
// a prompt already in hand only pipes and files count.
func hasInput(f *os.File, needed bool) bool {
	fi, err := f.Stat()
	if err != nil || isTTY(f) {
		return false
	}
	return needed || fi.Mode()&os.ModeNamedPipe != 0 || fi.Mode().IsRegular()
}

func parseFormat(f string) (json.RawMessage, error) {
	switch {
	case f == "":
		return nil, nil
	case f == "json":
		return json.RawMessage(`"json"`), nil
	case json.Valid([]byte(f)) && strings.HasPrefix(strings.TrimSpace(f), "{"):
		return json.RawMessage(f), nil
	}
	return nil, errors.New(`format must be "json" or a JSON schema`)
}

// load switches to a model, keeping settings but not messages.
func (s *session) load(ctx context.Context, name string) error {
	var r api.ShowResponse
	if err := s.c.Do(ctx, "POST", "/api/show", api.ShowRequest{Model: name}, &r); err != nil {
		return err
	}
	s.model, s.caps, s.msgs, s.system = name, r.Capabilities, r.Messages, ""
	return nil
}

var imageRE = regexp.MustCompile(`(?i)(?:'([^']+\.(?:png|jpe?g|webp|gif|bmp))'|"([^"]+\.(?:png|jpe?g|webp|gif|bmp))"|((?:\\ |\S)+\.(?:png|jpe?g|webp|gif|bmp)))`)

// attach replaces paths of existing images in a prompt with the images.
func attach(prompt string) (string, [][]byte, error) {
	var images [][]byte
	var failed error
	text := imageRE.ReplaceAllStringFunc(prompt, func(m string) string {
		p := strings.ReplaceAll(strings.Trim(m, `'"`), `\ `, " ")
		if rest, ok := strings.CutPrefix(p, "~/"); ok {
			home, _ := os.UserHomeDir()
			p = filepath.Join(home, rest)
		}
		b, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			return m // only mentions a name
		}
		if err != nil {
			failed = err
			return m
		}
		images = append(images, b)
		return ""
	})
	return strings.TrimSpace(text), images, failed
}

// send adds a prompt to the conversation and prints the reply. It returns false
// when Ctrl-C stopped it.
func (s *session) send(ctx context.Context, prompt string) (bool, error) {
	msg := api.Message{Role: "user", Content: prompt}
	if slices.Contains(s.caps, "vision") {
		var err error
		if msg.Content, msg.Images, err = attach(prompt); err != nil {
			return true, err
		}
	}
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt)
	defer cancel()
	msgs := append(slices.Clone(s.msgs), msg)
	if s.system != "" {
		msgs = append([]api.Message{{Role: "system", Content: s.system}}, msgs...)
	}

	out := &wrapper{w: os.Stdout}
	if isTTY(os.Stdout) && !s.noWrap {
		out.width, _, _ = term.GetSize(int(os.Stdout.Fd()))
	}
	st := newStatus(s.stats)
	defer st.close()
	st.set("loading " + s.model)
	var reply api.Message
	var final api.ChatResponse
	dim := isTTY(os.Stdout)
	thinking := false
	err := api.Stream(ctx, s.c, "/api/chat", api.ChatRequest{Model: s.model, Messages: msgs, Options: s.options, Format: s.format, Think: s.think, KeepAlive: s.keep},
		func(r api.ChatResponse) error {
			if l := r.Live; l != nil {
				if l.PromptTotal > 0 {
					st.set(fmt.Sprintf("reading prompt %d/%d tokens", l.PromptDone, l.PromptTotal))
				} else if l.Tokens > 0 {
					st.set(fmt.Sprintf("%.1f tok/s · %d tokens", l.TPSNow, l.Tokens))
				}
			}
			if t := r.Message.Thinking; t != "" {
				reply.Thinking += t
				if !s.hideThink {
					st.lock(func() {
						if !thinking {
							thinking = true
							if dim {
								fmt.Print("\x1b[2m")
							}
							out.write("Thinking...\n")
						}
						out.write(t)
					})
				}
			}
			if t := r.Message.Content; t != "" {
				st.lock(func() {
					if thinking {
						thinking = false
						out.write("\n...done thinking.\n\n")
						out.flush()
						if dim {
							fmt.Print("\x1b[0m")
						}
					}
					out.write(t)
				})
				reply.Content += t
			}
			if r.Done {
				final = r
			}
			return nil
		})
	out.flush()
	st.close()
	if thinking && dim {
		fmt.Print("\x1b[0m")
	}
	stopped := ctx.Err() != nil
	if err != nil && !stopped {
		if out.wrote {
			fmt.Println()
		}
		return true, err
	}
	if out.wrote {
		fmt.Println()
	}
	reply.Role = "assistant"
	if reply.Content != "" {
		s.msgs = append(s.msgs, msg, reply)
	}
	if stopped {
		return false, nil
	}
	switch m := final.Metrics; {
	case s.verbose:
		printTimings(m)
	case s.stats:
		fmt.Fprintf(os.Stderr, "\x1b[2m%.1f tok/s · %d tokens · prompt %d tokens at %.0f tok/s · %.1fs\x1b[0m\n",
			m.EvalRate(), m.EvalCount, m.PromptEvalCount, m.PromptRate(), m.TotalDuration.Seconds())
	}
	if final.DoneReason == "length" {
		fmt.Fprintln(os.Stderr, "(stopped at the token limit)")
	}
	return true, nil
}

func printTimings(m api.Metrics) {
	row := func(k, v string) { fmt.Fprintf(os.Stderr, "%-22s%s\n", k+":", v) }
	fmt.Fprintln(os.Stderr)
	row("total duration", m.TotalDuration.String())
	row("load duration", m.LoadDuration.String())
	row("prompt eval count", fmt.Sprintf("%d token(s)", m.PromptEvalCount))
	row("prompt eval cached", fmt.Sprintf("%d token(s)", m.Cached()))
	row("prompt eval duration", m.PromptEvalDuration.String())
	row("prompt eval rate", fmt.Sprintf("%.2f tokens/s", m.PromptRate()))
	row("eval count", fmt.Sprintf("%d token(s)", m.EvalCount))
	row("eval duration", m.EvalDuration.String())
	row("eval rate", fmt.Sprintf("%.2f tokens/s", m.EvalRate()))
}

// wrapper breaks streamed text at word boundaries. A width of 0 passes text
// through unchanged.
type wrapper struct {
	w     io.Writer
	width int
	col   int
	word  strings.Builder
	wordW int
	wrote bool
}

func runeWidth(r rune) int {
	switch {
	case r < 0x300:
		return 1
	case r < 0x370, r >= 0x200b && r <= 0x200f, r >= 0xfe00 && r <= 0xfe0f:
		return 0 // combining marks, joiners and variation selectors
	case r >= 0x1100 && r <= 0x115f, r >= 0x2e80 && r <= 0xa4cf, r >= 0xac00 && r <= 0xd7a3,
		r >= 0xf900 && r <= 0xfaff, r >= 0xfe30 && r <= 0xfe6f, r >= 0xff00 && r <= 0xff60,
		r >= 0x1f300 && r <= 0x1faff, r >= 0x20000 && r <= 0x3fffd:
		return 2
	}
	return 1
}

func (o *wrapper) write(s string) {
	o.wrote = o.wrote || s != ""
	if o.width < 20 {
		fmt.Fprint(o.w, s)
		return
	}
	for _, r := range s {
		w := runeWidth(r)
		switch {
		case r == '\n':
			o.flush()
			fmt.Fprint(o.w, "\n")
			o.col = 0
		case r == ' ' || r == '\t':
			o.flush()
			if r == '\t' {
				w = 8 - o.col%8
			}
			if o.col+w < o.width {
				fmt.Fprint(o.w, string(r))
				o.col += w
			}
		default:
			if w == 2 || o.wordW+w >= o.width-1 {
				o.flush() // CJK breaks anywhere; so must an overlong word
			}
			o.word.WriteRune(r)
			o.wordW += w
		}
	}
}

func (o *wrapper) flush() {
	if o.word.Len() == 0 {
		return
	}
	if o.col > 0 && o.col+o.wordW >= o.width {
		fmt.Fprint(o.w, "\n")
		o.col = 0
	}
	fmt.Fprint(o.w, o.word.String())
	o.col += o.wordW
	o.word.Reset()
	o.wordW = 0
}

// status keeps a live line at the bottom of the terminal while a reply scrolls
// above it, by reserving the last row with a scroll region.
type status struct {
	mu     sync.Mutex
	on     bool
	rows   int
	text   string
	frame  int
	ticker *time.Ticker
	done   chan struct{}
}

func newStatus(on bool) *status {
	s := &status{on: on && isTTY(os.Stdout) && isTTY(os.Stderr) && os.Getenv("TERM") != "dumb"}
	if !s.on {
		return s
	}
	s.reserve()
	if s.rows < 5 {
		s.on = false
		return s
	}
	s.ticker, s.done = time.NewTicker(100*time.Millisecond), make(chan struct{})
	go func() {
		for {
			select {
			case <-s.done:
				return
			case <-s.ticker.C:
				s.mu.Lock()
				s.draw()
				s.mu.Unlock()
			}
		}
	}()
	return s
}

// reserve makes room below the cursor, then limits scrolling to the rows above
// the last one. Setting the region moves the cursor, hence save and restore.
func (s *status) reserve() {
	_, s.rows, _ = term.GetSize(int(os.Stdout.Fd()))
	if s.rows >= 5 {
		fmt.Printf("\n\x1b[1A\x1b7\x1b[1;%dr\x1b8", s.rows-1)
	}
}

func (s *status) draw() {
	if !s.on || s.text == "" {
		return
	}
	w, rows, _ := term.GetSize(int(os.Stdout.Fd()))
	if rows != s.rows && rows >= 5 {
		fmt.Print("\x1b7\x1b[r\x1b8")
		s.reserve()
	}
	s.frame++
	t := []rune(string([]rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")[s.frame%10]) + " " + s.text)
	if len(t) >= w && w > 1 {
		t = t[:w-1]
	}
	fmt.Printf("\x1b7\x1b[%d;1H\x1b[0;2m\x1b[2K%s\x1b[0m\x1b8", s.rows, string(t))
}

func (s *status) set(t string) {
	s.mu.Lock()
	s.text = t
	s.mu.Unlock()
}

// lock runs f without the status line being drawn in the middle of it.
func (s *status) lock(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func (s *status) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return
	}
	s.on = false
	s.ticker.Stop()
	close(s.done)
	fmt.Printf("\x1b7\x1b[%d;1H\x1b[2K\x1b[r\x1b8", s.rows)
}

const replHelp = `Commands:
  /set                 Change settings (/? set)
  /show                Show details of the model (/? show)
  /load MODEL          Switch to another model or a saved session
  /save NAME           Save this chat as a model, or as a file if NAME ends in .json
  /clear               Forget the conversation
  /bye                 Leave
  /?, /help            Show help
  /? shortcuts         Show keyboard shortcuts

Use """ to begin and end a multi-line message.
`

const setHelp = `  /set parameter NAME VALUE   Set a parameter
  /set system TEXT            Set the system message
  /set format json            Reply in JSON
  /set noformat               Reply freely
  /set think [LEVEL]          Think first: low, medium or high where supported
  /set nothink                Do not think
  /set verbose                Show detailed timings
  /set quiet                  Show only tokens per second
  /set stats | nostats        Show or hide tokens per second
  /set wordwrap | nowordwrap  Wrap words or not
  /set history | nohistory    Keep prompts between sessions or not
`

const showHelp = `  /show info         Details of the model
  /show license      License
  /show modelfile    Modelfile
  /show parameters   Parameters
  /show system       System message
  /show template     Prompt template
`

const keysHelp = `  Ctrl+A / Ctrl+E   Start / end of line
  Alt+B / Alt+F     Back / forward one word
  Ctrl+K / Ctrl+U   Delete to the end / start of line
  Ctrl+W            Delete the word before the cursor
  Ctrl+L            Clear the screen
  Up / Down         Earlier prompts
  Ctrl+C            Stop the reply, or clear the line
  Ctrl+D            Leave
`

// keyReader notes Ctrl-C, which the line editor reports the same way as Ctrl-D.
type keyReader struct {
	io.Reader
	interrupted bool
}

func (k *keyReader) Read(p []byte) (int, error) {
	n, err := k.Reader.Read(p)
	k.interrupted = n > 0 && slices.Contains(p[:n], 3)
	return n, err
}

type history struct {
	lines []string
	path  string
	off   bool
}

func openHistory() *history {
	h := &history{path: filepath.Join(config.Home(), "history"), off: config.NoHistory()}
	if b, err := os.ReadFile(h.path); err == nil && !h.off {
		h.lines = strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	return h
}

func (h *history) Len() int        { return len(h.lines) }
func (h *history) At(i int) string { return h.lines[len(h.lines)-1-i] }
func (h *history) Add(l string) {
	if strings.TrimSpace(l) == "" || (len(h.lines) > 0 && h.lines[len(h.lines)-1] == l) {
		return
	}
	h.lines = append(h.lines, l)
	if len(h.lines) > 500 {
		h.lines = h.lines[len(h.lines)-500:]
	}
	if !h.off {
		_ = config.WriteFileAtomic(h.path, []byte(strings.Join(h.lines, "\n")+"\n"), 0o600)
	}
}

func (s *session) repl(ctx context.Context) error {
	keys := &keyReader{Reader: os.Stdin}
	t := term.NewTerminal(struct {
		io.Reader
		io.Writer
	}{keys, os.Stdout}, "")
	hist := openHistory()
	t.History = hist
	// readLine enters raw mode only while editing, so that Ctrl-C during a reply
	// arrives as a signal.
	readLine := func(prompt string) (string, error) {
		old, err := term.MakeRaw(int(os.Stdin.Fd()))
		if err != nil {
			return "", err
		}
		defer term.Restore(int(os.Stdin.Fd()), old)
		if w, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil && w > 0 {
			_ = t.SetSize(w, h)
		}
		t.SetBracketedPasteMode(true)
		defer t.SetBracketedPasteMode(false)
		t.SetPrompt(prompt)
		return t.ReadLine()
	}

	fmt.Printf("%s. Type a message, or /? for help.\n", s.model)
	var multi *strings.Builder // open """ message
	var multiSystem bool
	pasted := []string{}
	for {
		prompt := ">>> "
		if multi != nil || len(pasted) > 0 {
			prompt = "... "
		}
		line, err := readLine(prompt)
		if errors.Is(err, term.ErrPasteIndicator) {
			pasted = append(pasted, line) // more lines, or Enter, follow
			continue
		}
		if errors.Is(err, io.EOF) {
			fmt.Println()
			if keys.interrupted {
				if multi == nil && len(pasted) == 0 && line == "" {
					fmt.Println("Use Ctrl+D or /bye to leave.")
				}
				multi, pasted = nil, nil
				// The editor keeps no state worth saving after an interrupt.
				t = term.NewTerminal(struct {
					io.Reader
					io.Writer
				}{keys, os.Stdout}, "")
				t.History = hist
				continue
			}
			return nil
		}
		if err != nil {
			return err
		}
		if len(pasted) > 0 {
			line, pasted = strings.TrimRight(strings.Join(append(pasted, line), "\n"), "\n"), nil
		}

		if multi != nil {
			before, _, closed := strings.Cut(line, `"""`)
			multi.WriteString(before)
			if !closed {
				multi.WriteString("\n")
				continue
			}
			line, multi = multi.String(), nil
			if multiSystem {
				s.setSystem(line)
				continue
			}
		} else {
			head := ""
			if rest, ok := strings.CutPrefix(line, "/set system "); ok {
				head, line = "/set system ", strings.TrimSpace(rest)
			}
			if rest, ok := strings.CutPrefix(line, `"""`); ok {
				if body, _, closed := strings.Cut(rest, `"""`); closed {
					line = body
				} else {
					multi, multiSystem = &strings.Builder{}, head != ""
					multi.WriteString(rest + "\n")
					continue
				}
			}
			line = head + line
			if strings.HasPrefix(line, "/") && !isPath(line) {
				quit, err := s.command(ctx, line, hist)
				if err != nil {
					fmt.Println("Error:", err)
				}
				if quit {
					return nil
				}
				continue
			}
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		if _, err := s.send(ctx, line); err != nil {
			fmt.Println("Error:", err)
		}
		fmt.Println()
	}
}

// isPath tells a dropped image path from a command.
func isPath(line string) bool {
	first, _, _ := strings.Cut(line, " ")
	return strings.Count(first, "/") > 1
}

func (s *session) setSystem(text string) {
	s.system = strings.Trim(strings.TrimSpace(text), `"`)
	fmt.Println("Set the system message.")
}

func (s *session) command(ctx context.Context, line string, h *history) (quit bool, err error) {
	f := strings.Fields(line)
	arg := func(i int) string {
		if i < len(f) {
			return f[i]
		}
		return ""
	}
	switch f[0] {
	case "/bye", "/exit", "/quit":
		return true, nil
	case "/?", "/help":
		switch strings.TrimPrefix(arg(1), "/") {
		case "set":
			fmt.Print(setHelp)
		case "show":
			fmt.Print(showHelp)
		case "shortcut", "shortcuts":
			fmt.Print(keysHelp)
		default:
			fmt.Print(replHelp)
		}
	case "/clear":
		s.msgs = nil
		fmt.Println("Cleared the conversation.")
	case "/load":
		if arg(1) == "" {
			return false, errors.New("usage: /load MODEL")
		}
		if err := s.loadSaved(ctx, arg(1)); err != nil {
			return false, err
		}
		fmt.Println("Loaded", s.model)
	case "/save":
		if arg(1) == "" {
			return false, errors.New("usage: /save NAME")
		}
		if err := s.save(ctx, arg(1)); err != nil {
			return false, err
		}
		fmt.Println("Saved", arg(1))
	case "/show":
		var r api.ShowResponse
		if err := s.c.Do(ctx, "POST", "/api/show", api.ShowRequest{Model: s.model}, &r); err != nil {
			return false, err
		}
		switch arg(1) {
		case "info", "":
			showInfo(os.Stdout, &r, false)
		case "license", "modelfile", "template":
			fmt.Println(showPart(&r, arg(1)))
		case "parameters":
			fmt.Println(r.Parameters)
			if len(s.options) > 0 {
				fmt.Println("\nSet in this session:")
			}
			keys := []string{}
			for k := range s.options {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Printf("%-20s %v\n", k, s.options[k])
			}
		case "system":
			if s.system != "" {
				fmt.Println(s.system)
			} else {
				fmt.Println(r.System)
			}
		default:
			fmt.Print(showHelp)
		}
	case "/set":
		return false, s.set(line, arg, f, h)
	default:
		return false, fmt.Errorf("unknown command %s; type /? for help", f[0])
	}
	return false, nil
}

func (s *session) set(line string, arg func(int) string, f []string, h *history) error {
	done := func(t string) { fmt.Println("Set " + t + ".") }
	switch arg(1) {
	case "parameter":
		if len(f) < 4 {
			return errors.New("usage: /set parameter NAME VALUE")
		}
		v, err := store.ParseParam(f[2], strings.Join(f[3:], " "))
		if err != nil {
			return err
		}
		if f[2] == "stop" {
			old, _ := s.options["stop"].([]any)
			v = append(old, v)
		}
		s.options[f[2]] = v
		done(fmt.Sprintf("parameter %s to %v", f[2], v))
	case "system":
		_, text, _ := strings.Cut(line, "system")
		s.setSystem(text)
	case "format":
		if arg(2) != "json" {
			return errors.New("usage: /set format json")
		}
		s.format = json.RawMessage(`"json"`)
		done("format to JSON")
	case "noformat":
		s.format = nil
		done("format to free text")
	case "think", "nothink":
		if !slices.Contains(s.caps, "thinking") {
			return fmt.Errorf("%s does not support thinking", s.model)
		}
		v := first(arg(2), "true")
		if arg(1) == "nothink" {
			v = "false"
		}
		t, err := api.ParseThink(v)
		if err != nil {
			return err
		}
		s.think = t
		done("thinking to " + v)
	case "verbose", "quiet":
		s.verbose = arg(1) == "verbose"
		done(arg(1) + " mode")
	case "stats", "nostats":
		s.stats = arg(1) == "stats"
		done(arg(1))
	case "wordwrap", "nowordwrap":
		s.noWrap = arg(1) == "nowordwrap"
		done(arg(1))
	case "history", "nohistory":
		h.off = arg(1) == "nohistory"
		done(arg(1))
	default:
		fmt.Print(setHelp)
	}
	return nil
}

func first(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// saved is the file format of /save NAME.json.
type saved struct {
	Model    string         `json:"model"`
	System   string         `json:"system,omitempty"`
	Options  map[string]any `json:"options,omitempty"`
	Messages []api.Message  `json:"messages"`
}

func (s *session) save(ctx context.Context, name string) error {
	if strings.HasSuffix(name, ".json") {
		b, err := json.MarshalIndent(saved{s.model, s.system, s.options, s.msgs}, "", "  ")
		if err != nil {
			return err
		}
		return config.WriteFileAtomic(name, b, 0o600)
	}
	return api.Stream(ctx, s.c, "/api/create", api.CreateRequest{Model: name, From: s.model, System: s.system, Parameters: s.options, Messages: s.msgs},
		func(api.ProgressResponse) error { return nil })
}

func (s *session) loadSaved(ctx context.Context, name string) error {
	if !strings.HasSuffix(name, ".json") {
		return s.load(ctx, name)
	}
	b, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	if !utf8.Valid(b) {
		return errors.New("not a saved session")
	}
	var v saved
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	if err := s.load(ctx, v.Model); err != nil {
		return err
	}
	s.system, s.msgs = v.System, v.Messages
	if v.Options != nil {
		s.options = v.Options
	}
	return nil
}

func bench(ctx context.Context, fs *flag.FlagSet, args []string) error {
	runs := fs.Int("runs", 3, "number of measured runs")
	prompt := fs.Int("prompt", 512, "approximate prompt length in tokens")
	gen := fs.Int("tokens", 128, "tokens to generate")
	asJSON := fs.Bool("json", false, "print JSON")
	pos, err := parseN(fs, args, 1)
	if err != nil {
		return err
	}
	if *runs < 1 || *prompt < 1 || *gen < 1 {
		return errors.New("runs, prompt and tokens must be positive")
	}
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	no := false
	options := map[string]any{"num_predict": *gen, "temperature": 0, "num_ctx": max(2048, *prompt*2+*gen)}
	if err := c.Do(ctx, "POST", "/api/generate", api.GenerateRequest{Model: pos[0], Options: options, Stream: &no}, nil); err != nil {
		return err
	}
	type sample struct {
		Prompt       float64 `json:"prompt_tps"`
		Eval         float64 `json:"eval_tps"`
		PromptTokens int     `json:"prompt_tokens"`
		Tokens       int     `json:"tokens"`
	}
	var got []sample
	for i := range *runs {
		// A different first word each time keeps the prompt cache out of it, and
		// raw mode avoids the template.
		text := fmt.Sprintf("Run %d%d. ", time.Now().UnixNano(), i) + strings.Repeat("The quick brown fox jumps over the lazy dog. ", max(1, *prompt/10)) + "\nWrite a long story:\n"
		var r api.GenerateResponse
		if err := c.Do(ctx, "POST", "/api/generate", api.GenerateRequest{Model: pos[0], Prompt: text, Raw: true, Options: options, Stream: &no}, &r); err != nil {
			return err
		}
		v := sample{r.PromptRate(), r.EvalRate(), r.PromptEvalCount - r.Cached(), r.EvalCount}
		got = append(got, v)
		if !*asJSON {
			fmt.Printf("run %d   prompt %8.1f tok/s (%d tokens)   generation %7.1f tok/s (%d tokens)\n", i+1, v.Prompt, v.PromptTokens, v.Eval, v.Tokens)
		}
	}
	mean := func(f func(sample) float64) (t float64) {
		for _, v := range got {
			t += f(v) / float64(len(got))
		}
		return
	}
	p, e := mean(func(v sample) float64 { return v.Prompt }), mean(func(v sample) float64 { return v.Eval })
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"model": pos[0], "runs": got, "prompt_tps": p, "eval_tps": e})
	}
	fmt.Printf("mean    prompt %8.1f tok/s                 generation %7.1f tok/s\n", p, e)
	return nil
}
