// Package cli implements the corral command.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/kstrlai/agent/internal/api"
	"github.com/kstrlai/agent/internal/config"
	"github.com/kstrlai/agent/internal/engine"
	"github.com/kstrlai/agent/internal/server"
)

const usage = `Run large language models on this machine.

Usage:
  corral <command> [arguments]

Chat and run:
  run MODEL [PROMPT]    Chat with a model, or answer one prompt
  launch [TOOL]         Start Claude Code or another coding agent on a local model
  ui                    Open the web UI
  bench MODEL           Measure prompt and generation speed

Models:
  pull MODEL            Download a model
  create MODEL          Build a model from a Modelfile
  list, ls              List installed models
  show MODEL            Show details of a model
  cp SOURCE DEST        Copy a model
  rm MODEL...           Remove models
  ps                    List models in memory
  stop MODEL            Unload a model from memory

System:
  serve                 Run the server in the foreground
  engine                Show or install the inference engine
  version               Show version information
  help [COMMAND]        Show help

Models come from Hugging Face (hf.co/OWNER/REPO:QUANT) or the Ollama library.
`

type command struct {
	args string
	run  func(context.Context, *flag.FlagSet, []string) error
}

var commands map[string]command

func init() {
	commands = map[string]command{
		"serve":   {"", serve},
		"run":     {"MODEL [PROMPT]", run},
		"launch":  {"[TOOL] [--model MODEL] [-- TOOL ARGS]", launchCmd},
		"ui":      {"", ui},
		"bench":   {"MODEL", bench},
		"pull":    {"MODEL", pullCmd},
		"create":  {"MODEL [-f Modelfile]", create},
		"list":    {"[PREFIX]", list},
		"ls":      {"[PREFIX]", list},
		"show":    {"MODEL", show},
		"cp":      {"SOURCE DEST", cp},
		"rm":      {"MODEL...", rm},
		"ps":      {"", ps},
		"stop":    {"MODEL", stop},
		"engine":  {"[status|install]", engineCmd},
		"version": {"", version},
	}
}

// errUsage asks for the command's help to be shown.
var errUsage = errors.New("usage")

// Main runs the command line and returns the exit code.
func Main(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || (args[0] == "help" && len(args) == 1) {
		fmt.Print(usage)
		return 0
	}
	name, args := args[0], args[1:]
	if name == "help" {
		name, args = args[0], []string{"-h"}
	}
	if name == "-v" || name == "--version" {
		name = "version"
	}
	c, ok := commands[name]
	if !ok {
		fmt.Fprintf(os.Stderr, "corral: unknown command %q\nRun \"corral help\" to see what is available.\n", name)
		return 2
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage:\n  corral %s %s\n", name, c.args)
		n := 0
		fs.VisitAll(func(*flag.Flag) { n++ })
		if n > 0 {
			fmt.Fprintln(fs.Output(), "\nFlags:")
			fs.PrintDefaults()
		}
		if name == "serve" {
			fmt.Fprint(fs.Output(), "\nEnvironment:\n"+config.EnvHelp)
		}
		if name == "launch" {
			fmt.Fprint(fs.Output(), launchHelp())
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if name != "run" { // run handles Ctrl-C per reply
		ctx, cancel = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer cancel()
	}
	err := c.run(ctx, fs, args)
	var exit *exec.ExitError
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errUsage):
		fs.Usage()
		return 2
	case errors.As(err, &exit):
		return max(1, exit.ExitCode())
	case ctx.Err() != nil:
		return 130
	}
	fmt.Fprintln(os.Stderr, "Error:", err)
	return 1
}

// parse allows flags before, between and after positional arguments. Anything
// after "--" is positional.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos, tail []string
	for i, a := range args {
		if a == "--" {
			args, tail = args[:i], args[i+1:]
			break
		}
	}
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			os.Exit(2) // the flag package has printed the problem
		}
		if fs.NArg() == 0 {
			return append(pos, tail...), nil
		}
		pos, args = append(pos, fs.Arg(0)), fs.Args()[1:]
	}
}

// parseN is parse for commands taking exactly n arguments.
func parseN(fs *flag.FlagSet, args []string, n int) ([]string, error) {
	pos, err := parse(fs, args)
	if err == nil && len(pos) != n {
		err = errUsage
	}
	return pos, err
}

