// Package registry downloads models from Ollama-protocol registries, including
// registry.ollama.ai and Hugging Face (hf.co/<user>/<repo>:<quant>).
package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kstrlai/agent/internal/api"
	"github.com/kstrlai/agent/internal/config"
	"github.com/kstrlai/agent/internal/store"
)

const (
	partSize     = 64 << 20
	workers      = 8
	maxRetries   = 6
	stallTimeout = 30 * time.Second
)

var userAgent = "corral/" + config.Version

func isLocal(host string) bool {
	h, _, _ := strings.Cut(host, ":")
	return h == "localhost" || h == "127.0.0.1"
}

func baseURL(n store.Name, insecure bool) string {
	host, scheme := n.Host, "https"
	if host == "hf.co" {
		host = "huggingface.co"
	}
	if isLocal(host) || insecure {
		scheme = "http"
	}
	return fmt.Sprintf("%s://%s/v2/%s/%s", scheme, host, n.Namespace, n.Model)
}

func get(ctx context.Context, url string, hdr map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return http.DefaultClient.Do(req)
}

func statusError(resp *http.Response, n store.Name) error {
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var e struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(b, &e)
	msg := e.Error
	if len(e.Errors) > 0 {
		msg = e.Errors[0].Message
	}
	switch resp.StatusCode {
	case http.StatusNotFound:
		return fmt.Errorf("%s does not exist on %s", n, n.Host)
	case http.StatusUnauthorized, http.StatusForbidden:
		if msg == "" {
			msg = "access denied"
		}
		return fmt.Errorf("%s: %s (it may be private, gated or misspelled)", n, msg)
	}
	if msg == "" {
		msg = strings.TrimSpace(string(b))
	}
	return fmt.Errorf("%s replied %s: %s", n.Host, resp.Status, msg)
}

