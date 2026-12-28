// Package store manages models on disk: content-addressed blobs plus manifests,
// in the same layout Ollama uses.
package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kstrlai/agent/internal/api"
	"github.com/kstrlai/agent/internal/config"
	"github.com/kstrlai/agent/internal/gguf"
)

const (
	MediaManifest  = "application/vnd.docker.distribution.manifest.v2+json"
	MediaConfig    = "application/vnd.docker.container.image.v1+json"
	MediaModel     = "application/vnd.ollama.image.model"
	MediaProjector = "application/vnd.ollama.image.projector"
	MediaAdapter   = "application/vnd.ollama.image.adapter"
	MediaTemplate  = "application/vnd.ollama.image.template"
	MediaSystem    = "application/vnd.ollama.image.system"
	MediaParams    = "application/vnd.ollama.image.params"
	MediaMessages  = "application/vnd.ollama.image.messages"
	MediaLicense   = "application/vnd.ollama.image.license"
	mediaPrompt    = "application/vnd.ollama.image.prompt" // old name for template
)

// ErrNotFound is returned for models that are not installed.
var ErrNotFound = errors.New("not found")

type Layer struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	From      string `json:"from,omitempty"`
}

type Manifest struct {
	SchemaVersion int        `json:"schemaVersion"`
	MediaType     string     `json:"mediaType"`
	Config        Layer      `json:"config"`
	Layers        []Layer    `json:"layers"`
	Runner        string     `json:"runner,omitempty"`
	Format        string     `json:"format,omitempty"`
	Manifests     []Manifest `json:"manifests,omitempty"`
}

// Resolve picks the GGUF variant when a manifest lists several runners.
func (m Manifest) Resolve() (Manifest, error) {
	if len(m.Manifests) == 0 {
		return m, nil
	}
	for _, c := range m.Manifests {
		if c.Format == "gguf" || c.Runner == "llamacpp" || c.Runner == "ggml" {
			return c, nil
		}
	}
	return m, errors.New("this model has no GGUF variant, which the engine needs")
}

// ConfigBlob is the JSON config layer.
type ConfigBlob struct {
	ModelFormat   string   `json:"model_format"`
	ModelFamily   string   `json:"model_family"`
	ModelFamilies []string `json:"model_families"`
	ModelType     string   `json:"model_type"`
	FileType      string   `json:"file_type"`
	Architecture  string   `json:"architecture"`
	OS            string   `json:"os"`
	RootFS        struct {
		Type    string   `json:"type"`
		DiffIDs []string `json:"diff_ids"`
	} `json:"rootfs"`

	// CustomTemplate marks a TEMPLATE the user wrote, which then overrides the
	// chat template embedded in the weights.
	CustomTemplate bool   `json:"corral_custom_template,omitempty"`
	Parent         string `json:"corral_parent,omitempty"`
}

// Model is a resolved, runnable model.
type Model struct {
	Name           Name
	Digest         string // manifest digest, hex
	Size           int64
	ModifiedAt     time.Time
	Path           string
	Projector      string
	Adapters       []string
	Template       string
	CustomTemplate bool
	System         string
	Params         map[string]any
	Messages       []api.Message
	License        string
	Parent         string
	Manifest       Manifest
	GGUF           *gguf.File
}

type Store struct {
	mu    sync.RWMutex // held for writing while manifests or blobs change
	cache sync.Map     // manifest path -> cached
	ggufs sync.Map     // blob path -> *gguf.File
}

type cached struct {
	mod   time.Time
	model *Model
}

func New() *Store { return &Store{} }

func manifestRoot() string { return filepath.Join(config.ModelsDir(), "manifests") }

var digestRE = regexp.MustCompile(`^sha256[:-][0-9a-f]{64}$`)

