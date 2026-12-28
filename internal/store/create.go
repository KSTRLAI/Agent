package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/kstrlai/agent/internal/api"
	"github.com/kstrlai/agent/internal/gguf"
)

// Quantizer converts the GGUF at src into dst at the named level.
type Quantizer func(src, dst, level string) error

// Create builds a model from an installed one or from uploaded GGUF blobs.
func (s *Store) Create(req api.CreateRequest, quantize Quantizer, progress func(string)) error {
	name, err := ParseName(req.Model)
	if err != nil {
		return err
	}
	var layers []Layer
	cfg := ConfigBlob{ModelFormat: "gguf", Architecture: "amd64", OS: "linux"}
	params := map[string]any{}

	switch {
	case req.From != "":
		base, err := s.Get(req.From)
		if err != nil {
			return err
		}
		layers = slices.Clone(base.Manifest.Layers)
		for i := range layers {
			layers[i].From = ""
		}
		cfg.CustomTemplate, cfg.Parent = base.CustomTemplate, base.Name.String()
		for k, v := range base.Params {
			params[k] = v
		}
	case len(req.Files) > 0:
		for file, digest := range req.Files {
			if !strings.HasSuffix(strings.ToLower(file), ".gguf") {
				return fmt.Errorf("%s: only GGUF files can be imported; convert Safetensors with llama.cpp's convert_hf_to_gguf.py first", file)
			}
			l, err := s.importGGUF(file, digest)
			if err != nil {
				return err
			}
			layers = append(layers, l)
		}
	default:
		return errors.New("a model needs FROM: an installed model or a GGUF file")
	}
	for file, digest := range req.Adapters {
		l, err := s.importGGUF(file, digest)
		if err != nil {
			return err
		}
		l.MediaType = MediaAdapter
		layers = append(layers, l)
	}

	mi := slices.IndexFunc(layers, func(l Layer) bool { return l.MediaType == MediaModel })
	if mi < 0 {
		return errors.New("no model weights found: a projector or adapter needs a base model too")
	}
	if req.Quantize != "" {
		progress("quantizing model to " + strings.ToUpper(req.Quantize))
		l, err := s.quantizeLayer(layers[mi], req.Quantize, quantize)
		if err != nil {
			return err
		}
		layers[mi] = l
	}

	replace := func(media, text string) error {
		l, err := s.writeText(media, text)
		if err != nil {
			return err
		}
		layers = slices.DeleteFunc(layers, func(o Layer) bool { return o.MediaType == media })
		layers = append(layers, l)
		return nil
	}
	if req.Template != "" {
		if err := ValidateTemplate(req.Template); err != nil {
			return err
		}
		cfg.CustomTemplate = true
		err = errors.Join(err, replace(MediaTemplate, req.Template))
	}
	if req.System != "" {
		err = errors.Join(err, replace(MediaSystem, req.System))
	}
	switch l := req.License.(type) {
	case string:
		if l != "" {
			err = errors.Join(err, replace(MediaLicense, l))
		}
	case []any:
		var parts []string
		for _, v := range l {
			parts = append(parts, fmt.Sprint(v))
		}
		if len(parts) > 0 {
			err = errors.Join(err, replace(MediaLicense, strings.Join(parts, "\n")))
		}
	}
	if len(req.Messages) > 0 {
		b, _ := json.Marshal(req.Messages)
		err = errors.Join(err, replace(MediaMessages, string(b)))
	}
	if len(req.Parameters) > 0 {
		for k, v := range req.Parameters {
			if err := ValidateParam(k); err != nil {
				return err
			}
			params[k] = v
		}
		b, _ := json.Marshal(params)
		err = errors.Join(err, replace(MediaParams, string(b)))
	}
	if err != nil {
		return err
	}

	p, err := BlobPath(layers[slices.IndexFunc(layers, func(l Layer) bool { return l.MediaType == MediaModel })].Digest)
	if err != nil {
		return err
	}
	g, err := s.openGGUF(p)
	if err != nil {
		return err
	}
	cfg.ModelFamily, cfg.ModelFamilies = g.Arch(), []string{g.Arch()}
	cfg.ModelType, cfg.FileType = gguf.HumanParams(g.Parameters), g.Quantization()
	cfg.RootFS.Type = "layers"
	for _, l := range layers {
		cfg.RootFS.DiffIDs = append(cfg.RootFS.DiffIDs, l.Digest)
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	cl, err := s.writeText(MediaConfig, string(b))
	if err != nil {
		return err
	}
	progress("writing manifest")
	return s.WriteManifest(name, Manifest{SchemaVersion: 2, MediaType: MediaManifest, Config: cl, Layers: layers})
}

func (s *Store) importGGUF(file, digest string) (Layer, error) {
	p, err := BlobPath(digest)
	if err != nil {
		return Layer{}, err
	}
	fi, err := os.Stat(p)
	if err != nil {
		return Layer{}, fmt.Errorf("%s: blob %s has not been uploaded", file, digest)
	}
	g, err := s.openGGUF(p)
	if err != nil {
		return Layer{}, fmt.Errorf("%s: %w", file, err)
	}
	l := Layer{MediaType: MediaModel, Digest: strings.Replace(digest, "-", ":", 1), Size: fi.Size()}
	switch {
	case g.Arch() == "clip" || g.Str("general.type") == "mmproj":
		l.MediaType = MediaProjector
	case g.Str("general.type") == "adapter":
		l.MediaType = MediaAdapter
	}
	return l, nil
}

func (s *Store) quantizeLayer(l Layer, level string, quantize Quantizer) (Layer, error) {
	src, err := BlobPath(l.Digest)
	if err != nil {
		return Layer{}, err
	}
	g, err := s.openGGUF(src)
	if err != nil {
		return Layer{}, err
	}
	if q := g.Quantization(); q != "F16" && q != "F32" && q != "BF16" {
		return Layer{}, fmt.Errorf("quantizing needs F16, BF16 or F32 weights; this model is already %s", q)
	}
	dst := src + ".quantizing"
	defer os.Remove(dst)
	if err := quantize(src, dst, level); err != nil {
		return Layer{}, err
	}
	f, err := os.Open(dst)
	if err != nil {
		return Layer{}, err
	}
	defer f.Close()
	out, err := s.WriteBlob(f, "")
	out.MediaType = MediaModel
	return out, err
}