func isTTY(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

// connect returns a client, starting a background server if none is running.
func connect(ctx context.Context) (*api.Client, error) {
	c := api.NewClient()
	err := c.Ping(ctx)
	var status api.StatusError
	if err == nil {
		return c, nil
	}
	if errors.As(err, &status) {
		return nil, fmt.Errorf("server at %s: %w", c.Base, err)
	}
	u, _ := url.Parse(c.Base)
	if ip := net.ParseIP(u.Hostname()); u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, fmt.Errorf("cannot reach the server at %s: %w", c.Base, err)
	}
	if err := ensureEngine(ctx); err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	logPath := filepath.Join(config.Home(), "logs", "server.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return nil, err
	}
	out, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	defer out.Close()
	cmd := exec.Command(self, "serve")
	cmd.Stdout, cmd.Stderr, cmd.SysProcAttr = out, out, detached()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	gone := make(chan struct{})
	go func() { _ = cmd.Wait(); close(gone) }()
	for deadline := time.After(20 * time.Second); ; {
		if c.Ping(ctx) == nil {
			return c, nil
		}
		select {
		case <-gone:
			b, _ := os.ReadFile(logPath)
			return nil, fmt.Errorf("the server did not start:\n%s", strings.TrimSpace(string(b)))
		case <-deadline:
			return nil, fmt.Errorf("the server did not answer; see %s", logPath)
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// ensureEngine downloads llama.cpp the first time it is needed.
func ensureEngine(ctx context.Context) error {
	if _, err := engine.Find(); !errors.Is(err, engine.ErrNotInstalled) {
		return err
	}
	fmt.Fprintln(os.Stderr, "Installing the llama.cpp inference engine (first run only)")
	return installEngine(ctx, "", false)
}

func installEngine(ctx context.Context, flavor string, force bool) error {
	b := &bar{}
	defer b.end()
	return engine.Install(ctx, flavor, force, b.set)
}

// bar draws download progress, or plain status lines when not on a terminal.
type bar struct {
	status string
	drawn  bool
	last   time.Time
	marks  []mark // recent samples, for the speed
}

type mark struct {
	t time.Time
	n int64
}

func (b *bar) set(status string, done, total int64) {
	tty := isTTY(os.Stderr)
	if status != b.status {
		b.end()
		b.status, b.marks = status, nil
		if !tty {
			fmt.Fprintln(os.Stderr, status)
		}
	} else if time.Since(b.last) < 100*time.Millisecond && done < total {
		return
	}
	if !tty {
		return
	}
	b.last, b.drawn = time.Now(), true
	line := status
	if total > 0 {
		b.marks = append(b.marks, mark{b.last, done})
		if len(b.marks) > 50 {
			b.marks = b.marks[1:]
		}
		w, _, _ := term.GetSize(int(os.Stderr.Fd()))
		tail := fmt.Sprintf(" %3d%%  %s/%s", done*100/total, size(done), size(total))
		if f := b.marks[0]; done > f.n {
			rate := float64(done-f.n) / b.last.Sub(f.t).Seconds()
			tail += fmt.Sprintf("  %s/s", size(int64(rate)))
			if done < total {
				tail += "  " + (time.Duration(float64(total-done)/rate) * time.Second).String()
			}
		}
		if r := []rune(line); len(r) > 40 {
			line = string(r[:39]) + "…"
		}
		if n := min(30, w-len([]rune(line))-len(tail)-3); n >= 5 {
			full := int(int64(n) * done / total)
			line += " " + strings.Repeat("█", full) + strings.Repeat("░", n-full)
		}
		line += tail
	}
	fmt.Fprintf(os.Stderr, "\r\x1b[K%s", line)
}

func (b *bar) end() {
	if b.drawn {
		fmt.Fprintln(os.Stderr)
		b.drawn = false
	}
}

func size(n int64) string {
	f := float64(n)
	for _, u := range []string{"B", "KB", "MB", "GB"} {
		if f < 1000 || u == "GB" {
			if u == "B" || f >= 100 {
				return fmt.Sprintf("%.0f %s", f, u)
			}
			return fmt.Sprintf("%.1f %s", f, u)
		}
		f /= 1000
	}
	return ""
}

// ago describes a time relative to now.
func ago(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	if t.Year() > 2100 || t.Year() < 2000 {
		return "forever"
	}
	d := time.Since(t)
	form := "%s ago"
	if d < 0 {
		d, form = -d, "%s from now"
	}
	unit := func(n float64, u string) string {
		k := int(math.Round(n))
		if k != 1 {
			u += "s"
		}
		return fmt.Sprintf(form, fmt.Sprintf("%d %s", k, u))
	}
	switch {
	case d < time.Minute:
		return unit(d.Seconds(), "second")
	case d < time.Hour:
		return unit(d.Minutes(), "minute")
	case d < 48*time.Hour:
		return unit(d.Hours(), "hour")
	case d < 60*24*time.Hour:
		return unit(d.Hours()/24, "day")
	}
	return unit(d.Hours()/24/30, "month")
}

func table(header string, rows [][]string) {
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 4, ' ', 0)
	fmt.Fprintln(w, header)
	for _, r := range rows {
		fmt.Fprintln(w, strings.Join(r, "\t"))
	}
	w.Flush()
}

func serve(ctx context.Context, fs *flag.FlagSet, args []string) error {
	if _, err := parseN(fs, args, 0); err != nil {
		return err
	}
	level := slog.LevelInfo
	if config.Debug() {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))
	if err := ensureEngine(ctx); err != nil {
		slog.Warn("no inference engine yet", "err", err) // the UI can install it
	}
	return server.New().Run(ctx)
}

func ui(ctx context.Context, fs *flag.FlagSet, args []string) error {
	if _, err := parseN(fs, args, 0); err != nil {
		return err
	}
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	fmt.Println(c.Base)
	open := []string{"xdg-open", c.Base}
	switch runtime.GOOS {
	case "darwin":
		open[0] = "open"
	case "windows":
		open = []string{"rundll32", "url.dll,FileProtocolHandler", c.Base}
	}
	_ = exec.Command(open[0], open[1:]...).Start() // the address is printed anyway
	return nil
}

func pullCmd(ctx context.Context, fs *flag.FlagSet, args []string) error {
	insecure := fs.Bool("insecure", false, "allow registries without TLS")
	pos, err := parseN(fs, args, 1)
	if err != nil {
		return err
	}
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	return pull(ctx, c, pos[0], *insecure)
}

func pull(ctx context.Context, c *api.Client, name string, insecure bool) error {
	b := &bar{}
	defer b.end()
	return api.Stream(ctx, c, "/api/pull", api.PullRequest{Model: name, Insecure: insecure}, func(p api.ProgressResponse) error {
		b.set(p.Status, p.Completed, p.Total)
		return nil
	})
}

func list(ctx context.Context, fs *flag.FlagSet, args []string) error {
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	var r api.ListResponse
	if err := c.Do(ctx, "GET", "/api/tags", nil, &r); err != nil {
		return err
	}
	rows := [][]string{}
	for _, m := range r.Models {
		if len(pos) == 0 || strings.HasPrefix(strings.ToLower(m.Name), strings.ToLower(pos[0])) {
			rows = append(rows, []string{m.Name, m.Digest[:min(12, len(m.Digest))], size(m.Size), ago(m.ModifiedAt)})
		}
	}
	table("NAME\tID\tSIZE\tMODIFIED", rows)
	return nil
}

func ps(ctx context.Context, fs *flag.FlagSet, args []string) error {
	if _, err := parseN(fs, args, 0); err != nil {
		return err
	}
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	var r api.ProcessResponse
	if err := c.Do(ctx, "GET", "/api/ps", nil, &r); err != nil {
		return err
	}
	rows := [][]string{}
	for _, m := range r.Models {
		proc := "100% CPU"
		if m.SizeVRAM >= m.Size && m.Size > 0 {
			proc = "100% GPU"
		} else if m.SizeVRAM > 0 {
			g := m.SizeVRAM * 100 / m.Size
			proc = fmt.Sprintf("%d%%/%d%% CPU/GPU", 100-g, g)
		}
		rows = append(rows, []string{m.Name, m.Digest[:min(12, len(m.Digest))], size(m.Size), proc, fmt.Sprint(m.ContextLength), ago(m.ExpiresAt)})
	}
	table("NAME\tID\tSIZE\tPROCESSOR\tCONTEXT\tUNTIL", rows)
	return nil
}

func stop(ctx context.Context, fs *flag.FlagSet, args []string) error {
	pos, err := parseN(fs, args, 1)
	if err != nil {
		return err
	}
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	return c.Do(ctx, "POST", "/api/chat", api.ChatRequest{Model: pos[0], KeepAlive: &api.Duration{}}, nil)
}

func cp(ctx context.Context, fs *flag.FlagSet, args []string) error {
	pos, err := parseN(fs, args, 2)
	if err != nil {
		return err
	}
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	if err := c.Do(ctx, "POST", "/api/copy", api.CopyRequest{Source: pos[0], Destination: pos[1]}, nil); err != nil {
		return err
	}
	fmt.Printf("copied %s to %s\n", pos[0], pos[1])
	return nil
}

func rm(ctx context.Context, fs *flag.FlagSet, args []string) error {
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return errUsage
	}
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	for _, m := range pos {
		if err := c.Do(ctx, "DELETE", "/api/delete", api.ShowRequest{Model: m}, nil); err != nil {
			return err
		}
		fmt.Println("deleted", m)
	}
	return nil
}

