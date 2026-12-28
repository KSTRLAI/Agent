package cli

import (
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/kstrlai/agent/internal/api"
	"github.com/kstrlai/agent/internal/store"
)

func create(ctx context.Context, fs *flag.FlagSet, args []string) error {
	file := fs.String("f", "Modelfile", "path of the Modelfile")
	fs.StringVar(file, "file", "Modelfile", "same as -f")
	quant := fs.String("q", "", "quantize to this level, such as q4_K_M")
	fs.StringVar(quant, "quantize", "", "same as -q")
	pos, err := parseN(fs, args, 1)
	if err != nil {
		return err
	}
	text, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	cmds, err := store.ParseModelfile(string(text))
	if err != nil {
		return err
	}
	req := api.CreateRequest{Model: pos[0], Quantize: *quant}
	if err := store.ApplyCommands(cmds, &req); err != nil {
		return err
	}
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	base := filepath.Dir(*file)
	for _, cmd := range cmds {
		if cmd.Name != "FROM" && cmd.Name != "ADAPTER" {
			continue
		}
		p := cmd.Args
		if rest, ok := strings.CutPrefix(p, "~/"); ok {
			home, _ := os.UserHomeDir()
			p = filepath.Join(home, rest)
		} else if !filepath.IsAbs(p) {
			p = filepath.Join(base, p)
		}
		fi, err := os.Stat(p)
		if err != nil {
			if cmd.Name == "ADAPTER" || strings.HasSuffix(strings.ToLower(p), ".gguf") {
				return err
			}
			req.From = cmd.Args // an installed model
			err = c.Do(ctx, "POST", "/api/show", api.ShowRequest{Model: req.From}, nil)
			if api.IsNotFound(err) {
				err = pull(ctx, c, req.From, false)
			}
			if err != nil {
				return err
			}
			continue
		}
		paths := []string{p}
		if fi.IsDir() {
			if paths, _ = filepath.Glob(filepath.Join(p, "*.gguf")); len(paths) == 0 {
				return fmt.Errorf("%s has no GGUF files; convert Safetensors with llama.cpp's convert_hf_to_gguf.py first", p)
			}
		}
		for _, p := range paths {
			digest, err := upload(ctx, c, p)
			if err != nil {
				return err
			}
			if cmd.Name == "ADAPTER" {
				if req.Adapters == nil {
					req.Adapters = map[string]string{}
				}
				req.Adapters[filepath.Base(p)] = digest
			} else {
				if req.Files == nil {
					req.Files = map[string]string{}
				}
				req.Files[filepath.Base(p)] = digest
			}
		}
	}
	return api.Stream(ctx, c, "/api/create", req, func(p api.ProgressResponse) error {
		fmt.Fprintln(os.Stderr, p.Status)
		return nil
	})
}

// upload sends a file to the server's blob store unless it is already there.
func upload(ctx context.Context, c *api.Client, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	b := &bar{}
	defer b.end()
	track := func(status string) *counter { return &counter{b: b, status: status, total: fi.Size()} }
	h := sha256.New()
	if _, err := io.Copy(h, io.TeeReader(f, track("checking "+filepath.Base(path)))); err != nil {
		return "", err
	}
	digest := fmt.Sprintf("sha256:%x", h.Sum(nil))
	if err := c.Do(ctx, "HEAD", "/api/blobs/"+digest, nil, nil); err == nil {
		return digest, nil
	} else if !api.IsNotFound(err) {
		return "", err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	// NopCloser also hides the file so the client does not close it early.
	return digest, c.Do(ctx, "POST", "/api/blobs/"+digest, io.NopCloser(io.TeeReader(f, track("copying "+filepath.Base(path)))), nil)
}

type counter struct {
	b           *bar
	status      string
	done, total int64
}

func (c *counter) Write(p []byte) (int, error) {
	c.done += int64(len(p))
	c.b.set(c.status, c.done, c.total)
	return len(p), nil
}
