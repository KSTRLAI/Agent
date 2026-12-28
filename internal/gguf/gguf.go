// Package gguf reads the metadata and tensor table of a GGUF model file.
package gguf

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
)

// Tensor is one entry in the tensor table.
type Tensor struct {
	Name  string   `json:"name"`
	Type  string   `json:"type"`
	Shape []uint64 `json:"shape"`
}

// File is the parsed header.
type File struct {
	KV         map[string]any
	Tensors    []Tensor
	Parameters uint64
}

// Array stands in for arrays too long to keep, such as vocabularies.
type Array struct{ Len int }

const (
	maxKeepArray = 64
	maxString    = 64 << 20
	maxCount     = 1 << 24
)

type reader struct {
	r   *bufio.Reader
	err error
}

func (r *reader) read(n int) []byte {
	b := make([]byte, n)
	if r.err == nil {
		_, r.err = io.ReadFull(r.r, b)
	}
	return b
}
func (r *reader) u32() uint32 { return binary.LittleEndian.Uint32(r.read(4)) }
func (r *reader) u64() uint64 { return binary.LittleEndian.Uint64(r.read(8)) }

func (r *reader) strLen() int {
	n := r.u64()
	if n > maxString && r.err == nil {
		r.err = errors.New("string too long; the file is corrupt")
	}
	if r.err != nil {
		return 0
	}
	return int(n)
}

func (r *reader) str() string { return string(r.read(r.strLen())) }

func (r *reader) skip(n int) {
	if r.err == nil {
		_, r.err = r.r.Discard(n)
	}
}

var sizes = map[uint32]int{0: 1, 1: 1, 2: 2, 3: 2, 4: 4, 5: 4, 6: 4, 7: 1, 10: 8, 11: 8, 12: 8}

func (r *reader) value(t uint32, depth int) any {
	if r.err != nil {
		return nil
	}
	switch t {
	case 0:
		return uint64(r.read(1)[0])
	case 1:
		return int64(int8(r.read(1)[0]))
	case 2:
		return uint64(binary.LittleEndian.Uint16(r.read(2)))
	case 3:
		return int64(int16(binary.LittleEndian.Uint16(r.read(2))))
	case 4:
		return uint64(r.u32())
	case 5:
		return int64(int32(r.u32()))
	case 6:
		return float64(math.Float32frombits(r.u32()))
	case 7:
		return r.read(1)[0] != 0
	case 8:
		return r.str()
	case 9:
		et, n := r.u32(), r.u64()
		if (n > maxCount || depth > 3) && r.err == nil {
			r.err = errors.New("array too large; the file is corrupt")
		}
		if r.err != nil {
			return nil
		}
		if n <= maxKeepArray {
			out := make([]any, 0, n)
			for i := uint64(0); i < n && r.err == nil; i++ {
				out = append(out, r.value(et, depth+1))
			}
			return out
		}
		if s, ok := sizes[et]; ok {
			r.skip(int(n) * s)
		} else {
			for i := uint64(0); i < n && r.err == nil; i++ {
				if et == 8 {
					r.skip(r.strLen())
				} else {
					r.value(et, depth+1)
				}
			}
		}
		return Array{Len: int(n)}
	case 10:
		return r.u64()
	case 11:
		return int64(r.u64())
	case 12:
		return math.Float64frombits(r.u64())
	}
	r.err = fmt.Errorf("unknown value type %d", t)
	return nil
}

// Open parses the header of the file at path.
func Open(path string) (*File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	g, err := Parse(f)
	if err != nil {
		return nil, fmt.Errorf("reading GGUF %s: %w", path, err)
	}
	return g, nil
}

// Parse reads a GGUF header from r.
func Parse(src io.Reader) (*File, error) {
	r := &reader{r: bufio.NewReaderSize(src, 1<<20)}
	if string(r.read(4)) != "GGUF" {
		if r.err != nil {
			return nil, r.err
		}
		return nil, errors.New("not a GGUF file")
	}
	if v := r.u32(); r.err == nil && (v < 2 || v > 3) {
		return nil, fmt.Errorf("unsupported GGUF version %d", v)
	}
	nt, nkv := r.u64(), r.u64()
	if r.err == nil && (nt > maxCount || nkv > maxCount) {
		return nil, errors.New("implausible header; the file is corrupt")
	}
	g := &File{KV: map[string]any{}}
	for i := uint64(0); i < nkv && r.err == nil; i++ {
		k := r.str()
		g.KV[k] = r.value(r.u32(), 0)
	}
	for i := uint64(0); i < nt && r.err == nil; i++ {
		t := Tensor{Name: r.str()}
		nd := r.u32()
		if nd > 8 && r.err == nil {
			return nil, errors.New("implausible tensor shape; the file is corrupt")
		}
		n := uint64(1)
		for d := uint32(0); d < nd && r.err == nil; d++ {
			v := r.u64()
			t.Shape = append(t.Shape, v)
			n *= v
		}
		t.Type = typeName(r.u32())
		r.u64() // offset
		g.Parameters += n
		g.Tensors = append(g.Tensors, t)
	}
	if r.err != nil {
		return nil, r.err
	}
	return g, nil
}

