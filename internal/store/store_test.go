package store

import (
	"bytes"
	"strings"
	"testing"

	"github.com/kstrlai/agent/internal/api"
	"github.com/kstrlai/agent/internal/gguf/gguftest"
)

func TestParseName(t *testing.T) {
	for in, want := range map[string]string{
		"qwen3": "qwen3:latest", "qwen3:8b": "qwen3:8b", "me/m": "me/m:latest",
		"https://huggingface.co/Qwen/Q-GGUF:Q8_0": "hf.co/Qwen/Q-GGUF:Q8_0", "localhost:5000/a/b:c": "localhost:5000/a/b:c",
	} {
		if n, err := ParseName(in); err != nil || n.String() != want {
			t.Errorf("%q: got %q, %v; want %q", in, n, err, want)
		}
	}
	for _, in := range []string{"", "..", "a/../b", "../../etc:x", "a:..", "a b", "a/b/c/d", "/x", "x:"} {
		if n, err := ParseName(in); err == nil {
			t.Errorf("%q accepted as %q", in, n)
		}
	}
}

func TestBlobPathRejectsTraversal(t *testing.T) {
	for _, d := range []string{"", "sha256:../../x", "sha256:abc", "md5:" + strings.Repeat("a", 64)} {
		if p, err := BlobPath(d); err == nil {
			t.Errorf("%q accepted as %s", d, p)
		}
	}
}

func TestModelfile(t *testing.T) {
	cmds, err := ParseModelfile("# note\nFROM base\nparameter temperature 0.5\nPARAMETER stop \"<end>\"\nPARAMETER stop two\nSYSTEM \"\"\"You are\nkind.\"\"\"\nMESSAGE user hi there\n")
	if err != nil {
		t.Fatal(err)
	}
	var q api.CreateRequest
	if err := ApplyCommands(cmds, &q); err != nil {
		t.Fatal(err)
	}
	if q.System != "You are\nkind." || q.Parameters["temperature"] != 0.5 || len(q.Parameters["stop"].([]any)) != 2 || q.Messages[0].Content != "hi there" {
		t.Errorf("%+v", q)
	}
	for _, bad := range []string{"", "SYSTEM x", "FROM x\nBOGUS y", "FROM x\nSYSTEM \"\"\"open", "FROM x\nPARAMETER top_k"} {
		if _, err := ParseModelfile(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if cmds, err := ParseModelfile("FROM x\nPARAMETER nonsense 1"); err == nil && ApplyCommands(cmds, &q) == nil {
		t.Error("accepted an unknown parameter")
	}
}

func TestLifecycle(t *testing.T) {
	t.Setenv("CORRAL_HOME", t.TempDir())
	t.Setenv("CORRAL_MODELS", "")
	s := New()
	l, err := s.WriteBlob(bytes.NewReader(gguftest.Model("tiny", "{{ tools }}")), "")
	if err != nil {
		t.Fatal(err)
	}
	quiet := func(string) {}
	if err := s.Create(api.CreateRequest{Model: "a", Files: map[string]string{"m.gguf": l.Digest}}, nil, quiet); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(api.CreateRequest{Model: "b", From: "a", System: "Be kind.", Parameters: map[string]any{"num_ctx": 1024}}, nil, quiet); err != nil {
		t.Fatal(err)
	}
	b, err := s.Get("B")
	if err != nil || b.System != "Be kind." || !b.Has("tools") {
		t.Fatalf("%+v %v", b, err)
	}
	if err := s.Copy("b", "c"); err != nil || len(s.List()) != 3 {
		t.Fatal(err, len(s.List()))
	}
	// Weights are shared, so they go only with the last model using them.
	for i, n := range []string{"a", "b", "c"} {
		if !s.HasBlob(l.Digest, l.Size) {
			t.Fatalf("weights gone after %d deletions", i)
		}
		if err := s.Delete(n); err != nil {
			t.Fatal(err)
		}
	}
	if s.HasBlob(l.Digest, l.Size) {
		t.Error("unused weights were kept")
	}
	if _, err := s.WriteBlob(strings.NewReader("x"), l.Digest); err == nil {
		t.Error("accepted a blob with the wrong digest")
	}
}

func TestRender(t *testing.T) {
	out, err := Render("{{ if .System }}S:{{ .System }} {{ end }}U:{{ .Prompt }} A:{{ .Response }}",
		[]api.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "hi"}}, api.Think{})
	if err != nil || out != "S:sys U:hi A:" {
		t.Errorf("%q %v", out, err)
	}
}