// BlobPath returns the file for a digest, rejecting malformed ones.
func BlobPath(digest string) (string, error) {
	if !digestRE.MatchString(digest) {
		return "", fmt.Errorf("invalid digest %q", digest)
	}
	return filepath.Join(config.ModelsDir(), "blobs", strings.Replace(digest, ":", "-", 1)), nil
}

// HasBlob reports whether a blob is present with the expected size; pass a
// negative size to skip that check.
func (s *Store) HasBlob(digest string, size int64) bool {
	p, err := BlobPath(digest)
	if err != nil {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && (size < 0 || fi.Size() == size)
}

// WriteBlob stores r, verifying it against want when that is non-empty.
func (s *Store) WriteBlob(r io.Reader, want string) (Layer, error) {
	dir := filepath.Join(config.ModelsDir(), "blobs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Layer{}, err
	}
	f, err := os.CreateTemp(dir, "upload-*")
	if err != nil {
		return Layer{}, err
	}
	defer os.Remove(f.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Layer{}, err
	}
	d := "sha256:" + hex.EncodeToString(h.Sum(nil))
	if want != "" && strings.Replace(want, "-", ":", 1) != d {
		return Layer{}, fmt.Errorf("digest mismatch: expected %s, got %s", want, d)
	}
	p, err := BlobPath(d)
	if err != nil {
		return Layer{}, err
	}
	_ = os.Chmod(f.Name(), 0o644)
	return Layer{Digest: d, Size: n}, os.Rename(f.Name(), p)
}

func (s *Store) writeText(media, text string) (Layer, error) {
	l, err := s.WriteBlob(strings.NewReader(text), "")
	l.MediaType = media
	return l, err
}

// WriteManifest records a manifest under name.
func (s *Store) WriteManifest(n Name, m Manifest) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return s.WriteRawManifest(n, b)
}

// WriteRawManifest stores registry bytes untouched so the digest is preserved.
func (s *Store) WriteRawManifest(n Name, b []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ex, _, err := s.find(n); err == nil {
		n = ex // keep the existing spelling on case-insensitive matches
	}
	return config.WriteFileAtomic(filepath.Join(manifestRoot(), n.path()), b, 0o644)
}

// find locates a manifest, matching case-insensitively when there is no exact
// match.
func (s *Store) find(n Name) (Name, string, error) {
	p := filepath.Join(manifestRoot(), n.path())
	if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
		return n, p, nil
	}
	for _, e := range s.names() {
		if e.equalFold(n) {
			return e, filepath.Join(manifestRoot(), e.path()), nil
		}
	}
	return n, "", fmt.Errorf("model %q %w", n.String(), ErrNotFound)
}

func (s *Store) names() []Name {
	root := manifestRoot()
	var out []Name
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) == 4 && !strings.HasPrefix(parts[3], ".") {
			out = append(out, Name{strings.ReplaceAll(parts[0], "+", ":"), parts[1], parts[2], parts[3]})
		}
		return nil
	})
	return out
}

func (s *Store) readManifest(path string) (Manifest, string, error) {
	var m Manifest
	b, err := os.ReadFile(path)
	if err != nil {
		return m, "", err
	}
	sum := sha256.Sum256(b)
	return m, hex.EncodeToString(sum[:]), json.Unmarshal(b, &m)
}

// Get loads a model by name.
func (s *Store) Get(name string) (*Model, error) {
	n, err := ParseName(name)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.get(n)
}

func (s *Store) get(n Name) (*Model, error) {
	n, path, err := s.find(n)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if c, ok := s.cache.Load(path); ok && c.(cached).mod.Equal(fi.ModTime()) {
		return c.(cached).model, nil
	}
	m, err := s.load(n, path)
	if err != nil {
		return nil, fmt.Errorf("model %q is damaged: %w", n.String(), err)
	}
	m.ModifiedAt = fi.ModTime()
	s.cache.Store(path, cached{fi.ModTime(), m})
	return m, nil
}