func version(ctx context.Context, fs *flag.FlagSet, args []string) error {
	if _, err := parseN(fs, args, 0); err != nil {
		return err
	}
	fmt.Println("corral version", config.Version, "with llama.cpp", engine.Release)
	var v struct{ Version string }
	c := api.NewClient()
	if err := c.Do(ctx, "GET", "/api/version", nil, &v); err != nil {
		fmt.Println("no server is running at", c.Base)
	} else if v.Version != config.Version {
		fmt.Println("the running server is version", v.Version)
	}
	return nil
}

func engineCmd(ctx context.Context, fs *flag.FlagSet, args []string) error {
	flavor := fs.String("flavor", "", "build to install: cpu, vulkan, cuda12, cuda13 or metal (default: detected)")
	force := fs.Bool("force", false, "reinstall even if an engine is present")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	switch {
	case len(pos) == 0 || pos[0] == "status":
		path, err := engine.Find()
		if err != nil {
			fmt.Printf("%v\ndetected hardware: %s\n", err, engine.DetectFlavor())
			return nil
		}
		fmt.Println("engine:", path)
		if f := engine.InstalledFlavor(); f != "" {
			fmt.Println("build: ", f, engine.Release)
		}
		for _, d := range engine.Devices() {
			fmt.Printf("device: %s %s, %s of %s free\n", d.ID, d.Name, size(d.Free), size(d.Total))
		}
		return nil
	case pos[0] == "install":
		return installEngine(ctx, *flavor, *force || *flavor != "")
	}
	return errUsage
}