// Pull downloads name, reporting progress, and installs it when every blob has
// been verified.
func Pull(ctx context.Context, st *store.Store, name string, insecure bool, fn func(api.ProgressResponse)) error {
	n, err := store.ParseName(name)
	if err != nil {
		return err
	}
	base := baseURL(n, insecure)
	fn(api.ProgressResponse{Status: "pulling manifest"})
	resp, err := get(ctx, base+"/manifests/"+n.Tag, map[string]string{"Accept": store.MediaManifest})
	if err != nil {
		return fmt.Errorf("cannot reach %s: %w", n.Host, err)
	}
	if resp.StatusCode != http.StatusOK {
		return statusError(resp, n)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	resp.Body.Close()
	if err != nil {
		return err
	}
	var full store.Manifest
	if err := json.Unmarshal(raw, &full); err != nil {
		return fmt.Errorf("%s sent an invalid manifest: %w", n.Host, err)
	}
	m, err := full.Resolve()
	if err != nil {
		return err
	}
	if len(m.Layers) == 0 {
		return fmt.Errorf("%s sent a manifest without layers", n.Host)
	}
	seen := map[string]bool{}
	for _, l := range append(m.Layers, m.Config) {
		if l.Digest == "" || seen[l.Digest] {
			continue
		}
		seen[l.Digest] = true
		if err := pullBlob(ctx, st, base, l, fn); err != nil {
			return err
		}
	}
	fn(api.ProgressResponse{Status: "writing manifest"})
	if err := st.WriteRawManifest(n, raw); err != nil {
		return err
	}
	fn(api.ProgressResponse{Status: "success"})
	return nil
}

var blobLocks sync.Map

type partial struct {
	Size int64   `json:"size"`
	Done []int64 `json:"done"` // bytes finished in each part
}

func pullBlob(ctx context.Context, st *store.Store, base string, l store.Layer, fn func(api.ProgressResponse)) error {
	path, err := store.BlobPath(l.Digest)
	if err != nil {
		return err
	}
	lk, _ := blobLocks.LoadOrStore(l.Digest, &sync.Mutex{})
	lk.(*sync.Mutex).Lock()
	defer lk.(*sync.Mutex).Unlock()

	status := "pulling " + strings.TrimPrefix(l.Digest, "sha256:")[:12]
	report := func(done int64) {
		fn(api.ProgressResponse{Status: status, Digest: l.Digest, Total: l.Size, Completed: done})
	}
	if st.HasBlob(l.Digest, l.Size) {
		report(l.Size)
		return nil
	}
	if l.Size < 0 {
		return errors.New("invalid layer size")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path+"-partial", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	parts := int((l.Size + partSize - 1) / partSize)
	state := partial{}
	if b, err := os.ReadFile(path + "-partial.json"); err != nil || json.Unmarshal(b, &state) != nil || state.Size != l.Size || len(state.Done) != parts {
		state = partial{Size: l.Size, Done: make([]int64, parts)}
	}
	if err := f.Truncate(l.Size); err != nil {
		return err
	}
	var total atomic.Int64
	done := make([]atomic.Int64, parts)
	for i, d := range state.Done {
		done[i].Store(d)
		total.Add(d)
	}
	saveState := func() {
		for i := range done {
			state.Done[i] = done[i].Load()
		}
		b, _ := json.Marshal(state)
		_ = config.WriteFileAtomic(path+"-partial.json", b, 0o644)
	}

	pctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	queue := make(chan int, parts)
	for i := range parts {
		queue <- i
	}
	close(queue)
	var wg sync.WaitGroup
	for range min(workers, parts) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range queue {
				off := int64(i) * partSize
				if err := pullPart(pctx, base+"/blobs/"+l.Digest, f, off, min(partSize, l.Size-off), &done[i], &total); err != nil {
					cancel(err)
					return
				}
			}
		}()
	}
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	report(total.Load())
	for n, running := 0, true; running; n++ {
		select {
		case <-finished:
			running = false
		case <-tick.C:
			report(total.Load())
			if n%10 == 9 {
				saveState()
			}
		}
	}
	saveState()
	if err := context.Cause(pctx); err != nil {
		return err
	}
	report(l.Size)

	fn(api.ProgressResponse{Status: "verifying sha256 digest"})
	h := sha256.New()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	_ = os.Remove(path + "-partial.json")
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != l.Digest {
		_ = os.Remove(path + "-partial")
		return fmt.Errorf("digest mismatch for %s: the download was corrupt and has been discarded, try again", l.Digest)
	}
	f.Close() // Windows cannot rename an open file
	return os.Rename(path+"-partial", path)
}

func pullPart(ctx context.Context, url string, f *os.File, off, size int64, done, total *atomic.Int64) error {
	var err error
	for try := 0; try < maxRetries; try++ {
		if done.Load() >= size {
			return nil
		}
		if try > 0 {
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-time.After(time.Second << (try - 1)):
			}
		}
		before := done.Load()
		if err = fetchRange(ctx, url, f, off, size, done, total); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if done.Load() > before {
			try = 0 // progress was made; only count consecutive failures
		}
	}
	return fmt.Errorf("download failed after %d attempts: %w", maxRetries, err)
}

func fetchRange(ctx context.Context, url string, f *os.File, off, size int64, done, total *atomic.Int64) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stall := time.AfterFunc(stallTimeout, cancel)
	defer stall.Stop()

	start := off + done.Load()
	resp, err := get(ctx, url, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", start, off+size-1)})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// A 200 means the server ignored the range, which only works from byte 0.
	if resp.StatusCode != http.StatusPartialContent && (resp.StatusCode != http.StatusOK || start != 0) {
		return fmt.Errorf("server replied %s", resp.Status)
	}
	body := io.LimitReader(resp.Body, off+size-start)
	buf := make([]byte, 256<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			stall.Reset(stallTimeout)
			if _, werr := f.WriteAt(buf[:n], off+done.Load()); werr != nil {
				return werr
			}
			done.Add(int64(n))
			total.Add(int64(n))
		}
		if err == io.EOF {
			if done.Load() < size {
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}
