package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/kstrlai/agent/internal/api"
	"github.com/kstrlai/agent/internal/config"
	"github.com/kstrlai/agent/internal/launch"
)

func launchHelp() string {
	var b strings.Builder
	b.WriteString("\nTools:\n")
	w := tabwriter.NewWriter(&b, 0, 4, 2, ' ', 0)
	for _, i := range launch.Integrations() {
		note := ""
		if i.Path() == "" {
			note = " (not installed)"
		}
		fmt.Fprintf(w, "  %s\t%s%s\n", i.Name, i.Description, note)
	}
	w.Flush()
	b.WriteString(`
Examples:
  corral launch claude --model qwen3:8b
  corral launch claude --lite -- -p "explain this repository"
`)
	return b.String()
}

func ask(prompt string) string {
	fmt.Fprint(os.Stderr, prompt)
	s := bufio.NewScanner(os.Stdin)
	s.Scan()
	return strings.TrimSpace(s.Text())
}

func interactive() bool { return isTTY(os.Stdin) && isTTY(os.Stderr) }

// choose shows a numbered menu and returns the picked index.
func choose(title string, options []string) (int, error) {
	if !interactive() {
		return 0, errors.New("nothing to choose with: not running in a terminal")
	}
	fmt.Fprintln(os.Stderr, title)
	for i, o := range options {
		fmt.Fprintf(os.Stderr, "  %d. %s\n", i+1, o)
	}
	for {
		a := ask("Number [1]: ")
		if a == "" {
			return 0, nil
		}
		if n, err := strconv.Atoi(a); err == nil && n >= 1 && n <= len(options) {
			return n - 1, nil
		}
	}
}

// pickModel asks which installed model to use, among those that can do cap.
func pickModel(ctx context.Context, c *api.Client, capability string) (string, error) {
	var r api.ListResponse
	if err := c.Do(ctx, "GET", "/api/tags", nil, &r); err != nil {
		return "", err
	}
	var names []string
	for _, m := range r.Models {
		if slices.Contains(m.Capabilities, capability) {
			names = append(names, m.Name)
		}
	}
	switch len(names) {
	case 0:
		return "", errors.New("no suitable model is installed; try: corral pull hf.co/Qwen/Qwen3-8B-GGUF:Q4_K_M")
	case 1:
		return names[0], nil
	}
	i, err := choose("Which model?", names)
	if err != nil {
		return "", errors.New("several models are installed; name one")
	}
	return names[i], nil
}

func launchCmd(ctx context.Context, fs *flag.FlagSet, args []string) error {
	model := fs.String("model", "", "model to use")
	numCtx := fs.Int("ctx", 0, "context length in tokens (default 65536, less if memory is short)")
	lite := fs.Bool("lite", false, "claude: only "+launch.LiteTools+" and a short prompt, for small or slow models")
	yes := fs.Bool("yes", false, "install the tool and download the model without asking")
	printEnv := fs.Bool("print-env", false, "print shell commands instead of starting the tool")
	var extra []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, extra = args[:i], args[i+1:]
	}
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return errUsage
	}
	if len(pos) == 0 {
		all := launch.Integrations()
		names := []string{}
		for _, i := range all {
			n := i.Title + " — " + i.Description
			if i.Path() == "" {
				n += " (not installed)"
			}
			names = append(names, n)
		}
		i, err := choose("Which tool?", names)
		if err != nil {
			return errUsage
		}
		pos = []string{all[i].Name}
	}
	tool, ok := launch.Find(pos[0])
	if !ok {
		return fmt.Errorf("unknown tool %q; run \"corral launch -h\" for the list", pos[0])
	}
	agree := func(q string) bool {
		return *yes || (interactive() && slices.Contains([]string{"", "y", "yes"}, strings.ToLower(ask(q+" [Y/n] "))))
	}
	if tool.Path() == "" && !*printEnv {
		line := strings.Join(tool.Install, " ")
		if tool.Install[0] == "bash" || tool.Install[0] == "powershell" {
			line = tool.Install[len(tool.Install)-1]
		}
		if !agree(fmt.Sprintf("%s is not installed. Install it with: %s ?", tool.Title, line)) {
			return fmt.Errorf("%s is not installed; install it with: %s\nmore: %s", tool.Title, line, tool.URL)
		}
		cmd := exec.CommandContext(ctx, tool.Install[0], tool.Install[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("installing %s: %w", tool.Title, err)
		}
		if tool.Path() == "" {
			return fmt.Errorf("%s was installed but cannot be found; open a new terminal and try again", tool.Title)
		}
	}

	c, err := connect(ctx)
	if err != nil {
		return err
	}
	if *model == "" {
		if *model, err = pickModel(ctx, c, "tools"); err != nil {
			return err
		}
	}
	info := api.ShowResponse{}
	err = c.Do(ctx, "POST", "/api/show", api.ShowRequest{Model: *model}, &info)
	if api.IsNotFound(err) && agree(*model+" is not installed. Download it?") {
		if err = pull(ctx, c, *model, false); err == nil {
			err = c.Do(ctx, "POST", "/api/show", api.ShowRequest{Model: *model}, &info)
		}
	}
	if err != nil {
		return err
	}
	if !slices.Contains(info.Capabilities, "tools") {
		fmt.Fprintf(os.Stderr, "Warning: %s has no tool support, so %s will not be able to read or change files.\n", *model, tool.Title)
	}

	want := *numCtx
	if want <= 0 {
		want = max(65536, config.ContextLength())
		if *lite {
			want = 32768
		}
	}
	// Load the model now: it surfaces problems here rather than as a hang inside
	// the tool, and tells us the context length memory allows.
	fmt.Fprintf(os.Stderr, "Loading %s\n", *model)
	c.Header.Set("X-Corral-Num-Ctx", strconv.Itoa(want))
	resp, err := c.Send(ctx, "POST", "/api/chat", api.ChatRequest{Model: *model})
	if err != nil {
		return err
	}
	resp.Body.Close()
	got, err := strconv.Atoi(resp.Header.Get("X-Corral-Num-Ctx"))
	if err != nil {
		got = want // a server that does not say, such as Ollama itself
	}
	if need := 32768; got < need && !*lite && tool.Name == "claude" {
		fmt.Fprintf(os.Stderr, "Warning: only %d tokens of context fit; Claude Code's own instructions take about 20000. Try --lite or a smaller model.\n", got)
	}

	p := launch.Params{Base: c.Base, Key: config.APIKey(), Model: *model, Ctx: got, Lite: *lite, Args: extra}
	if *printEnv {
		fmt.Print(tool.EnvScript(p))
		return nil
	}
	cmd, err := tool.Command(p)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Starting %s on %s with %d tokens of context\n", tool.Title, *model, got)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Ctrl-C belongs to the tool while it runs.
	signal.Reset(os.Interrupt)
	signal.Notify(make(chan os.Signal, 1), os.Interrupt)
	if err := cmd.Start(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = cmd.Process.Signal(os.Interrupt) })
	defer stop()
	return cmd.Wait()
}
