package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kstrlai/agent/internal/api"
	"github.com/kstrlai/agent/internal/gguf/gguftest"
	"github.com/kstrlai/agent/internal/store"
)

func TestPull(t *testing.T) {
	t.Setenv("CORRAL_HOME", t.TempDir())
	t.Setenv("CORRAL_MODELS", "")
	model := append(gguftest.Model("tiny", "x"), bytes.Repeat([]byte("0123456789"), 300_000)...)
	digest := func(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }
	cfg := []byte(`{"model_format":"gguf"}`)
	served := model
	var fails atomic.Int32
	fails.Store(2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/manifests/latest"):
			_ = json.NewEncoder(w).Encode(map[string]any{"schemaVersion": 2,
				"config": map[string]any{"digest": digest(cfg), "size": len(cfg), "mediaType": "application/vnd.docker.container.image.v1+json"},
				"layers": []any{map[string]any{"digest": digest(model), "size": len(model), "mediaType": store.MediaModel}}})
		case strings.HasSuffix(r.URL.Path, digest(cfg)):
			_, _ = w.Write(cfg)
		case strings.HasSuffix(r.URL.Path, digest(model)):
			if fails.Add(-1) >= 0 {
				http.Error(w, "try again", http.StatusServiceUnavailable)
				return
			}
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(served))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	st, quiet := store.New(), func(api.ProgressResponse) {}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()

	served = append([]byte("X"), model[1:]...)
	if err := Pull(ctx, st, host+"/me/bad", false, quiet); err == nil {
		t.Fatal("accepted weights that do not match their digest")
	}
	served = model
	if err := Pull(ctx, st, host+"/me/tiny", false, quiet); err != nil {
		t.Fatal(err)
	}
	if m, err := st.Get(host + "/me/tiny"); err != nil || m.GGUF.Arch() != "llama" {
		t.Fatal(m, err)
	}
	if err := Pull(ctx, st, host+"/me/tiny:nope", false, quiet); err == nil {
		t.Error("a missing tag pulled")
	}
}