func (s *Store) load(n Name, path string) (*Model, error) {
	man, digest, err := s.readManifest(path)
	if err != nil {
		return nil, err
	}
	if man, err = man.Resolve(); err != nil {
		return nil, err
	}
	m := &Model{Name: n, Digest: digest, Manifest: man, Params: map[string]any{}, Size: man.Config.Size}
	var licenses []string
	for _, l := range man.Layers {
		p, err := BlobPath(l.Digest)
		if err != nil {
			return nil, err
		}
		m.Size += l.Size
		text := func() string {
			b, rerr := os.ReadFile(p)
			err = errors.Join(err, rerr)
			return string(b)
		}
		switch l.MediaType {
		case MediaModel:
			if m.Path != "" {
				return nil, errors.New("split GGUF models are not supported; merge the parts with llama-gguf-split first")
			}
			m.Path = p
		case MediaProjector:
			m.Projector = p
		case MediaAdapter:
			m.Adapters = append(m.Adapters, p)
		case MediaTemplate, mediaPrompt:
			m.Template = text()
		case MediaSystem:
			m.System = text()
		case MediaLicense:
			licenses = append(licenses, text())
		case MediaParams:
			err = json.Unmarshal([]byte(text()), &m.Params)
		case MediaMessages:
			err = json.Unmarshal([]byte(text()), &m.Messages)
		}
		if err != nil {
			return nil, err
		}
	}
	m.License = strings.Join(licenses, "\n")
	if m.Path == "" {
		return nil, errors.New("it has no GGUF weights; safetensors-only models need an MLX runner, which is not included")
	}
	var cb ConfigBlob
	if p, err := BlobPath(man.Config.Digest); err == nil {
		if b, err := os.ReadFile(p); err == nil {
			_ = json.Unmarshal(b, &cb)
		}
	}
	m.CustomTemplate, m.Parent = cb.CustomTemplate, cb.Parent
	m.GGUF, err = s.openGGUF(m.Path)
	return m, err
}

// openGGUF caches headers by blob path; blobs are immutable.
func (s *Store) openGGUF(path string) (*gguf.File, error) {
	if g, ok := s.ggufs.Load(path); ok {
		return g.(*gguf.File), nil
	}
	g, err := gguf.Open(path)
	if err == nil {
		s.ggufs.Store(path, g)
	}
	return g, err
}

// List returns installed models, newest first, skipping damaged ones.
func (s *Store) List() []*Model {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []*Model{}
	for _, n := range s.names() {
		if m, err := s.get(n); err == nil {
			out = append(out, m)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ModifiedAt.After(out[j].ModifiedAt) })
	return out
}

// Copy makes dst refer to the same content as src.
func (s *Store) Copy(src, dst string) error {
	a, err := ParseName(src)
	if err != nil {
		return err
	}
	b, err := ParseName(dst)
	if err != nil {
		return err
	}
	s.mu.RLock()
	_, p, err := s.find(a)
	s.mu.RUnlock()
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	return s.WriteRawManifest(b, raw)
}