func show(ctx context.Context, fs *flag.FlagSet, args []string) error {
	parts := map[string]*bool{}
	for _, p := range []string{"license", "modelfile", "parameters", "system", "template"} {
		parts[p] = fs.Bool(p, false, "show only the "+p)
	}
	verbose := fs.Bool("verbose", false, "show all metadata")
	fs.BoolVar(verbose, "v", false, "short for --verbose")
	pos, err := parseN(fs, args, 1)
	if err != nil {
		return err
	}
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	var r api.ShowResponse
	if err := c.Do(ctx, "POST", "/api/show", api.ShowRequest{Model: pos[0], Verbose: *verbose}, &r); err != nil {
		return err
	}
	for p, on := range parts {
		if *on {
			fmt.Println(showPart(&r, p))
			return nil
		}
	}
	showInfo(os.Stdout, &r, *verbose)
	return nil
}

func showPart(r *api.ShowResponse, part string) string {
	return map[string]string{"license": r.License, "modelfile": r.Modelfile, "parameters": r.Parameters,
		"system": r.System, "template": r.Template}[part]
}

func showInfo(out io.Writer, r *api.ShowResponse, verbose bool) {
	section := func(title string, rows [][2]string) {
		if len(rows) == 0 {
			return
		}
		fmt.Fprintln(out, "  "+title)
		w := tabwriter.NewWriter(out, 0, 4, 4, ' ', 0)
		for _, kv := range rows {
			fmt.Fprintln(w, strings.TrimRight("    "+kv[0]+"\t"+kv[1], "\t"))
		}
		w.Flush()
		fmt.Fprintln(out)
	}
	d := r.Details
	rows := [][2]string{{"architecture", d.Family}, {"parameters", d.ParameterSize}}
	if d.ContextLength > 0 {
		rows = append(rows, [2]string{"context length", fmt.Sprint(d.ContextLength)})
	}
	if d.EmbeddingLength > 0 {
		rows = append(rows, [2]string{"embedding length", fmt.Sprint(d.EmbeddingLength)})
	}
	section("Model", append(rows, [2]string{"quantization", d.QuantizationLevel}))
	lines := func(s string, n int) (o [][2]string) {
		for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
			if l = strings.TrimSpace(l); l == "" {
				continue
			}
			if n > 0 && len(o) == n {
				return append(o, [2]string{"..."})
			}
			k, v, _ := strings.Cut(l, " ")
			if n > 0 {
				k, v = l, ""
			}
			o = append(o, [2]string{k, strings.TrimSpace(v)})
		}
		return
	}
	section("Capabilities", lines(strings.Join(r.Capabilities, "\n"), 0))
	section("Parameters", lines(r.Parameters, 0))
	section("System", lines(r.System, 2))
	section("License", lines(r.License, 2))
	if verbose {
		rows = nil
		for _, k := range slices.Sorted(maps.Keys(r.ModelInfo)) {
			if v := []rune(fmt.Sprint(r.ModelInfo[k])); len(v) <= 100 {
				rows = append(rows, [2]string{k, string(v)})
			} else {
				rows = append(rows, [2]string{k, string(v[:100]) + "…"})
			}
		}
		section("Metadata", rows)
	}
}