// Str returns a string value, or "".
func (g *File) Str(key string) string { s, _ := g.KV[key].(string); return s }

// Int returns a numeric value, or 0. Per-layer arrays yield their maximum.
func (g *File) Int(key string) int {
	switch v := g.KV[key].(type) {
	case uint64:
		return int(v)
	case int64:
		return int(v)
	case float64:
		return int(v)
	case []any:
		m := 0
		for _, e := range v {
			switch n := e.(type) {
			case uint64:
				m = max(m, int(n))
			case int64:
				m = max(m, int(n))
			}
		}
		return m
	}
	return 0
}

// Has reports whether key is present.
func (g *File) Has(key string) bool { _, ok := g.KV[key]; return ok }

func (g *File) Arch() string { return g.Str("general.architecture") }

// ArchInt reads "<architecture>.<key>".
func (g *File) ArchInt(key string) int { return g.Int(g.Arch() + "." + key) }

func (g *File) ContextLength() int { return g.ArchInt("context_length") }

// KVBytesPerToken estimates the f16 KV cache cost of one token of context.
func (g *File) KVBytesPerToken() int64 {
	heads := g.ArchInt("attention.head_count")
	kv := g.ArchInt("attention.head_count_kv")
	if kv == 0 {
		kv = heads
	}
	if heads == 0 {
		return 0
	}
	per := g.ArchInt("embedding_length") / heads
	k, v := g.ArchInt("attention.key_length"), g.ArchInt("attention.value_length")
	if k == 0 {
		k = per
	}
	if v == 0 {
		v = per
	}
	return int64(g.ArchInt("block_count")) * int64(kv) * int64(k+v) * 2
}

// Quantization names the file type, such as Q4_K_M.
func (g *File) Quantization() string {
	if n, ok := fileTypes[g.Int("general.file_type")]; ok && g.Has("general.file_type") {
		return n
	}
	// Fall back to the most common tensor type.
	count, best := map[string]int{}, "unknown"
	for _, t := range g.Tensors {
		if len(t.Shape) > 1 {
			count[t.Type]++
			if count[t.Type] > count[best] {
				best = t.Type
			}
		}
	}
	return best
}

// HumanParams formats a parameter count: 751.63M, 8.0B.
func HumanParams(n uint64) string {
	switch {
	case n >= 1e12:
		return fmt.Sprintf("%.1fT", float64(n)/1e12)
	case n >= 1e9:
		return fmt.Sprintf("%.1fB", float64(n)/1e9)
	case n >= 1e6:
		return strings.TrimSuffix(fmt.Sprintf("%.2f", float64(n)/1e6), ".00") + "M"
	case n >= 1e3:
		return fmt.Sprintf("%.0fK", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

var fileTypes = map[int]string{
	0: "F32", 1: "F16", 2: "Q4_0", 3: "Q4_1", 7: "Q8_0", 8: "Q5_0", 9: "Q5_1", 10: "Q2_K",
	11: "Q3_K_S", 12: "Q3_K_M", 13: "Q3_K_L", 14: "Q4_K_S", 15: "Q4_K_M", 16: "Q5_K_S",
	17: "Q5_K_M", 18: "Q6_K", 19: "IQ2_XXS", 20: "IQ2_XS", 21: "Q2_K_S", 22: "IQ3_XS",
	23: "IQ3_XXS", 24: "IQ1_S", 25: "IQ4_NL", 26: "IQ3_S", 27: "IQ3_M", 28: "IQ2_S",
	29: "IQ2_M", 30: "IQ4_XS", 31: "IQ1_M", 32: "BF16", 36: "TQ1_0", 37: "TQ2_0", 38: "MXFP4",
}

func typeName(t uint32) string {
	names := map[uint32]string{
		0: "F32", 1: "F16", 2: "Q4_0", 3: "Q4_1", 6: "Q5_0", 7: "Q5_1", 8: "Q8_0", 9: "Q8_1",
		10: "Q2_K", 11: "Q3_K", 12: "Q4_K", 13: "Q5_K", 14: "Q6_K", 15: "Q8_K", 16: "IQ2_XXS",
		17: "IQ2_XS", 18: "IQ3_XXS", 19: "IQ1_S", 20: "IQ4_NL", 21: "IQ3_S", 22: "IQ2_S",
		23: "IQ4_XS", 24: "I8", 25: "I16", 26: "I32", 27: "I64", 28: "F64", 29: "IQ1_M",
		30: "BF16", 34: "TQ1_0", 35: "TQ2_0", 39: "MXFP4",
	}
	if n, ok := names[t]; ok {
		return n
	}
	return fmt.Sprintf("type%d", t)
}