// Delete removes a model and any blobs nothing else refers to.
func (s *Store) Delete(name string) error {
	n, err := ParseName(name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, p, err := s.find(n)
	if err != nil {
		return err
	}
	man, _, merr := s.readManifest(p)
	if err := os.Remove(p); err != nil {
		return err
	}
	s.cache.Delete(p)
	for d := filepath.Dir(p); d != manifestRoot() && os.Remove(d) == nil; d = filepath.Dir(d) {
	}
	if merr != nil {
		return nil // unreadable manifest: leave its blobs alone
	}
	used := map[string]bool{}
	for _, o := range s.names() {
		om, _, err := s.readManifest(filepath.Join(manifestRoot(), o.path()))
		if err != nil {
			return nil // cannot prove blobs are unused, so keep them all
		}
		for _, d := range om.digests() {
			used[d] = true
		}
	}
	for _, d := range man.digests() {
		if bp, err := BlobPath(d); err == nil && !used[d] {
			_ = os.Remove(bp)
			s.ggufs.Delete(bp)
		}
	}
	return nil
}

func (m Manifest) digests() []string {
	out := []string{m.Config.Digest}
	for _, l := range m.Layers {
		out = append(out, l.Digest)
	}
	for _, c := range m.Manifests {
		out = append(out, c.digests()...)
	}
	return out
}

// Capabilities infers what the model can do from its metadata and template.
func (m *Model) Capabilities() []string {
	g := m.GGUF
	if m.IsEmbedding() {
		return []string{"embedding"}
	}
	caps := []string{"completion"}
	t := m.ChatTemplate()
	if strings.Contains(t, "tools") || strings.Contains(t, ".Tools") {
		caps = append(caps, "tools")
	}
	if m.Projector != "" {
		caps = append(caps, "vision")
	}
	if g.Has("tokenizer.ggml.fim_pre_token_id") || g.Has("tokenizer.ggml.prefix_token_id") {
		caps = append(caps, "insert")
	}
	if m.CanThink() {
		caps = append(caps, "thinking")
	}
	return caps
}

// Has reports a capability.
func (m *Model) Has(c string) bool { return slices.Contains(m.Capabilities(), c) }

// IsEmbedding reports whether this is an embedding-only model.
func (m *Model) IsEmbedding() bool {
	a := m.GGUF.Arch()
	return m.GGUF.Has(a+".pooling_type") || strings.Contains(a, "bert") || strings.Contains(a, "embedding")
}

// ChatTemplate is the effective template: the user's own, then the one in the
// weights, then the one shipped alongside them.
func (m *Model) ChatTemplate() string {
	if j := m.GGUF.Str("tokenizer.chat_template"); j != "" && !m.CustomTemplate {
		return j
	}
	return m.Template
}

// GoTemplate returns the Go-syntax template to render with, or "" when the
// engine should apply a Jinja template itself.
func (m *Model) GoTemplate() string {
	if t := m.ChatTemplate(); t == m.Template && !strings.Contains(t, "{%") {
		return t
	}
	return ""
}

// JinjaOverride returns a user-supplied Jinja template, if any.
func (m *Model) JinjaOverride() string {
	if m.CustomTemplate && strings.Contains(m.Template, "{%") {
		return m.Template
	}
	return ""
}

func (m *Model) CanThink() bool {
	t := m.ChatTemplate()
	for _, k := range []string{"enable_thinking", "<think>", "reasoning_content", "reasoning_effort", ".Thinking", "[THINK]"} {
		if strings.Contains(t, k) {
			return true
		}
	}
	return false
}

// ThinkLevels reports whether thinking takes a level rather than on/off.
func (m *Model) ThinkLevels() bool {
	return strings.Contains(m.ChatTemplate(), "reasoning_effort") && !strings.Contains(m.ChatTemplate(), "enable_thinking")
}

func (m *Model) Details() api.ModelDetails {
	return api.ModelDetails{
		ParentModel: m.Parent, Format: "gguf", Family: m.GGUF.Arch(), Families: []string{m.GGUF.Arch()},
		ParameterSize:     gguf.HumanParams(m.GGUF.Parameters),
		QuantizationLevel: m.GGUF.Quantization(),
		ContextLength:     m.GGUF.ContextLength(),
		EmbeddingLength:   m.GGUF.ArchInt("embedding_length"),
	}
}

// ParamsText renders parameters the way a Modelfile spells them.
func (m *Model) ParamsText() string {
	keys := make([]string, 0, len(m.Params))
	for k := range m.Params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		vals, ok := m.Params[k].([]any)
		if !ok {
			vals = []any{m.Params[k]}
		}
		for _, v := range vals {
			if s, ok := v.(string); ok {
				v = fmt.Sprintf("%q", s)
			}
			fmt.Fprintf(&b, "%-30s %v\n", k, v)
		}
	}
	return strings.TrimSuffix(b.String(), "\n")
}
